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
	select {
	case <-d.dht.wakeCh:
	default:
		t.Fatal("dhtSource must be notified on Downloading via syncPeerSourceState")
	}

	d.syncPeerSourceState(Stopped)
	assert.False(t, d.tracker.IsActive(), "trackerSource must stop Trackers on Stopped")
	select {
	case <-d.dht.wakeCh:
	default:
		t.Fatal("dhtSource must be notified on Stopped via syncPeerSourceState")
	}
}

func TestDownloadReannounceSignalsDHT(t *testing.T) {
	d := newTestDownload(t, 4, 1, piece_store.NewMemStore)
	d.state.Store(uint32(Downloading))

	d.Reannounce()
	select {
	case <-d.dht.wakeCh:
	default:
		t.Fatal("Reannounce must signal DHT source")
	}
}

func TestPeerSourceNilSafety(t *testing.T) {
	d := &Download{}
	d.syncPeerSourceState(Downloading)
	d.syncPeerSourceState(Stopped)
	assert.False(t, d.Reannounce())
}
