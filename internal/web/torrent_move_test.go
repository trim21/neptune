// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package web_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/trim21/go-bencode"

	"neptune/internal/client"
	"neptune/internal/config"
	"neptune/internal/metainfo"
	"neptune/internal/web"
)

func TestTorrentMoveRPC(t *testing.T) {
	tmpDir := t.TempDir()
	srcDir := filepath.Join(tmpDir, "src")
	dstDir := filepath.Join(tmpDir, "dst")
	sessionPath := filepath.Join(tmpDir, "session")
	require.NoError(t, os.MkdirAll(srcDir, 0755))
	require.NoError(t, os.MkdirAll(filepath.Join(sessionPath, "torrents"), 0755))
	require.NoError(t, os.MkdirAll(filepath.Join(sessionPath, "resume"), 0755))

	fileName := "tiny.txt"
	content := []byte("tiny torrent move payload")
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, fileName), content, 0644))

	pieceHash := sha1.Sum(content)
	infoBytes, err := bencode.Marshal(metainfo.Info{
		Name:        fileName,
		Pieces:      pieceHash[:],
		PieceLength: 16384,
		Length:      int64(len(content)),
	})
	require.NoError(t, err)
	torrentBytes, err := bencode.Marshal(metainfo.MetaInfo{InfoBytes: infoBytes})
	require.NoError(t, err)

	cfg := config.Config{
		App: config.Application{
			DownloadDir:              srcDir,
			MaxHTTPParallel:          10,
			P2PPort:                  0,
			NumWant:                  50,
			GlobalConnectionLimit:    10,
			GlobalUploadSlots:        4,
			GlobalDownloadSpeedLimit: 0,
			GlobalUploadSpeedLimit:   0,
		},
	}

	origRegisterer, origGatherer := prometheus.DefaultRegisterer, prometheus.DefaultGatherer
	reg := prometheus.NewRegistry()
	prometheus.DefaultRegisterer, prometheus.DefaultGatherer = reg, reg
	t.Cleanup(func() {
		prometheus.DefaultRegisterer, prometheus.DefaultGatherer = origRegisterer, origGatherer
	})

	cl := client.New(cfg, sessionPath, false)
	defer cl.Shutdown()

	token := "test-token-move"
	handler := web.New(cl, token, false)
	server := httptest.NewServer(handler)
	defer server.Close()

	url := server.URL + "/json_rpc"

	addResp := makeJSONRPCRequest(t, url, token, "torrent.add", map[string]any{
		"torrent_file":    torrentBytes,
		"download_dir":    srcDir,
		"is_base_dir":     true,
		"skip_hash_check": true,
	})
	requireNoRPCError(t, addResp)

	var added struct {
		InfoHash string `json:"info_hash"`
	}
	require.NoError(t, json.Unmarshal(addResp.Result, &added))
	infoHash := added.InfoHash
	require.Len(t, infoHash, 40)

	require.Eventually(t, func() bool {
		for _, tr := range cl.GetTorrentList(nil).Torrents {
			if tr.InfoHash == infoHash {
				return tr.State != uint8(client.Checking)
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond)

	t.Run("unauthorized", func(t *testing.T) {
		// res.JSON writes HTTP 200; auth middleware reports failure via the JSON-RPC error body.
		resp := makeJSONRPCRequest(t, url, "", "torrent.move", map[string]any{
			keyInfoHash:        infoHash,
			"target_base_path": dstDir,
		})
		require.NotNil(t, resp.Error)
		require.Equal(t, "invalid token", resp.Error.Message)
	})

	t.Run("invalid_params", func(t *testing.T) {
		cases := []map[string]any{
			{keyInfoHash: "abcd", "target_base_path": dstDir},
			{keyInfoHash: infoHash, "target_base_path": ""},
			{keyInfoHash: infoHash},
			{keyInfoHash: strings.Repeat("0", 40), "target_base_path": dstDir},
		}
		for _, params := range cases {
			resp := makeJSONRPCRequest(t, url, token, "torrent.move", params)
			require.NotNil(t, resp.Error, "expected RPC error for params %v", params)
		}

		got, err := os.ReadFile(filepath.Join(srcDir, fileName))
		require.NoError(t, err)
		require.Equal(t, content, got)
	})

	t.Run("move_success", func(t *testing.T) {
		resp := makeJSONRPCRequest(t, url, token, "torrent.move", map[string]any{
			keyInfoHash:        infoHash,
			"target_base_path": dstDir,
		})
		requireNoRPCError(t, resp)

		require.Eventually(t, func() bool {
			dstContent, err := os.ReadFile(filepath.Join(dstDir, fileName))
			if err != nil || !bytes.Equal(dstContent, content) {
				return false
			}
			if _, statErr := os.Stat(filepath.Join(srcDir, fileName)); !os.IsNotExist(statErr) {
				return false
			}

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			body, err := json.Marshal(newRequest("torrent.list", map[string]any{}))
			if err != nil {
				return false
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
			if err != nil {
				return false
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", token)
			httpResp, err := http.DefaultClient.Do(req)
			if err != nil {
				return false
			}
			defer httpResp.Body.Close()

			var listResp struct {
				Error  *jsonrpcErr `json:"error"`
				Result struct {
					Torrents []struct {
						Hash          string `json:"hash"`
						DirectoryBase string `json:"directory_base"`
					} `json:"torrents"`
				} `json:"result"`
			}
			if err := json.NewDecoder(httpResp.Body).Decode(&listResp); err != nil || listResp.Error != nil {
				return false
			}
			for _, tr := range listResp.Result.Torrents {
				if tr.Hash == infoHash {
					return tr.DirectoryBase == dstDir
				}
			}
			return false
		}, 10*time.Second, 50*time.Millisecond)
	})
}
