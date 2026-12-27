// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package web_test

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"neptune/internal/client"
	"neptune/internal/config"
	"neptune/internal/web"
	"neptune/internal/web/jsonrpc"
)

func TestSetSeedingLimitsRPC(t *testing.T) {
	prometheus.DefaultRegisterer = prometheus.NewRegistry()
	prometheus.DefaultGatherer = prometheus.DefaultRegisterer.(prometheus.Gatherer)

	tmpDir := t.TempDir()
	torrentPath := filepath.Join("..", "metainfo", "testdata", "archlinux-2011.08.19-netinstall-i686.iso.torrent")
	torrentData, err := os.ReadFile(torrentPath)
	require.NoError(t, err)

	cfg := config.Config{
		App: config.Application{
			DownloadDir:           filepath.Join(tmpDir, "downloads"),
			MaxHTTPParallel:       10,
			P2PPort:               0,
			MaxRequestBodySize:    50 << 20,
			SeedRatioLimit:        1.5,
			SeedTimeLimit:         30 * time.Minute,
			SeedIdleLimit:         10 * time.Minute,
			SeedLimitAction:       "stop",
			GlobalConnectionLimit: 10,
		},
	}
	sessionPath := filepath.Join(tmpDir, "session")
	require.NoError(t, os.MkdirAll(sessionPath, 0o755))
	cl := client.New(cfg, sessionPath, false)
	defer cl.Shutdown()

	token := "seeding-limit-token"
	server := httptest.NewServer(web.New(cl, token, false))
	defer server.Close()
	url := server.URL + "/json_rpc"

	resp := makeJSONRPCRequest(t, url, token, "torrent.add", map[string]any{
		"torrent_file": torrentData,
		"download_dir": cfg.App.DownloadDir,
	})
	requireNoRPCError(t, resp)
	var added map[string]string
	require.NoError(t, json.Unmarshal(resp.Result, &added))
	infoHash := added[keyInfoHash]

	type torrentEntry struct {
		Hash             string  `json:"hash"`
		SeedLimitAction  string  `json:"seed_limit_action"`
		SeedRatioLimit   float64 `json:"seed_ratio_limit"`
		SeedTimeLimitSec int64   `json:"seed_time_limit_sec"`
		SeedIdleLimitSec int64   `json:"seed_idle_limit_sec"`
	}
	listOne := func() torrentEntry {
		listResp := makeJSONRPCRequest(t, url, token, "torrent.list", struct{}{})
		requireNoRPCError(t, listResp)
		var r struct {
			Torrents []torrentEntry `json:"torrents"`
		}
		require.NoError(t, json.Unmarshal(listResp.Result, &r))
		require.Len(t, r.Torrents, 1)
		return r.Torrents[0]
	}

	entry := listOne()
	require.InDelta(t, 1.5, entry.SeedRatioLimit, 1e-9)
	require.Equal(t, int64(1800), entry.SeedTimeLimitSec)
	require.Equal(t, int64(600), entry.SeedIdleLimitSec)
	require.Equal(t, "stop", entry.SeedLimitAction)

	ratio := 2.5
	seedSec := int64(3600)
	idleSec := int64(0)
	action := "remove"
	resp = makeJSONRPCRequest(t, url, token, "torrent.set_seeding_limits", map[string]any{
		keyInfoHash:           infoHash,
		"seed_ratio_limit":    ratio,
		"seed_time_limit_sec": seedSec,
		"seed_idle_limit_sec": idleSec,
		"seed_limit_action":   action,
	})
	requireNoRPCError(t, resp)
	entry = listOne()
	require.InDelta(t, 2.5, entry.SeedRatioLimit, 1e-9)
	require.Equal(t, int64(3600), entry.SeedTimeLimitSec)
	require.Zero(t, entry.SeedIdleLimitSec)
	require.Equal(t, "remove", entry.SeedLimitAction)

	// nil fields leave unspecified overrides unchanged; explicit 0 disables one limit.
	ratioZero := 0.0
	resp = makeJSONRPCRequest(t, url, token, "torrent.set_seeding_limits", map[string]any{
		keyInfoHash:        infoHash,
		"seed_ratio_limit": ratioZero,
	})
	requireNoRPCError(t, resp)
	entry = listOne()
	require.Zero(t, entry.SeedRatioLimit)
	require.Equal(t, int64(3600), entry.SeedTimeLimitSec)

	// clear returns all fields to global config values.
	resp = makeJSONRPCRequest(t, url, token, "torrent.set_seeding_limits", map[string]any{
		keyInfoHash: infoHash,
		"clear":     true,
	})
	requireNoRPCError(t, resp)
	entry = listOne()
	require.InDelta(t, 1.5, entry.SeedRatioLimit, 1e-9)
	require.Equal(t, int64(1800), entry.SeedTimeLimitSec)
	require.Equal(t, int64(600), entry.SeedIdleLimitSec)
	require.Equal(t, "stop", entry.SeedLimitAction)

	// Negative numbers and invalid actions are parameter errors.
	negRatio := -0.1
	negSec := int64(-1)
	badAction := "delete"
	for _, params := range []map[string]any{
		{keyInfoHash: infoHash, "seed_ratio_limit": negRatio},
		{keyInfoHash: infoHash, "seed_time_limit_sec": negSec},
		{keyInfoHash: infoHash, "seed_idle_limit_sec": negSec},
		{keyInfoHash: infoHash, "seed_limit_action": badAction},
	} {
		resp = makeJSONRPCRequest(t, url, token, "torrent.set_seeding_limits", params)
		require.NotNil(t, resp.Error, "params: %v", params)
		require.Equal(t, int(jsonrpc.CodeInvalidParams), resp.Error.Code)
	}
}
