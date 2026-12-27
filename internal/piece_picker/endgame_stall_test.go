// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package piece_picker

import (
	"testing"

	"neptune/internal/pkg/bm"
)

// TestEndgameNoFreeBlocks reproduces the 99% stall where all remaining
// blocks are either requested (from stale/disconnected peers) or responded
// (pending hash check), with zero free blocks. The endgame should return
// busy blocks so the peer can re-request them.
func TestEndgameNoFreeBlocks(t *testing.T) {
	pp := newTestPicker(5, 4)
	bitfield := bm.NewLockFreeBitmap(pp.info.NumPieces)
	bitfield.Fill()

	// Complete pieces 0-2.
	for pi := range uint32(3) {
		respondPieceForTest(t, pp, pi, uint64(pi+1))
		pp.missingBm.Unset(pi)
		pp.WeHave(pi)
	}

	// Piece 3: all blocks responded (pending hash check).
	respondPieceForTest(t, pp, 3, 4)

	// Piece 4: 2 requested, 2 responded, 0 free.
	peer := newPickerTestPeer(t, pp, 5)
	claims := peer.pickPiece(4, 4)
	if len(claims) != 4 {
		t.Fatalf("claimed %d blocks for piece 4, want 4", len(claims))
	}
	for _, claim := range claims[:2] {
		if !peer.accept(claim) {
			t.Fatalf("failed to accept claim %+v", claim.Block)
		}
	}

	result := pp.PickPieces(bitfield, false, nil, bm.NewLockFreeBitmap(pp.info.NumPieces), 4, 0, nil, false, 0, PickResult{})

	if len(result.FreeBlocks) == 0 && len(result.BusyBlocks) == 0 {
		t.Error("BUG: pickPieces returned empty when busy blocks exist (99% stall)")
	}

	if len(result.BusyBlocks) > 0 {
		for _, bb := range result.BusyBlocks {
			if bb.PieceIndex < 4 {
				t.Error("busy block from non-target piece")
			}
		}
	}
}

// TestEndgameAfterResumeWithCompletedPieces verifies that a picker built for a
// partially completed download only counts missing pieces as free, so endgame
// activates once all missing blocks have live claims.
func TestEndgameAfterResumeWithCompletedPieces(t *testing.T) {
	pp := newTestPickerWithMissing(2, 4, 1) // piece 0 completed, piece 1 missing
	if got := pp.DebugStats().FreeBlocks; got != 4 {
		t.Fatalf("initial free blocks = %d, want 4", got)
	}

	bitfield := bm.NewLockFreeBitmap(pp.info.NumPieces)
	bitfield.Fill()
	peer := newPickerTestPeer(t, pp, 1)
	claims := peer.pickPiece(1, 4)
	if len(claims) != 4 {
		t.Fatalf("claimed %d blocks for missing piece, want 4", len(claims))
	}

	result := pp.PickPieces(bitfield, false, nil, bm.NewLockFreeBitmap(pp.info.NumPieces), 1, 0, nil, false, 2, PickResult{})
	if len(result.BusyBlocks) == 0 {
		t.Fatal("resumed picker did not enter endgame after all missing blocks were claimed")
	}
	for _, bb := range result.BusyBlocks {
		if bb.PieceIndex != 1 {
			t.Fatalf("unexpected busy block %+v from completed piece", bb)
		}
	}

	duplicate := pp.PickAndClaim(nil, PickRequest{
		Bitfield:      bitfield,
		BlockedPieces: bm.NewLockFreeBitmap(pp.info.NumPieces),
		PeerID:        2,
		NumBlocks:     1,
	})
	if len(duplicate) != 1 {
		t.Fatalf("endgame peer claimed %d blocks, want 1 duplicate claim", len(duplicate))
	}
	if !pp.ReleaseClaim(duplicate[0]) {
		t.Fatal("failed to release duplicate claim")
	}
}

// TestNewPickerAllMissingStartsNonEndgame verifies that a picker without
// completed pieces still treats every missing block as free.
func TestNewPickerAllMissingStartsNonEndgame(t *testing.T) {
	pp := newTestPicker(2, 4)
	if got := pp.DebugStats().FreeBlocks; got != 8 {
		t.Fatalf("initial free blocks = %d, want 8", got)
	}

	bitfield := bm.NewLockFreeBitmap(pp.info.NumPieces)
	bitfield.Fill()
	peer := newPickerTestPeer(t, pp, 1)
	claims := peer.pickPiece(0, 4)
	if len(claims) != 4 {
		t.Fatalf("claimed %d blocks for piece 0, want 4", len(claims))
	}

	result := pp.PickPieces(bitfield, false, nil, bm.NewLockFreeBitmap(pp.info.NumPieces), 4, 0, nil, false, 2, PickResult{})
	if len(result.FreeBlocks) != 4 || len(result.BusyBlocks) != 0 {
		t.Fatalf("free=%d busy=%d, want 4 free blocks from piece 1 and no endgame busy blocks", len(result.FreeBlocks), len(result.BusyBlocks))
	}
}
