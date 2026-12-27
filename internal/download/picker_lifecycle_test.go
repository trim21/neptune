// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package download

import (
	"context"
	"crypto/sha1"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"github.com/trim21/go-bencode"

	"neptune/internal/client/tracker"
	"neptune/internal/meta"
	"neptune/internal/metainfo"
	"neptune/internal/pkg/bm"
	"neptune/internal/pkg/gsync"
	"neptune/internal/session"
)

// twoFilePickerInfo builds 2 pieces of 4 blocks each, one piece per file.
func twoFilePickerInfo(t *testing.T) meta.Info {
	t.Helper()

	pieceLen := int64(4 * defaultBlockSize)
	digest := sha1.Sum(make([]byte, pieceLen))
	piecesRaw := make([]byte, 0, 2*sha1.Size)
	piecesRaw = append(piecesRaw, digest[:]...)
	piecesRaw = append(piecesRaw, digest[:]...)

	raw, err := bencode.Marshal(metainfo.Info{
		Name:        "picker-lifecycle",
		PieceLength: pieceLen,
		Pieces:      piecesRaw,
		Files: []metainfo.FileInfo{
			{Path: []string{"a.bin"}, Length: pieceLen},
			{Path: []string{"b.bin"}, Length: pieceLen},
		},
	})
	require.NoError(t, err)

	info, err := meta.FromTorrent(metainfo.MetaInfo{InfoBytes: raw})
	require.NoError(t, err)
	return info
}

func newPickerLifecycleFixture(t *testing.T, info meta.Info, state State) *Download {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	selectedFilesSet := bm.New(uint32(len(info.Files)))
	selectedFilesSet.Fill()
	wantedBm := bm.New(info.NumPieces)
	wantedBm.Fill()
	completedBm := bm.New(info.NumPieces)
	missingBm := bm.NewLockFreeBitmap(info.NumPieces)
	missingBm.Fill()

	d := &Download{
		ctx:              ctx,
		cancel:           cancel,
		log:              zerolog.Nop(),
		info:             info,
		session:          &session.Session{},
		normalChunkLen:   info.BlocksPerPiece(),
		completedBm:      completedBm,
		wantedBm:         wantedBm,
		missingBm:        missingBm,
		selectedFilesSet: selectedFilesSet,
		stateCond:        gsync.NewCond(&gsync.EmptyLock{}),
		tracker:          newTrackerSource(tracker.New(ctx, tracker.Config{Log: zerolog.Nop()})),
		connectSignal:    make(chan struct{}, 1),
	}
	d.peerList = newPeerList(d)
	d.state.Store(uint32(state))
	d.initializePiecePicker()
	return d
}

func fullPeerBitmap(numPieces uint32) *bm.LockFreeBitmap {
	b := bm.NewLockFreeBitmap(numPieces)
	b.Fill()
	return b
}

// TestPickerLifecycleFollowsDownloadStates verifies picker allocation/retention
// and release across Downloading, PendingDownloading and non-downloading states.
func TestPickerLifecycleFollowsDownloadStates(t *testing.T) {
	t.Run("PendingDownloading retains picker and claims", func(t *testing.T) {
		d := newPickerLifecycleFixture(t, twoFilePickerInfo(t), Downloading)
		p0 := d.picker.Load()
		require.NotNil(t, p0)

		claims := p0.PickAndClaim(nil, PickRequest{
			Bitfield:  fullPeerBitmap(d.info.NumPieces),
			NumBlocks: 1,
			PeerID:    1,
		})
		require.NotEmpty(t, claims)

		_, err := d.transition(PendingDownloading)
		require.NoError(t, err)
		require.Same(t, p0, d.picker.Load(), "PendingDownloading must keep the existing picker")
		require.Equal(t, 1, p0.DebugStats().ActiveClaims)

		_, err = d.transition(Downloading)
		require.NoError(t, err)
		require.Same(t, p0, d.picker.Load(), "promoting back to Downloading must keep the same picker")
	})

	for _, tc := range []struct {
		backSteps []State
		target    State
	}{
		{target: Stopped, backSteps: []State{Downloading}},
		{target: Seeding, backSteps: []State{Downloading}},
		{target: Checking, backSteps: []State{Downloading}},
		{target: Moving, backSteps: []State{Downloading}},
		{target: Error, backSteps: []State{Checking, Downloading}},
	} {
		t.Run("leave to "+tc.target.String(), func(t *testing.T) {
			d := newPickerLifecycleFixture(t, twoFilePickerInfo(t), Downloading)
			p0 := d.picker.Load()
			claims := p0.PickAndClaim(nil, PickRequest{
				Bitfield:  fullPeerBitmap(d.info.NumPieces),
				NumBlocks: 1,
				PeerID:    1,
			})
			require.NotEmpty(t, claims)

			_, err := d.transition(tc.target)
			require.NoError(t, err)
			require.Nil(t, d.picker.Load(), "picker must be nil in non-downloading state %s", tc.target)
			require.Zero(t, p0.DebugStats().ActiveClaims, "claims on old picker must be released before detach")
			require.False(t, p0.ReleaseClaim(claims[0]), "late release on detached picker is stale and safe")

			for i, step := range tc.backSteps {
				_, err := d.transition(step)
				require.NoError(t, err)
				if i < len(tc.backSteps)-1 {
					require.Nil(t, d.picker.Load(), "intermediate state %s must not hold picker", step)
				}
			}

			require.Equal(t, Downloading, d.GetState())
			require.NotNil(t, d.picker.Load(), "returning to Downloading must recreate picker")
			require.NotSame(t, p0, d.picker.Load())
			fresh := d.picker.Load().PickAndClaim(nil, PickRequest{
				Bitfield:  fullPeerBitmap(d.info.NumPieces),
				NumBlocks: 1,
				PeerID:    2,
			})
			require.NotEmpty(t, fresh, "new picker must accept claims immediately after transition")
		})
	}
}

// TestPickerInitialStateOnlyInDownloadStates checks initial construction and Start.
func TestPickerInitialStateOnlyInDownloadStates(t *testing.T) {
	info := twoFilePickerInfo(t)
	for _, state := range []State{Stopped, Seeding, Downloading, PendingDownloading} {
		t.Run(state.String(), func(t *testing.T) {
			d := newPickerLifecycleFixture(t, info, state)
			switch state {
			case Downloading, PendingDownloading:
				require.NotNil(t, d.picker.Load())
			default:
				require.Nil(t, d.picker.Load(), "picker must not be allocated for state %s", state)
			}
		})
	}

	d := newPickerLifecycleFixture(t, info, Stopped)
	require.NoError(t, d.Start())
	require.Equal(t, Downloading, d.GetState())
	require.NotNil(t, d.picker.Load())
}

// TestSetFilePrioritySeedingFileSelectionLifecycle covers both directions of
// file priority changes between seeding and downloading, and SetFilePriority
// into Seeding releasing the picker.
func TestSetFilePrioritySeedingFileSelectionLifecycle(t *testing.T) {
	info := twoFilePickerInfo(t)
	d := newPickerLifecycleFixture(t, info, Seeding)

	// Partial seed: only file 0 selected and completed; file 1 not selected.
	d.selectedFilesSet.Unset(1)
	d.wantedBm.Clear()
	d.wantedBm.Set(0)
	d.completedBm.Clear()
	d.completedBm.Set(0)
	d.setMissingFromWantedSync()
	require.True(t, d.isComplete())
	require.Nil(t, d.picker.Load())

	// Reselect missing file 1: must enter Downloading with a working picker.
	require.NoError(t, d.SetFilePriority([]int{1}, 1))
	require.Equal(t, Downloading, d.GetState(), "Seeding with missing wanted pieces must return to Downloading")
	p1 := d.picker.Load()
	require.NotNil(t, p1)
	require.True(t, d.missingBm.Contains(1))
	require.False(t, d.missingBm.Contains(0))

	claims := p1.PickAndClaim(nil, PickRequest{
		Bitfield:  fullPeerBitmap(info.NumPieces),
		NumBlocks: 1,
		PeerID:    7,
	})
	require.Len(t, claims, 1)
	require.Equal(t, uint32(1), claims[0].Block.PieceIndex, "only piece of unselected-then-selected file should be missing")

	// Unselect file 1 again: becomes complete and transitions to Seeding, releasing picker and claims.
	require.NoError(t, d.SetFilePriority([]int{1}, 0))
	require.Equal(t, Seeding, d.GetState())
	require.Nil(t, d.picker.Load(), "SetFilePriority into Seeding must release picker")
	require.Zero(t, p1.DebugStats().ActiveClaims, "claims on picker must be released before detaching")

	// Incomplete Stopped stays Stopped on unrelated priority update, then Start recreates picker.
	d2 := newPickerLifecycleFixture(t, info, Stopped)
	d2.completedBm.Set(0)
	d2.setMissingFromWantedSync()
	require.False(t, d2.isComplete())
	require.Nil(t, d2.picker.Load())
	require.NoError(t, d2.SetFilePriority([]int{0}, 1))
	require.Equal(t, Stopped, d2.GetState())
	require.Nil(t, d2.picker.Load())

	require.NoError(t, d2.Start())
	require.Equal(t, Downloading, d2.GetState())
	require.NotNil(t, d2.picker.Load())
}
