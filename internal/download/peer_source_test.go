// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

//go:build !release

package download

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"neptune/internal/piece_store"
)

func TestPeerSourceLifecycleDispatch(t *testing.T) {
	d := newTestDownload(t, 4, 1, piece_store.NewMemStore)

	d.syncPeerSourceState(Downloading)
	assert.True(t, d.tracker.IsActive(), "trackerSource must start Trackers on Downloading")

	d.syncPeerSourceState(Stopped)
	assert.False(t, d.tracker.IsActive(), "trackerSource must stop Trackers on Stopped")
}

func TestPeerSourceNilSafety(t *testing.T) {
	d := &Download{}
	d.syncPeerSourceState(Downloading)
	d.syncPeerSourceState(Stopped)
}
