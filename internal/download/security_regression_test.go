// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

//go:build !release

package download

import (
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"neptune/internal/dht"
	"neptune/internal/piece_store"
	"neptune/internal/proto"
)

// TestValidateRequestRejectsOverflowedBegin is a regression test for the
// uint32 overflow in validateRequest: Begin+Length wrapped around and
// bypassed the piece-size check, letting a peer request arbitrary file
// offsets (out-of-bounds read / memory disclosure).
func TestValidateRequestRejectsOverflowedBegin(t *testing.T) {
	d := newTestDownload(t, 8, 4, piece_store.NewMemStore) // 64 KiB pieces
	p := &peerImpl{d: d}

	pieceSize := d.info.PieceLen(5)
	require.Equal(t, int64(64*1024), pieceSize)

	tests := []struct {
		name string
		req  proto.ChunkRequest
		want bool
	}{
		{
			name: "overflowing begin+length bypasses check",
			req:  proto.ChunkRequest{PieceIndex: 5, Begin: 0xFFFF8000, Length: 0x8000},
			want: false,
		},
		{
			name: "overflowing begin alone",
			req:  proto.ChunkRequest{PieceIndex: 5, Begin: 0xFFFFFFF0, Length: 0x10000},
			want: false,
		},
		{
			name: "valid first block",
			req:  proto.ChunkRequest{PieceIndex: 5, Begin: 0, Length: 0x4000},
			want: true,
		},
		{
			name: "valid last block exactly at piece end",
			req:  proto.ChunkRequest{PieceIndex: 5, Begin: uint32(pieceSize - 0x4000), Length: 0x4000},
			want: true,
		},
		{
			name: "request past end of piece",
			req:  proto.ChunkRequest{PieceIndex: 5, Begin: uint32(pieceSize - 0x4000 + 1), Length: 0x4000},
			want: false,
		},
		{
			name: "piece index out of range",
			req:  proto.ChunkRequest{PieceIndex: d.info.NumPieces, Begin: 0, Length: 0x4000},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, p.validateRequest(tt.req))
		})
	}
}

// TestValidateRequestPartialLastBlock is a regression test: validateRequest
// rejected any request whose length was not a multiple of defaultBlockSize,
// so clients could not fetch the trailing partial block of the last piece,
// while a zero-length request was accepted. Non-block-aligned requests are
// only valid for the trailing block that ends at the piece boundary.
func TestValidateRequestPartialLastBlock(t *testing.T) {
	d := newTestDownload(t, 2, 4, piece_store.NewMemStore) // 64 KiB pieces
	const partialLastSize = 3616
	d.info.LastPieceSize = partialLastSize
	d.info.TotalLength = d.info.PieceLength*int64(d.info.NumPieces-1) + partialLastSize
	p := &peerImpl{d: d}
	lastPiece := d.info.NumPieces - 1

	tests := []struct {
		name string
		req  proto.ChunkRequest
		want bool
	}{
		{
			name: "partial trailing block of last piece",
			req:  proto.ChunkRequest{PieceIndex: lastPiece, Begin: 0, Length: partialLastSize},
			want: true,
		},
		{
			name: "non-block-aligned range within piece",
			req:  proto.ChunkRequest{PieceIndex: 0, Begin: 100, Length: 500},
			want: false,
		},
		{
			name: "non-aligned begin with full block",
			req:  proto.ChunkRequest{PieceIndex: 0, Begin: 1, Length: defaultBlockSize},
			want: false,
		},
		{
			name: "short length not ending at piece boundary",
			req:  proto.ChunkRequest{PieceIndex: 0, Begin: 0, Length: partialLastSize},
			want: false,
		},
		{
			name: "non-aligned begin for trailing partial block",
			req:  proto.ChunkRequest{PieceIndex: lastPiece, Begin: 16, Length: partialLastSize - 16},
			want: false,
		},
		{
			name: "zero length",
			req:  proto.ChunkRequest{PieceIndex: 0, Begin: 0, Length: 0},
			want: false,
		},
		{
			name: "partial block past end of last piece",
			req:  proto.ChunkRequest{PieceIndex: lastPiece, Begin: 0, Length: partialLastSize + 1},
			want: false,
		},
		{
			name: "length above max request size",
			req:  proto.ChunkRequest{PieceIndex: 0, Begin: 0, Length: 2*defaultBlockSize + 1},
			want: false,
		},
		{
			name: "max request size",
			req:  proto.ChunkRequest{PieceIndex: 0, Begin: 0, Length: 2 * defaultBlockSize},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, p.validateRequest(tt.req))
		})
	}

	// PieceLength is not required to be a multiple of defaultBlockSize, so
	// non-last pieces can have a trailing partial block as well.
	t.Run("partial trailing block of non-last piece", func(t *testing.T) {
		d2 := newTestDownload(t, 2, 4, piece_store.NewMemStore)
		d2.info.PieceLength = 20000
		d2.info.LastPieceSize = 20000
		d2.info.TotalLength = 40000
		p2 := &peerImpl{d: d2}
		require.True(t, p2.validateRequest(proto.ChunkRequest{PieceIndex: 0, Begin: 16384, Length: 3616}))
		require.False(t, p2.validateRequest(proto.ChunkRequest{PieceIndex: 0, Begin: 16384, Length: 3600}))
	})
}

// TestSetErrorDoesNotPanicOnEOF is a regression test: PieceStore.ReadChunk
// used to surface a bare io.EOF when the backing file is truncated (disk
// full, external modification); setError panicked on it, crashing the whole
// process. The store now normalizes truncated reads to
// io.ErrUnexpectedEOF, and setError must never panic regardless.
func TestSetErrorDoesNotPanicOnEOF(t *testing.T) {
	d := newTestDownload(t, 1, 4, piece_store.NewMemStore)
	d.state.Store(uint32(Downloading))

	require.NotPanics(t, func() {
		d.setError(io.EOF)
	})

	require.NotEmpty(t, d.ErrorMsg())
	require.Equal(t, Error, d.GetState())
	assert.Contains(t, d.ErrorMsg(), "EOF")
}

// TestPortMessageDoesNotPanicOrClosePeerLoop is a regression test: a Port
// message on a public torrent called AddPeer on a nil session.DHT and panicked
// the process, while on a private torrent it returned from the peer's main read
// loop and silently dropped the connection. Port must never terminate the peer
// loop and must only be forwarded when a DHT instance exists on a public torrent.
func TestPortMessageDoesNotPanicOrClosePeerLoop(t *testing.T) {
	cases := []struct {
		sessionDHT *dht.DHT
		name       string
		private    bool
	}{
		{private: false, name: "public without dht instance"},
		{private: true, name: "private without dht instance"},
		{sessionDHT: dht.Start(nil, 0), private: false, name: "public with dht instance"},
		{sessionDHT: dht.Start(nil, 0), private: true, name: "private with dht instance"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDownload(t, 4, 1, piece_store.NewMemStore)
			d.private = tc.private
			d.session.DHT = tc.sessionDHT

			local, remote := net.Pipe()
			t.Cleanup(func() { _ = remote.Close() })
			require.True(t, d.session.ConnSem.TryAcquire(1))
			d.session.ConnCount.Add(1)

			h := proto.Handshake{InfoHash: d.info.Hash, DhtEnabled: true}
			p := NewIncomingPeer(local, d, netip.MustParseAddrPort("10.0.0.2:6881"), h, false)
			t.Cleanup(p.Close)

			require.NoError(t, remote.SetDeadline(time.Now().Add(5*time.Second)))
			_, err := proto.ReadHandshake(remote)
			require.NoError(t, err)

			// Peer sends a DHT Port message, then a normal Have.
			require.NoError(t, proto.SendPort(remote, 51413))
			require.NoError(t, proto.SendHave(remote, 2))

			require.Eventually(t, func() bool {
				return p.PeerBitmap().Contains(2)
			}, 2*time.Second, 5*time.Millisecond, "peer loop must keep processing messages after Port")
		})
	}
}
