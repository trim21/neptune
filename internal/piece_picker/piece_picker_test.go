// Copyright 2024 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package piece_picker

import (
	"testing"

	"github.com/stretchr/testify/require"

	"neptune/internal/pkg/bm"
)

// TestResetPieceIntoCandidates verifies that after a hash failure,
// the piece is re-added to the picker's candidate list and can be picked again.
func TestResetPieceIntoCandidates(t *testing.T) {
	const numPieces = uint32(4)
	const blocksPerPiece = uint32(4)

	pp := newTestPicker(numPieces, blocksPerPiece)

	// Complete piece 1 first (so numCompletedPieces > 0, avoiding startup mode).
	respondPieceForTest(t, pp, 1, 1)
	pp.missingBm.Unset(1)
	pp.WeHave(1)

	// Download piece 0: all blocks requested and responded.
	respondPieceForTest(t, pp, 0, 2)

	// Verify piece 0 is NOT pickable (allBlocksResponded, waiting for hash).
	bitfield := bm.NewLockFreeBitmap(numPieces)
	bitfield.Fill()
	result := PickResult{}
	result = pp.PickPieces(bitfield, false, nil, bm.NewLockFreeBitmap(numPieces), 100, 0, nil, false, 0, result)
	for _, fb := range result.FreeBlocks {
		if fb.PieceIndex == 0 {
			t.Fatal("piece 0 should not be pickable before resetPiece")
		}
	}

	// Simulate hash failure: resetPiece.
	pp.ResetPiece(0)

	// After resetPiece, piece 0 should be pickable again.
	result.FreeBlocks = result.FreeBlocks[:0]
	result.BusyBlocks = result.BusyBlocks[:0]
	result = pp.PickPieces(bitfield, false, nil, bm.NewLockFreeBitmap(numPieces), 100, 0, nil, false, 0, result)

	found := false
	for _, fb := range result.FreeBlocks {
		if fb.PieceIndex == 0 {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("piece 0 should be pickable after resetPiece")
	}
}

// newRarestFirstTestPicker returns a picker with pieces 0 and 1 missing and
// piece 2 completed, so picking skips startup mode and exercises priority order.
func newRarestFirstTestPicker(t *testing.T) *PiecePicker {
	t.Helper()

	pp := newTestPicker(3, 1)
	respondPieceForTest(t, pp, 2, 1)
	pp.missingBm.Unset(2)
	pp.WeHave(2)
	return pp
}

func setForTests(piece uint32) *bm.LockFreeBitmap {
	b := bm.NewLockFreeBitmap(3)
	b.Set(piece)
	return b
}

func TestRarestFirstPicksRarestPiece(t *testing.T) {
	pp := newRarestFirstTestPicker(t)

	// Piece 0 is common (availability 3), piece 1 is rarer (availability 1).
	pp.IncRefcount(0)
	pp.IncRefcounts(setForTests(0))
	pp.IncRefcounts(setForTests(0))
	pp.IncRefcount(1)

	peer := newPickerTestPeer(t, pp, 10)
	claims := peer.pick(pickRequestForTest(pp, 10, 1))
	require.Len(t, claims, 1)
	require.Equal(t, uint32(1), claims[0].Block.PieceIndex)
}

func TestRarestFirstRebuildsAfterAvailabilityChange(t *testing.T) {
	pp := newRarestFirstTestPicker(t)

	pp.IncRefcount(0)
	pp.IncRefcounts(setForTests(0))
	pp.IncRefcounts(setForTests(0))
	pp.IncRefcount(1)

	peer := newPickerTestPeer(t, pp, 10)
	claims := peer.pick(pickRequestForTest(pp, 10, 1))
	require.Len(t, claims, 1)
	require.Equal(t, uint32(1), claims[0].Block.PieceIndex)
	require.True(t, peer.release(claims[0]))

	// Piece 0 becomes rarer (availability 1) than piece 1 (availability 3).
	pp.DecRefcounts(setForTests(0))
	pp.DecRefcount(0)
	pp.IncRefcount(1)
	pp.IncRefcounts(setForTests(1))

	claims = peer.pick(pickRequestForTest(pp, 10, 1))
	require.Len(t, claims, 1)
	require.Equal(t, uint32(0), claims[0].Block.PieceIndex)
}

func TestSequentialIgnoresAvailability(t *testing.T) {
	pp := newRarestFirstTestPicker(t)
	pp.SetStrategy(StrategySequential)

	pp.IncRefcount(0)
	pp.IncRefcounts(setForTests(0))
	pp.IncRefcounts(setForTests(0))
	pp.IncRefcount(1)

	peer := newPickerTestPeer(t, pp, 10)
	claims := peer.pick(pickRequestForTest(pp, 10, 1))
	require.Len(t, claims, 1)
	require.Equal(t, uint32(0), claims[0].Block.PieceIndex)
}
