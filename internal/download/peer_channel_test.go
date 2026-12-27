// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

//go:build !release

package download

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"github.com/trim21/go-bencode"
	"go.uber.org/atomic"

	"neptune/internal/client/tracker"
	"neptune/internal/piece_store"
	"neptune/internal/pkg/bm"
	"neptune/internal/pkg/empty"
	"neptune/internal/pkg/flowrate"
	"neptune/internal/pkg/gsync"
	"neptune/internal/proto"
)

func newEventLoopTestPeer(t *testing.T, d *Download, conn net.Conn) (*peerImpl, context.CancelFunc) {
	t.Helper()

	ctx, cancel := context.WithCancel(d.ctx)
	p := &peerImpl{
		d:                      d,
		ctx:                    ctx,
		cancel:                 cancel,
		Conn:                   conn,
		r:                      bufio.NewReader(conn),
		w:                      bufio.NewWriterSize(io.Discard, 1024),
		log:                    zerolog.Nop(),
		id:                     d.peerList.AllocID(),
		Address:                netip.MustParseAddrPort("127.0.0.1:6881"),
		incoming:               true,
		peerCtx:                d.newPeerContext(),
		Bitmap:                 bm.NewLockFreeBitmap(d.info.NumPieces),
		myRequests:             xsync.NewMap[proto.ChunkRequest, trackedRequest](),
		allowFast:              bm.NewLockFreeBitmap(d.info.NumPieces),
		contributedPieces:      bm.New(d.info.NumPieces),
		blockedPieces:          bm.NewLockFreeBitmap(d.info.NumPieces),
		suspectPieces:          bm.New(d.info.NumPieces),
		blockedPieceTimestamps: xsync.NewMap[uint32, time.Time](),
		pieceDownloadRate:      flowrate.New(time.Second, 5*time.Second),
		pieceUploadRate:        flowrate.New(time.Second, 5*time.Second),
		responseCond:           gsync.NewCond(gsync.EmptyLock{}),
		scheduleRequestSignal:  make(chan empty.Empty, 1),
		lastSend:               *atomic.NewInt64(time.Now().Unix()),
		queueLimit:             *atomic.NewUint32(2000),
		ourChoking:             *atomic.NewBool(true),
		ourInterested:          *atomic.NewBool(false),
		peerChoking:            *atomic.NewBool(true),
		peerInterested:         *atomic.NewBool(false),
		desiredQueueSize:       *atomic.NewInt32(1),
		peerID:                 *atomic.NewPointer(&proto.PeerID{}),
	}
	return p, cancel
}

func pexEventMessage(t *testing.T) []byte {
	t.Helper()

	raw, err := bencode.Marshal(proto.ExtPex{
		Added:     []byte{127, 0, 0, 1, 0x1a, 0xe1},
		AddedFlag: []byte{proto.PexFlagOutgoing},
	})
	require.NoError(t, err)

	msg := make([]byte, 4+2+len(raw))
	binary.BigEndian.PutUint32(msg[:4], uint32(2+len(raw)))
	msg[4] = byte(proto.Extended)
	msg[5] = byte(ourPexExtID)
	copy(msg[6:], raw)
	return msg
}

func TestPrivateTorrentIgnoresIncomingPex(t *testing.T) {
	pexMsg := pexEventMessage(t)
	haveMsg := make([]byte, 9)
	binary.BigEndian.PutUint32(haveMsg[:4], 5)
	haveMsg[4] = byte(proto.Have)
	binary.BigEndian.PutUint32(haveMsg[5:], 1)

	for _, tt := range []struct {
		name    string
		private bool
		wantPex bool
	}{
		{name: "private torrent ignores pex", private: true, wantPex: false},
		{name: "public torrent accepts pex", private: false, wantPex: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := newTestDownload(t, 4, 1, piece_store.NewMemStore)
			d.private = tt.private
			d.info.Private = tt.private
			d.peersCh = make(chan []tracker.DiscoveredPeer, 1)
			require.True(t, d.session.ConnSem.TryAcquire(1))
			d.session.ConnCount.Add(1)

			local, remote := net.Pipe()
			defer remote.Close()

			p, cancel := newEventLoopTestPeer(t, d, local)
			t.Cleanup(cancel)
			t.Cleanup(p.Close)
			go p.start(true)

			require.NoError(t, remote.SetDeadline(time.Now().Add(2*time.Second)))
			_, err := proto.ReadHandshake(remote)
			require.NoError(t, err)
			_, err = remote.Write(pexMsg)
			require.NoError(t, err)
			_, err = remote.Write(haveMsg)
			require.NoError(t, err)

			require.Eventually(t, func() bool {
				return p.PeerBitmap().Contains(1)
			}, 2*time.Second, 5*time.Millisecond, "peer loop must process Have after PEX")

			if tt.wantPex {
				select {
				case peers := <-d.peersCh:
					require.Len(t, peers, 1)
					require.Equal(t, tracker.PeerSourcePEX, peers[0].Source)
				case <-time.After(time.Second):
					t.Fatal("expected PEX peer candidate on public torrent")
				}
			} else {
				select {
				case peers := <-d.peersCh:
					t.Fatalf("private torrent must ignore PEX, got %+v", peers)
				case <-time.After(100 * time.Millisecond):
				}
			}
		})
	}
}

// TestPeerEventLoopSendUnblocksOnContextCancel is a regression test: the
// Interested and PEX branches must not block forever sending to a full channel
// whose consumer has already exited on context cancellation.
func TestPeerEventLoopSendUnblocksOnContextCancel(t *testing.T) {
	pexMsg := pexEventMessage(t)

	tests := []struct {
		fill    func(t *testing.T, d *Download)
		name    string
		message []byte
	}{
		{
			name:    "interested",
			message: []byte{0, 0, 0, 1, byte(proto.Interested)},
			fill: func(t *testing.T, d *Download) {
				d.scheduleResponseSignal <- empty.Empty{}
			},
		},
		{
			name:    "pex",
			message: pexMsg,
			fill: func(t *testing.T, d *Download) {
				d.peersCh <- []tracker.DiscoveredPeer{{
					AddrPort: netip.MustParseAddrPort("127.0.0.2:6881"),
					Source:   tracker.PeerSourcePEX,
				}}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newTestDownload(t, 4, 1, piece_store.NewMemStore)
			d.peersCh = make(chan []tracker.DiscoveredPeer, 1)
			require.True(t, d.session.ConnSem.TryAcquire(1))
			d.session.ConnCount.Add(1)
			tt.fill(t, d)

			local, remote := net.Pipe()
			defer remote.Close()

			p, cancel := newEventLoopTestPeer(t, d, local)
			done := make(chan struct{})
			go func() {
				p.start(true)
				close(done)
			}()

			require.NoError(t, remote.SetDeadline(time.Now().Add(2*time.Second)))
			_, err := proto.ReadHandshake(remote)
			require.NoError(t, err)
			_, err = remote.Write(tt.message)
			require.NoError(t, err)

			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("peer event loop blocked after context cancellation")
			}

			require.True(t, p.Closed())
			require.Eventually(t, func() bool {
				return d.session.ConnCount.Load() == 0
			}, time.Second, time.Millisecond)
			require.True(t, d.session.ConnSem.TryAcquire(1), "connection slot must be released")
			d.session.ConnSem.Release(1)
		})
	}
}
