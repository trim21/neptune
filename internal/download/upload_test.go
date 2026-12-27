// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

//go:build !release

package download

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"neptune/internal/piece_store"
	"neptune/internal/pkg/empty"
	"neptune/internal/proto"
)

func TestBackgroundReqHandlerDoesNotQueueClaimedRequestAgain(t *testing.T) {
	d := newTestDownload(t, 1, 1, piece_store.NewMemStore)
	d.session.UploadQ = make(chan func(), 8)

	p := newMockPeer()
	p.dl = d
	d.peerList.activeByID.Store(p.ID(), p)

	req := proto.ChunkRequest{PieceIndex: 0, Begin: 0, Length: defaultBlockSize}
	require.True(t, p.AddPeerRequest(req))

	done := make(chan struct{})
	go func() {
		d.backgroundReqHandler()
		close(done)
	}()

	d.scheduleResponseSignal <- empty.Empty{}
	require.Eventually(t, func() bool {
		return len(d.session.UploadQ) == 1
	}, time.Second, time.Millisecond)

	// The first task remains queued and owns the request. A later wake must not
	// enqueue the same request again while that ownership is outstanding.
	d.scheduleResponseSignal <- empty.Empty{}
	require.Eventually(t, func() bool {
		return len(d.scheduleResponseSignal) == 0
	}, time.Second, time.Millisecond)
	require.Len(t, d.session.UploadQ, 1)

	d.cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("backgroundReqHandler did not exit")
	}
}

func TestOnPeerRequestDispatchesWithoutSweep(t *testing.T) {
	d := newTestDownload(t, 1, 1, piece_store.NewMemStore)
	d.session.UploadQ = make(chan func(), 8)

	p := newMockPeer()
	p.dl = d

	req := proto.ChunkRequest{PieceIndex: 0, Begin: 0, Length: defaultBlockSize}
	require.True(t, p.AddPeerRequest(req))

	d.onPeerRequest(p)

	// The request was claimed and enqueued directly, without a scheduler wake.
	require.Len(t, d.session.UploadQ, 1)
	require.Empty(t, d.scheduleResponseSignal)

	// The queued task owns the request; another wake must not re-enqueue it.
	d.onPeerRequest(p)
	require.Len(t, d.session.UploadQ, 1)
}

func TestOnPeerRequestQueueFullRestoresAndMarksBacklog(t *testing.T) {
	d := newTestDownload(t, 1, 1, piece_store.NewMemStore)
	// Unbuffered queue: Enqueue always fails.
	d.session.UploadQ = make(chan func())

	p := newMockPeer()
	p.dl = d

	req := proto.ChunkRequest{PieceIndex: 0, Begin: 0, Length: defaultBlockSize}
	require.True(t, p.AddPeerRequest(req))

	d.onPeerRequest(p)

	require.True(t, d.uploadBacklog.Load())
	// The request is back to pending and claimable again.
	require.Len(t, p.ClaimPeerRequests(1), 1)
}

func TestReadPieceRangeCtxAllowsActiveStates(t *testing.T) {
	for _, state := range []State{Downloading, Seeding} {
		d := newTestDownload(t, 1, 1, piece_store.NewMemStore)
		d.state.Store(uint32(state))

		req := proto.ChunkRequest{PieceIndex: 0, Begin: 0, Length: defaultBlockSize}
		err := d.readPieceRangeCtx(context.Background(), req, make([]byte, defaultBlockSize))
		require.NoError(t, err, "state=%s", state)
	}
}

func TestReadPieceRangeCtxRejectsInactiveStates(t *testing.T) {
	for _, state := range []State{PendingDownloading, Checking, Stopped, Moving, Error} {
		d := newTestDownload(t, 1, 1, piece_store.NewMemStore)
		d.state.Store(uint32(state))

		req := proto.ChunkRequest{PieceIndex: 0, Begin: 0, Length: defaultBlockSize}
		err := d.readPieceRangeCtx(context.Background(), req, make([]byte, defaultBlockSize))
		require.ErrorIs(t, err, errUploadPaused, "state=%s", state)
	}
}

func TestProcessUploadWhilePausedRestoresAndMarksBacklog(t *testing.T) {
	d := newTestDownload(t, 1, 1, piece_store.NewMemStore)
	d.session.UploadQ = make(chan func(), 8)

	p := newMockPeer()
	p.dl = d

	req := proto.ChunkRequest{PieceIndex: 0, Begin: 0, Length: defaultBlockSize}
	require.True(t, p.AddPeerRequest(req))
	require.Len(t, p.ClaimPeerRequests(1), 1)

	d.state.Store(uint32(Stopped))
	d.processUpload(p, req)

	require.True(t, d.uploadBacklog.Load())
	// The request is back to pending and claimable again.
	require.Len(t, p.ClaimPeerRequests(1), 1)
	require.Empty(t, d.scheduleResponseSignal)
}
