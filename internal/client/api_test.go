// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

//go:build !release

package client

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"neptune/internal/config"
	"neptune/internal/pkg/bm"
	"neptune/internal/session/store"
)

func TestAddTrackerSchemes(t *testing.T) {
	resetMetrics()
	sessionPath := t.TempDir()
	hash := writeTorrentFile(t, sessionPath, "scheme-test.data")

	cfg := config.Config{App: config.Application{
		P2PPort:                randomPort(t),
		MaxHTTPParallel:        4,
		GlobalConnectionLimit:  100,
		TorrentConnectionLimit: 20,
	}}
	c := New(cfg, sessionPath, false)
	require.NoError(t, c.session.Store.Upsert(&store.Resume{
		BasePath: filepath.Join(t.TempDir(), "data"),
		InfoHash: hash.Hex(),
		Bitfield: bm.New(1).Bitfield(),
		State:    store.ResumeStopped,
	}))
	require.NoError(t, c.Start())
	t.Cleanup(c.Shutdown)

	require.NoError(t, c.AddTracker(hash, "udp://127.0.0.1:6969/announce", 0))
	require.NoError(t, c.AddTracker(hash, "https://example.invalid/announce", 1))

	require.ErrorIs(t, c.AddTracker(hash, "ftp://example.invalid/announce", 0), errTrackerURLBadScheme)
	require.ErrorIs(t, c.AddTracker(hash, "udp:///announce", 0), errTrackerURLMissingHost)

	infos := c.GetTorrentTrackers(hash)
	urls := make([]string, 0, len(infos))
	for _, info := range infos {
		urls = append(urls, info.URL)
	}
	require.Contains(t, urls, "udp://127.0.0.1:6969/announce")
}
