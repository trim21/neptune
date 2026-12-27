// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package client

import (
	"crypto/sha1"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/trim21/go-bencode"

	"neptune/internal/config"
	"neptune/internal/download"
	"neptune/internal/meta"
	"neptune/internal/metainfo"
	"neptune/internal/pkg/bm"
	"neptune/internal/pkg/timestamp"
	"neptune/internal/session/store"
)

func TestSeedingLimitDecision(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	t.Run("ratio denominator protects pure seeding and uses max(downloaded,totalLength)", func(t *testing.T) {
		limits := SeedingLimits{RatioLimit: 0.5}
		// Pure seeding: uploaded / downloaded would be infinite, but
		// uploaded / totalLength = 400/1000 = 0.4 < 0.5.
		var p seedingLimitProgress
		_, reached := seedingLimitDecision(limits, download.SeedingLimitStats{
			State: Seeding, Uploaded: 400, Downloaded: 0, TotalLength: 1000,
		}, &p, t0)
		assert.False(t, reached)

		_, reached = seedingLimitDecision(limits, download.SeedingLimitStats{
			State: Seeding, Uploaded: 500, Downloaded: 0, TotalLength: 1000,
		}, &p, t0)
		assert.True(t, reached)

		// downloaded > totalLength: denominator is downloaded (2000), ratio 0.25 < 0.5.
		_, reached = seedingLimitDecision(limits, download.SeedingLimitStats{
			State: Seeding, Uploaded: 500, Downloaded: 2000, TotalLength: 1000,
		}, &p, t0)
		assert.False(t, reached)
	})

	t.Run("ratio below and at limit", func(t *testing.T) {
		limits := SeedingLimits{RatioLimit: 2.0, Action: config.SeedLimitActionStop}
		var p seedingLimitProgress
		_, reached := seedingLimitDecision(limits, download.SeedingLimitStats{
			State: Seeding, Uploaded: 1999, Downloaded: 1000, TotalLength: 1000,
		}, &p, t0)
		assert.False(t, reached)
		action, reached := seedingLimitDecision(limits, download.SeedingLimitStats{
			State: Seeding, Uploaded: 2000, Downloaded: 1000, TotalLength: 1000,
		}, &p, t0)
		assert.True(t, reached)
		assert.Equal(t, config.SeedLimitActionStop, action)
	})

	t.Run("seed time from CompletedAt and fallback when unset", func(t *testing.T) {
		limits := SeedingLimits{SeedTimeLimit: time.Hour}
		var p seedingLimitProgress
		_, reached := seedingLimitDecision(limits, download.SeedingLimitStats{
			State: Seeding, CompletedAt: t0.Add(-59 * time.Minute),
		}, &p, t0)
		assert.False(t, reached)
		_, reached = seedingLimitDecision(limits, download.SeedingLimitStats{
			State: Seeding, CompletedAt: t0.Add(-time.Hour),
		}, &p, t0)
		assert.True(t, reached)

		// CompletedAt unset: falls back to first observation in Seeding, never moves backwards.
		var fallback seedingLimitProgress
		_, reached = seedingLimitDecision(limits, download.SeedingLimitStats{State: Seeding}, &fallback, t0)
		assert.False(t, reached)
		_, reached = seedingLimitDecision(limits, download.SeedingLimitStats{State: Seeding}, &fallback, t0.Add(59*time.Minute))
		assert.False(t, reached)
		_, reached = seedingLimitDecision(limits, download.SeedingLimitStats{State: Seeding}, &fallback, t0.Add(time.Hour))
		assert.True(t, reached)
	})

	t.Run("idle based on uploaded counter increments with grace on start", func(t *testing.T) {
		limits := SeedingLimits{SeedIdleLimit: 10 * time.Minute}
		var p seedingLimitProgress
		_, reached := seedingLimitDecision(limits, download.SeedingLimitStats{
			State: Seeding, Uploaded: 100,
		}, &p, t0)
		assert.False(t, reached)
		_, reached = seedingLimitDecision(limits, download.SeedingLimitStats{
			State: Seeding, Uploaded: 100,
		}, &p, t0.Add(9*time.Minute))
		assert.False(t, reached)
		// Upload progress at 9m30s resets the idle timer.
		_, reached = seedingLimitDecision(limits, download.SeedingLimitStats{
			State: Seeding, Uploaded: 150,
		}, &p, t0.Add(9*time.Minute+30*time.Second))
		assert.False(t, reached)
		_, reached = seedingLimitDecision(limits, download.SeedingLimitStats{
			State: Seeding, Uploaded: 150,
		}, &p, t0.Add(19*time.Minute))
		assert.False(t, reached)
		_, reached = seedingLimitDecision(limits, download.SeedingLimitStats{
			State: Seeding, Uploaded: 150,
		}, &p, t0.Add(19*time.Minute+30*time.Second))
		assert.True(t, reached)
	})

	t.Run("all zero limits never trigger and non-Seeding never triggers", func(t *testing.T) {
		heavy := download.SeedingLimitStats{
			State: Seeding, Uploaded: 1 << 40, Downloaded: 1, TotalLength: 100, CompletedAt: t0.Add(-100 * time.Hour),
		}
		var p seedingLimitProgress
		_, reached := seedingLimitDecision(SeedingLimits{}, heavy, &p, t0)
		assert.False(t, reached)

		limits := SeedingLimits{RatioLimit: 0.01, SeedTimeLimit: time.Second, SeedIdleLimit: time.Second}
		for _, state := range []State{Stopped, Downloading, Checking, PendingDownloading, Moving, StateError} {
			_, reached := seedingLimitDecision(limits, download.SeedingLimitStats{
				State: state, Uploaded: 1 << 30, TotalLength: 1, CompletedAt: t0.Add(-time.Hour),
			}, &p, t0)
			assert.False(t, reached, "state %v", state)
		}
	})
}

func writeSeedingTestTorrent(t *testing.T, sessionPath string) (metainfo.Hash, meta.Info, int64) {
	t.Helper()
	pieceLength := int64(4 * 16 * 1024)
	digest := sha1.Sum(make([]byte, pieceLength))
	infoBytes, err := bencode.Marshal(metainfo.Info{
		Name:        "seed-test.data",
		Pieces:      digest[:],
		PieceLength: pieceLength,
		Length:      pieceLength,
	})
	require.NoError(t, err)

	m := &metainfo.MetaInfo{InfoBytes: infoBytes}
	info, err := meta.FromTorrent(*m)
	require.NoError(t, err)

	dir := filepath.Join(sessionPath, "torrents", info.Hash.Hex()[:2], info.Hash.Hex()[2:4])
	require.NoError(t, os.MkdirAll(dir, 0o755))
	raw, err := bencode.Marshal(m)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, info.Hash.Hex()+".torrent"), raw, 0o644))
	return info.Hash, info, pieceLength
}

func TestCheckSeedingLimitsStopAndRemoveKeepData(t *testing.T) {
	for _, action := range []string{config.SeedLimitActionStop, config.SeedLimitActionRemove} {
		t.Run(action, func(t *testing.T) {
			prometheus.DefaultRegisterer = prometheus.NewRegistry()
			prometheus.DefaultGatherer = prometheus.DefaultRegisterer.(prometheus.Gatherer)

			sessionPath := t.TempDir()
			basePath := t.TempDir()
			h, info, pieceLength := writeSeedingTestTorrent(t, sessionPath)
			dataFile := filepath.Join(basePath, info.Files[0].Path)
			require.NoError(t, os.WriteFile(dataFile, make([]byte, pieceLength), 0o644))

			cfg := config.Config{App: config.Application{
				DownloadDir:            basePath,
				P2PPort:                0,
				MaxHTTPParallel:        4,
				GlobalConnectionLimit:  10,
				TorrentConnectionLimit: 10,
				SeedRatioLimit:         100, // global alone would not trigger
				SeedLimitAction:        config.SeedLimitActionStop,
			}}
			c := New(cfg, sessionPath, false)
			t.Cleanup(c.Shutdown)

			pieces := bm.New(info.NumPieces)
			pieces.Fill()
			r := &store.Resume{
				BasePath:    basePath,
				InfoHash:    h.Hex(),
				Bitfield:    pieces.Bitfield(),
				State:       store.ResumeActive,
				CompletedAt: timestamp.New(time.Now().Add(-2 * time.Hour)),
				Uploaded:    pieceLength,
				Downloaded:  0,
			}
			require.NoError(t, c.session.Store.Upsert(r))
			require.NoError(t, c.loadFromResume(*r, 1))

			c.m.RLock()
			require.Len(t, c.downloads, 1)
			d := c.downloads[0]
			c.m.RUnlock()
			require.True(t, d.HasState(Seeding))

			// Per-torrent override: ratio 0.5 (uploaded/totalLength = 1.0) and explicit action.
			ratio := 0.5
			actionCopy := action
			require.NoError(t, c.SetSeedingLimits(h, &ratio, nil, nil, &actionCopy, false))

			// Overrides survive resume reload.
			all, err := c.session.Store.All()
			require.NoError(t, err)
			require.Len(t, all, 1)
			require.NotNil(t, all[0].SeedRatioLimit)
			assert.InDelta(t, 0.5, *all[0].SeedRatioLimit, 1e-9)

			progress := make(map[metainfo.Hash]seedingLimitProgress)
			c.checkSeedingLimits(time.Now(), progress)

			if action == config.SeedLimitActionStop {
				assert.True(t, d.HasState(Stopped))
				savedRows, listErr := c.session.Store.All()
				require.NoError(t, listErr)
				require.Len(t, savedRows, 1)
				assert.Equal(t, store.ResumeStopped, savedRows[0].State)
				// Restart/load cycle preserves persisted override and resume fields.
				reloaded, loadErr := download.LoadFromResume(c.session, savedRows[0], 0)
				require.NoError(t, loadErr)
				require.NotNil(t, reloaded.GetSeedingLimits().SeedRatioLimit)
				assert.InDelta(t, 0.5, *reloaded.GetSeedingLimits().SeedRatioLimit, 1e-9)
				reloaded.Close()
			} else {
				list := c.GetTorrentList(nil)
				assert.Empty(t, list.Torrents)
				count, countErr := c.session.Store.Count()
				err = countErr
				require.NoError(t, err)
				assert.Zero(t, count)
			}

			// Neither action may delete data files on disk.
			_, err = os.Stat(dataFile)
			require.NoError(t, err)

			// Re-running check after trigger must be a no-op (not Seeding / removed).
			c.checkSeedingLimits(time.Now(), progress)
		})
	}
}

func TestSeedingLimitsOverrideZeroDisablesGlobalAndClear(t *testing.T) {
	prometheus.DefaultRegisterer = prometheus.NewRegistry()
	prometheus.DefaultGatherer = prometheus.DefaultRegisterer.(prometheus.Gatherer)

	sessionPath := t.TempDir()
	basePath := t.TempDir()
	h, info, pieceLength := writeSeedingTestTorrent(t, sessionPath)
	require.NoError(t, os.WriteFile(filepath.Join(basePath, info.Files[0].Path), make([]byte, pieceLength), 0o644))

	cfg := config.Config{App: config.Application{
		DownloadDir:            basePath,
		P2PPort:                0,
		MaxHTTPParallel:        4,
		GlobalConnectionLimit:  10,
		TorrentConnectionLimit: 10,
		SeedRatioLimit:         1.0,
		SeedTimeLimit:          30 * time.Minute,
		SeedLimitAction:        config.SeedLimitActionStop,
	}}
	c := New(cfg, sessionPath, false)
	t.Cleanup(c.Shutdown)

	pieces := bm.New(info.NumPieces)
	pieces.Fill()
	require.NoError(t, c.loadFromResume(store.Resume{
		BasePath: basePath, InfoHash: h.Hex(), Bitfield: pieces.Bitfield(), State: store.ResumeActive, Uploaded: pieceLength,
	}, 1))

	zero := 0.0
	remove := config.SeedLimitActionRemove
	require.NoError(t, c.SetSeedingLimits(h, &zero, nil, nil, &remove, false))

	c.m.RLock()
	d := c.downloads[0]
	c.m.RUnlock()

	list := c.GetTorrentList(nil)
	require.Len(t, list.Torrents, 1)
	assert.Zero(t, list.Torrents[0].SeedRatioLimit)
	assert.Equal(t, int64(1800), list.Torrents[0].SeedTimeLimitSec)
	assert.Equal(t, config.SeedLimitActionRemove, list.Torrents[0].SeedLimitAction)

	// Ratio 0 disables the global ratio limit; not enough seed time yet -> stays Seeding.
	c.checkSeedingLimits(time.Now(), make(map[metainfo.Hash]seedingLimitProgress))
	assert.True(t, d.HasState(Seeding))

	// clear restores global limits.
	require.NoError(t, c.SetSeedingLimits(h, nil, nil, nil, nil, true))
	list = c.GetTorrentList(nil)
	require.Len(t, list.Torrents, 1)
	assert.InDelta(t, 1.0, list.Torrents[0].SeedRatioLimit, 1e-9)
	assert.Equal(t, config.SeedLimitActionStop, list.Torrents[0].SeedLimitAction)

	// Negative RPC-equivalent values are rejected at client boundary too.
	neg := -1.0
	require.Error(t, c.SetSeedingLimits(h, &neg, nil, nil, nil, false))
	negSec := int64(-5)
	require.Error(t, c.SetSeedingLimits(h, nil, &negSec, nil, nil, false))
	badAction := "delete"
	require.Error(t, c.SetSeedingLimits(h, nil, nil, nil, &badAction, false))
}
