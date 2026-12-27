// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

//go:build !release

package download

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPickerRebuildRestoresPeerAvailability(t *testing.T) {
	d := newPickerLifecycleFixture(t, twoFilePickerInfo(t), Downloading)
	oldPicker := d.picker.Load()

	p := newMockPeer()
	p.setNumPieces(d.info.NumPieces)
	p.PeerBitmap().Set(0)
	d.peerList.activeByID.Store(p.ID(), p)

	_, err := d.transition(Stopped)
	require.NoError(t, err)
	_, err = d.transition(Downloading)
	require.NoError(t, err)

	newPicker := d.picker.Load()
	require.NotSame(t, oldPicker, newPicker)
	require.True(t, newPicker.PieceIsAvailable(0))
	require.False(t, newPicker.PieceIsAvailable(1))
}
