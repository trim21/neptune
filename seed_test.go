// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

//go:build (windows && (amd64 || arm64)) || (darwin && (amd64 || arm64)) || (linux && (amd64 || arm64))

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"neptune/internal/client"
	"neptune/internal/meta"
)

func writeSeedTestFile(t *testing.T, path string, size int) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, make([]byte, size), 0o644))
}

func TestResolveSeedBasePath(t *testing.T) {
	t.Run("single file directly in data path", func(t *testing.T) {
		dir := t.TempDir()
		writeSeedTestFile(t, filepath.Join(dir, "foo.iso"), 16)

		info := meta.Info{
			Name:  "foo.iso",
			Files: []meta.File{{Path: "foo.iso", Length: 16}},
		}

		got, err := resolveSeedBasePath(info, dir)
		require.NoError(t, err)
		assert.Equal(t, dir, got)
	})

	t.Run("multi file under data path joined with torrent name", func(t *testing.T) {
		dir := t.TempDir()
		info := meta.Info{
			Name: "my-pack",
			Files: []meta.File{
				{Path: filepath.Join("sub", "a.bin"), Length: 10},
				{Path: "b.bin", Length: 20},
			},
		}
		for _, f := range info.Files {
			writeSeedTestFile(t, filepath.Join(dir, info.Name, f.Path), int(f.Length))
		}

		got, err := resolveSeedBasePath(info, dir)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dir, "my-pack"), got)
	})

	t.Run("base path takes priority over torrent name subdir", func(t *testing.T) {
		dir := t.TempDir()
		info := meta.Info{
			Name:  "pack",
			Files: []meta.File{{Path: "data.bin", Length: 8}},
		}
		writeSeedTestFile(t, filepath.Join(dir, "data.bin"), 8)
		writeSeedTestFile(t, filepath.Join(dir, "pack", "data.bin"), 8)

		got, err := resolveSeedBasePath(info, dir)
		require.NoError(t, err)
		assert.Equal(t, dir, got)
	})

	t.Run("single file exact file path", func(t *testing.T) {
		dir := t.TempDir()
		filePath := filepath.Join(dir, "foo.iso")
		writeSeedTestFile(t, filePath, 32)

		info := meta.Info{
			Name:  "foo.iso",
			Files: []meta.File{{Path: "foo.iso", Length: 32}},
		}

		got, err := resolveSeedBasePath(info, filePath)
		require.NoError(t, err)
		assert.Equal(t, dir, got)
	})

	t.Run("size mismatch on base falls back to torrent name subdir", func(t *testing.T) {
		dir := t.TempDir()
		info := meta.Info{
			Name:  "pack",
			Files: []meta.File{{Path: "data.bin", Length: 64}},
		}
		writeSeedTestFile(t, filepath.Join(dir, "data.bin"), 5)
		writeSeedTestFile(t, filepath.Join(dir, "pack", "data.bin"), 64)

		got, err := resolveSeedBasePath(info, dir)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dir, "pack"), got)
	})

	t.Run("no match returns tried paths without creating anything", func(t *testing.T) {
		dir := t.TempDir()
		dataPath := filepath.Join(dir, "nonexistent")
		info := meta.Info{
			Name:  "pack",
			Files: []meta.File{{Path: "data.bin", Length: 64}},
		}

		_, err := resolveSeedBasePath(info, dataPath)
		require.Error(t, err)
		assert.Contains(t, err.Error(), dataPath)
		assert.Contains(t, err.Error(), filepath.Join(dataPath, "pack"))

		_, statErr := os.Stat(dataPath)
		assert.True(t, os.IsNotExist(statErr))
	})
}

func TestSeedLogBuffer(t *testing.T) {
	buf := &seedLogBuffer{}
	zl := zerolog.New(buf)

	_, err := buf.Write([]byte(`{"level":"info","message":"partial`))
	require.NoError(t, err)
	assert.Empty(t, buf.snapshot())

	_, err = buf.Write([]byte(" message\"}\n"))
	require.NoError(t, err)
	require.Len(t, buf.snapshot(), 1)
	assert.Contains(t, buf.snapshot()[0], "partial message")

	zl.Warn().Err(errors.New("boom")).Msg("tracker failed")

	for range 3 {
		zl.Info().Msg("filler")
	}

	lines := buf.snapshot()
	require.Len(t, lines, 4)
	assert.NotContains(t, strings.Join(lines, "\n"), "partial message")
	assert.Contains(t, lines[0], "tracker failed: boom")
	assert.Contains(t, lines[len(lines)-1], "filler")
}

func TestRenderSeedPanel(t *testing.T) {
	buf := &seedLogBuffer{}
	_, err := buf.Write([]byte("{\"level\":\"info\",\"message\":\"hello panel\"}\n"))
	require.NoError(t, err)

	t.Run("seeding panel", func(t *testing.T) {
		var sb strings.Builder
		renderSeedPanel(&sb, meta.Info{Name: "foo"}, "/data/foo", client.MainDataTorrent{
			State:           uint8(client.Seeding),
			Completed:       100,
			TotalLength:     100,
			UploadRate:      2048,
			UploadTotal:     4096,
			ConnectionCount: 5,
			TrackerErrors:   map[string]string{"http://tr/announce": "unregistered"},
		}, client.Seeding, true, time.Now(), buf)

		out := sb.String()
		assert.True(t, strings.HasPrefix(out, "\033[H\033[J"))
		assert.Contains(t, out, "state:        Seeding")
		assert.Contains(t, out, "100.0%")
		assert.Contains(t, out, "upload:       2.0 KiB/s   total uploaded: 4.0 KiB")
		assert.Contains(t, out, "peers:        connected=5")
		assert.Contains(t, out, "unregistered")
		assert.Contains(t, out, "hello panel")
		assert.Contains(t, out, "press Ctrl+C to stop")
	})

	t.Run("checking panel shows elapsed time", func(t *testing.T) {
		var sb strings.Builder
		renderSeedPanel(&sb, meta.Info{Name: "foo"}, "/data", client.MainDataTorrent{
			State: uint8(client.Checking),
		}, client.Checking, false, time.Now().Add(-5*time.Second), buf)

		assert.Contains(t, sb.String(), "Checking (")
	})
}
