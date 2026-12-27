// Copyright 2024 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package download

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"golang.org/x/sync/semaphore"

	"neptune/internal/pkg/flowrate"
	"neptune/internal/proto"
	"neptune/internal/session"
)

func TestPeerID(t *testing.T) {
	require.Len(t, peerIDPrefix, 8)
}

func TestShouldRefillRequestPipeline(t *testing.T) {
	tests := []struct {
		name    string
		desired int
		pending int
		want    bool
	}{
		{name: "empty startup probe", desired: 2, pending: 0, want: true},
		{name: "small pipeline missing one", desired: 2, pending: 1, want: true},
		{name: "small pipeline full", desired: 2, pending: 2, want: false},
		{name: "large pipeline above half", desired: 8, pending: 5, want: false},
		{name: "large pipeline at half", desired: 8, pending: 4, want: false},
		{name: "large pipeline below half", desired: 8, pending: 3, want: true},
		{name: "large pipeline empty", desired: 8, pending: 0, want: true},
		{name: "pipeline over target", desired: 8, pending: 9, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, shouldRefillRequestPipeline(tt.desired, tt.pending))
		})
	}
}

func TestPeerResponseSendsOnceAndCountsOnce(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	var wg sync.WaitGroup
	wg.Go(func() {
		_, _ = io.Copy(io.Discard, c2)
	})

	p := &peerImpl{
		Conn:            c1,
		w:               bufio.NewWriterSize(c1, 64*1024),
		log:             zerolog.New(io.Discard),
		lastSend:        *atomic.NewInt64(time.Now().Unix()),
		pieceUploadRate: flowrate.New(time.Second, time.Second),
	}

	data := []byte{1, 2, 3, 4, 5, 6, 7}
	req := proto.ChunkRequest{PieceIndex: 1, Begin: 0, Length: uint32(len(data))}
	require.True(t, p.AddPeerRequest(req))
	require.Equal(t, []proto.ChunkRequest{req}, p.ClaimPeerRequests(1))

	ok := p.Response(&proto.ChunkResponse{PieceIndex: 1, Begin: 0, Data: data})
	require.True(t, ok)

	_ = c1.Close()
	_ = c2.Close()
	wg.Wait()

	require.Equal(t, int64(len(data)), p.pieceUploadRate.Done())
}

func newClosableTestPeer(t *testing.T, conn net.Conn) *peerImpl {
	t.Helper()
	d := &Download{
		session: &session.Session{ConnSem: semaphore.NewWeighted(8)},
	}
	d.state.Store(uint32(Seeding))
	d.peerList = newPeerList(d)
	require.NoError(t, d.session.ConnSem.Acquire(context.Background(), 1))
	d.session.ConnCount.Add(1)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	return &peerImpl{
		Conn:            conn,
		w:               bufio.NewWriterSize(conn, 1024),
		ctx:             ctx,
		cancel:          cancel,
		d:               d,
		peerCtx:         d.newPeerContext(),
		myRequests:      xsync.NewMap[proto.ChunkRequest, trackedRequest](),
		log:             zerolog.Nop(),
		incoming:        true,
		lastSend:        *atomic.NewInt64(time.Now().Unix()),
		pieceUploadRate: flowrate.New(time.Second, time.Second),
	}
}

func TestPeerResponseClosedPeerReturnsFalse(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	p := newClosableTestPeer(t, c1)
	req := proto.ChunkRequest{PieceIndex: 1, Begin: 0, Length: 4}
	require.True(t, p.AddPeerRequest(req))
	require.Equal(t, []proto.ChunkRequest{req}, p.ClaimPeerRequests(1))

	p.closed.Store(true)
	require.False(t, p.Response(&proto.ChunkResponse{PieceIndex: 1, Begin: 0, Data: make([]byte, 4)}))
}

func TestPeerResponseWriteErrorReturnsFalse(t *testing.T) {
	c1, c2 := net.Pipe()
	require.NoError(t, c2.Close())

	p := newClosableTestPeer(t, c1)
	defer p.Close()

	req := proto.ChunkRequest{PieceIndex: 1, Begin: 0, Length: 16}
	require.True(t, p.AddPeerRequest(req))
	require.Equal(t, []proto.ChunkRequest{req}, p.ClaimPeerRequests(1))

	require.False(t, p.Response(&proto.ChunkResponse{PieceIndex: 1, Begin: 0, Data: make([]byte, 16)}))
	require.True(t, p.Closed(), "failed socket write must close the peer")
}

func TestPeerCloseClearsPendingUploadRequests(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c2.Close()

	p := newClosableTestPeer(t, c1)
	claimed := proto.ChunkRequest{PieceIndex: 1, Begin: 0, Length: 16}
	queued := proto.ChunkRequest{PieceIndex: 1, Begin: 16, Length: 16}
	require.True(t, p.AddPeerRequest(claimed))
	require.True(t, p.AddPeerRequest(queued))
	_, ok := p.ClaimPeerRequest()
	require.True(t, ok)
	require.Equal(t, 2, p.PeerRequestCount())

	p.Close()
	require.Equal(t, 0, p.PeerRequestCount())
	require.False(t, p.Response(&proto.ChunkResponse{PieceIndex: 1, Begin: 0, Data: make([]byte, 16)}))
}

func TestPeerResponseNoRequestDoesNotWrite(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	p := &peerImpl{
		Conn:            c1,
		w:               bufio.NewWriterSize(c1, 64*1024),
		log:             zerolog.New(io.Discard),
		lastSend:        *atomic.NewInt64(time.Now().Unix()),
		pieceUploadRate: flowrate.New(time.Second, time.Second),
	}

	data := []byte{9, 9, 9, 9}
	ok := p.Response(&proto.ChunkResponse{PieceIndex: 1, Begin: 0, Data: data})
	require.False(t, ok)
	require.Equal(t, int64(0), p.pieceUploadRate.Done())

	_ = c2.SetReadDeadline(time.Now().Add(30 * time.Millisecond))
	buf := make([]byte, 1)
	_, err := c2.Read(buf)
	require.Error(t, err)

	ne, okNet := err.(net.Error)
	require.True(t, okNet)
	require.True(t, ne.Timeout())
}

func TestPeerHaveBuffersWithoutAdvancingLastSend(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	lastSend := time.Now().Unix() - 120
	p := &peerImpl{
		Conn:     c1,
		w:        bufio.NewWriterSize(c1, 64*1024),
		log:      zerolog.New(io.Discard),
		lastSend: *atomic.NewInt64(lastSend),
	}

	require.NoError(t, p.sendEvent(Event{Event: proto.Have, Index: 7}))
	require.Equal(t, 9, p.w.Buffered(), "Have should stay buffered until flush")
	require.Equal(t, lastSend, p.lastSend.Load(), "buffered Have must not advance lastSend")

	require.NoError(t, c2.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
	var b [1]byte
	_, err := c2.Read(b[:])
	var ne net.Error
	require.ErrorAs(t, err, &ne)
	require.True(t, ne.Timeout())
}

func TestPeerConsecutiveHaveBufferedUntilKeepAliveFlush(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	lastSend := time.Now().Unix() - 120
	p := &peerImpl{
		Conn:     c1,
		w:        bufio.NewWriterSize(c1, 64*1024),
		log:      zerolog.New(io.Discard),
		lastSend: *atomic.NewInt64(lastSend),
	}

	const count = 3
	for i := range count {
		require.NoError(t, p.sendEvent(Event{Event: proto.Have, Index: uint32(i)}))
	}
	require.Equal(t, count*9, p.w.Buffered())
	require.Equal(t, lastSend, p.lastSend.Load())

	done := make(chan error, 1)
	go func() {
		done <- p.sendEvent(Event{keepAlive: true})
	}()

	require.NoError(t, c2.SetReadDeadline(time.Now().Add(2*time.Second)))
	var buf [count*9 + 4]byte
	_, err := io.ReadFull(c2, buf[:])
	require.NoError(t, err)
	require.NoError(t, <-done)

	for i := range count {
		msg := buf[i*9 : (i+1)*9]
		require.Equal(t, uint32(5), binary.BigEndian.Uint32(msg[:4]))
		require.Equal(t, byte(proto.Have), msg[4])
		require.Equal(t, uint32(i), binary.BigEndian.Uint32(msg[5:]))
	}
	require.Equal(t, [4]byte{}, [4]byte(buf[count*9:]))
	require.Zero(t, p.w.Buffered())
	require.Greater(t, p.lastSend.Load(), lastSend)
}

func TestPeerKeepAliveFlushesBufferedRequest(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	lastSend := time.Now().Unix() - 120
	p := &peerImpl{
		Conn:     c1,
		w:        bufio.NewWriterSize(c1, 64*1024),
		log:      zerolog.New(io.Discard),
		lastSend: *atomic.NewInt64(lastSend),
	}

	req := proto.ChunkRequest{PieceIndex: 1, Begin: 0, Length: 1}
	require.NoError(t, p.sendEvent(Event{Event: proto.Request, Req: req}))
	require.Positive(t, p.w.Buffered())
	require.Equal(t, lastSend, p.lastSend.Load(), "buffered request must not advance lastSend")

	require.NoError(t, c2.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
	var b [1]byte
	_, err := c2.Read(b[:])
	var ne net.Error
	require.ErrorAs(t, err, &ne)
	require.True(t, ne.Timeout())

	done := make(chan error, 1)
	go func() {
		done <- p.sendEvent(Event{keepAlive: true})
	}()

	require.NoError(t, c2.SetReadDeadline(time.Now().Add(2*time.Second)))
	var buf [21]byte
	_, err = io.ReadFull(c2, buf[:])
	require.NoError(t, err)
	require.NoError(t, <-done)

	require.Equal(t, byte(proto.Request), buf[4])
	require.Equal(t, [4]byte{}, [4]byte(buf[17:]))
	require.Zero(t, p.w.Buffered())
	require.Greater(t, p.lastSend.Load(), lastSend)
}

func TestPeerUploadRequestClaimLifecycle(t *testing.T) {
	p := &peerImpl{}
	req := proto.ChunkRequest{PieceIndex: 1, Begin: 0, Length: 16 * 1024}

	require.True(t, p.AddPeerRequest(req))
	require.False(t, p.AddPeerRequest(req), "duplicate request must not create another upload")
	require.Equal(t, []proto.ChunkRequest{req}, p.ClaimPeerRequests(1))
	require.Empty(t, p.ClaimPeerRequests(1), "claimed request must not be queued again")

	require.True(t, p.RestorePeerRequest(req))
	require.Equal(t, []proto.ChunkRequest{req}, p.ClaimPeerRequests(1))
	p.CancelPeerRequest(req)
	require.False(t, p.RestorePeerRequest(req), "canceled request must not be resurrected")

	// A canceled pending request must not be resurrected by the FIFO.
	canceled := proto.ChunkRequest{PieceIndex: 2, Length: 16 * 1024}
	require.True(t, p.AddPeerRequest(canceled))
	p.CancelPeerRequest(canceled)
	_, ok := p.ClaimPeerRequest()
	require.False(t, ok)

	// Re-adding the same request after cancellation must be claimable once.
	require.True(t, p.AddPeerRequest(canceled))
	claimed, ok := p.ClaimPeerRequest()
	require.True(t, ok)
	require.Equal(t, canceled, claimed)
	_, ok = p.ClaimPeerRequest()
	require.False(t, ok)
}

func TestPeerUploadRequestLimit(t *testing.T) {
	p := &peerImpl{}

	for i := range maxRequestQueue {
		req := proto.ChunkRequest{PieceIndex: uint32(i), Length: 16 * 1024}
		require.True(t, p.AddPeerRequest(req))
	}
	require.False(t, p.AddPeerRequest(proto.ChunkRequest{
		PieceIndex: maxRequestQueue,
		Length:     16 * 1024,
	}))
}

func TestPieceBlockQueueWrapAround(t *testing.T) {
	var q pieceBlockQueue

	for i := range maxRequestQueue {
		require.True(t, q.Push(BlockClaim{Block: PieceBlock{PieceIndex: uint32(i), BlockIndex: uint32(i)}}))
	}
	require.False(t, q.Push(BlockClaim{}))

	for i := range maxRequestQueue / 2 {
		block, ok := q.Front()
		require.True(t, ok)
		require.Equal(t, uint32(i), block.Block.PieceIndex)
		q.Pop()
	}

	for i := range maxRequestQueue / 2 {
		value := maxRequestQueue + i
		require.True(t, q.Push(BlockClaim{Block: PieceBlock{PieceIndex: uint32(value), BlockIndex: uint32(value)}}))
	}

	for i := maxRequestQueue / 2; i < maxRequestQueue+maxRequestQueue/2; i++ {
		block, ok := q.Front()
		require.True(t, ok)
		require.Equal(t, uint32(i), block.Block.PieceIndex)
		q.Pop()
	}

	require.Zero(t, q.Len())
	_, ok := q.Front()
	require.False(t, ok)
}

func TestPieceBlockQueueRemoveWrappedEntry(t *testing.T) {
	var q pieceBlockQueue

	for i := range maxRequestQueue {
		require.True(t, q.Push(BlockClaim{Block: PieceBlock{PieceIndex: uint32(i), BlockIndex: uint32(i)}}))
	}
	for range maxRequestQueue - 2 {
		q.Pop()
	}
	require.True(t, q.Push(BlockClaim{Block: PieceBlock{PieceIndex: 2000, BlockIndex: 2000}}))
	require.True(t, q.Push(BlockClaim{Block: PieceBlock{PieceIndex: 2001, BlockIndex: 2001}}))

	require.True(t, q.Remove(1999, 1999))
	require.False(t, q.Remove(42, 42))

	var got []uint32
	q.Range(func(claim BlockClaim) bool {
		got = append(got, claim.Block.PieceIndex)
		return true
	})
	require.Equal(t, []uint32{1998, 2000, 2001}, got)

	q.Clear()
	require.Zero(t, q.Len())
	require.True(t, q.Push(BlockClaim{Block: PieceBlock{PieceIndex: 1, BlockIndex: 1}}))
	block, ok := q.Front()
	require.True(t, ok)
	require.Equal(t, uint32(1), block.Block.PieceIndex)
}
