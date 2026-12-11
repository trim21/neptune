// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

//go:build !release

package client

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"neptune/internal/config"
	"neptune/internal/metainfo"
	"neptune/internal/pkg/bm"
	"neptune/internal/session/store"
)

func TestSetComment(t *testing.T) {
	resetMetrics()
	sessionPath := t.TempDir()
	hash := writeTorrentFile(t, sessionPath, "test.data")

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

	require.NoError(t, c.SetComment(hash, "local comment"))

	info, err := c.GetTorrent(hash)
	require.NoError(t, err)
	require.Equal(t, "local comment", info.Comment)

	all, err := c.session.Store.All()
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.Equal(t, "local comment", all[0].Comment)

	require.Error(t, c.SetComment(metainfo.Hash{}, "x"))
}
