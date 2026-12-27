// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

//go:build !release

package download

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"

	"neptune/internal/client/tracker"
	"neptune/internal/piece_store"
	"neptune/internal/pkg/bm"
	"neptune/internal/pkg/empty"
	"neptune/internal/pkg/flowrate"
	"neptune/internal/pkg/gsync"
	"neptune/internal/pkg/ratelimit"
	"neptune/internal/proto"
	"neptune/internal/session"
)

func TestSetFilePriorityDoesNotDeadlockWhileSavingResume(t *testing.T) {
	d := newTestDownload(t, 2, 4, piece_store.NewMemStore)
	d.selectedFilesSet = bm.New(uint32(len(d.info.Files)))
	d.selectedFilesSet.Fill()

	done := make(chan error, 1)
	go func() {
		done <- d.SetFilePriority([]int{0}, 1)
	}()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("SetFilePriority deadlocked while saving resume data")
	}
}

func newFilePriorityTestDownload(t *testing.T) *Download {
	t.Helper()

	info := twoFilePickerInfo(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	completedBm := bm.New(info.NumPieces)
	completedBm.Set(1) // file 1 already complete; file 0 is the only missing file
	wantedBm := bm.New(info.NumPieces)
	wantedBm.Fill()
	missingBm := bm.NewLockFreeBitmap(info.NumPieces)
	missingBm.Set(0)
	selectedFilesSet := bm.New(uint32(len(info.Files)))
	selectedFilesSet.Fill()

	d := &Download{
		ctx:            ctx,
		cancel:         cancel,
		log:            zerolog.New(zerolog.Nop()),
		info:           info,
		normalChunkLen: info.BlocksPerPiece(),
		bitfieldSize:   (info.NumPieces + 7) / 8,
		store:          piece_store.NewMemStore(info),
		session: &session.Session{
			ConnSem:           semaphore.NewWeighted(200),
			DownloadLimiter:   ratelimit.New(0),
			UploadLimiter:     ratelimit.New(0),
			PieceDownloadRate: flowrate.New(time.Second, 5*time.Second),
		},
		stateCond:              gsync.NewCond(&sync.RWMutex{}),
		selectedFilesSet:       selectedFilesSet,
		wantedBm:               wantedBm,
		completedBm:            completedBm,
		missingBm:              missingBm,
		resChan:                make(chan chunkSubmit, 1),
		pieceDownloadRate:      flowrate.New(time.Second, 5*time.Second),
		ioDownloadRate:         flowrate.New(time.Second, 5*time.Second),
		pieceUploadRate:        flowrate.New(time.Second, 5*time.Second),
		downloadLimiter:        ratelimit.New(0),
		uploadLimiter:          ratelimit.New(0),
		corruptedPieces:        make(map[uint32]int),
		scheduleResponseSignal: make(chan empty.Empty, 1),
	}
	d.peerList = newPeerList(d)
	d.tracker = newTrackerSource(tracker.New(ctx, tracker.Config{}))
	d.dht = newDHTSource(d)
	d.state.Store(uint32(Downloading))
	d.picker.Store(NewPiecePicker(info, missingBm, nil, nil, NewRequestGate(&d.state, uint32(Downloading))))
	return d
}

func TestSetFilePriorityToSeedingWakesResponseHandlerToDrainHeap(t *testing.T) {
	d := newFilePriorityTestDownload(t)

	go d.backgroundResHandler()

	d.resChan <- claimedSubmitForTest(t, d, chunkSubmit{
		peerID: 1,
		res: &proto.ChunkResponse{
			PieceIndex: 0,
			Begin:      0,
			Data:       make([]byte, defaultBlockSize),
		},
	})

	require.Eventually(t, func() bool {
		return d.pendingBytes.Load() == defaultBlockSize
	}, 2*time.Second, 5*time.Millisecond, "partial chunk should be buffered in heap")
	// Let backgroundResHandler return to its select loop before broadcasting.
	time.Sleep(20 * time.Millisecond)

	require.NoError(t, d.SetFilePriority([]int{0}, 0))
	require.Equal(t, Seeding, d.GetState())

	require.Eventually(t, func() bool {
		return d.pendingBytes.Load() == 0
	}, 2*time.Second, 5*time.Millisecond, "state change to Seeding must wake backgroundResHandler to drain heap")

	require.Eventually(t, func() bool {
		buf := make([]byte, defaultBlockSize)
		n, err := d.store.ReadChunk(d.ctx, 0, 0, buf)
		return err == nil && n == defaultBlockSize
	}, 2*time.Second, 5*time.Millisecond, "buffered chunk must be flushed to store")
}
