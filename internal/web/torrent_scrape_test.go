// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package web_test

import (
	"crypto/sha1"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/trim21/go-bencode"

	"neptune/internal/client"
	"neptune/internal/config"
	"neptune/internal/metainfo"
	"neptune/internal/web"
)

type scrapeRPCEntry struct {
	Complete   int64 `bencode:"complete"`
	Incomplete int64 `bencode:"incomplete"`
	Downloaded int64 `bencode:"downloaded"`
}

type scrapeRPCFiles struct {
	Files map[string]scrapeRPCEntry `bencode:"files"`
}

type scrapeRPCTrackerResult struct {
	Downloaded *int64 `json:"downloaded"`
	URL        string `json:"url"`
	Error      string `json:"error"`
	Complete   int64  `json:"complete"`
	Incomplete int64  `json:"incomplete"`
}

func TestTorrentScrapeRPC(t *testing.T) {
	infoBytes, err := bencode.Marshal(metainfo.Info{
		Name:        "scrape-rpc-test.bin",
		Pieces:      make([]byte, 20),
		PieceLength: 16384,
		Length:      16384,
	})
	require.NoError(t, err)
	digest := sha1.Sum(infoBytes)
	infoHash := string(digest[:])

	scrapeBody, err := bencode.Marshal(scrapeRPCFiles{
		Files: map[string]scrapeRPCEntry{
			infoHash: {Complete: 50, Incomplete: 5, Downloaded: 4096},
		},
	})
	require.NoError(t, err)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/scrape":
			if r.URL.Query().Get("info_hash") != infoHash {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = w.Write(scrapeBody)
		case "/announce":
			_, _ = w.Write([]byte("d8:intervali1800e5:peers0:e"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	rawTorrent, err := bencode.Marshal(&metainfo.MetaInfo{
		Announce:  srv.URL + "/announce",
		InfoBytes: infoBytes,
	})
	require.NoError(t, err)

	prometheus.DefaultRegisterer = prometheus.NewRegistry()
	prometheus.DefaultGatherer = prometheus.DefaultRegisterer.(prometheus.Gatherer)

	tmpDir := t.TempDir()
	cfg := config.Config{App: config.Application{
		DownloadDir:              filepath.Join(tmpDir, "downloads"),
		MaxHTTPParallel:          10,
		P2PPort:                  0,
		NumWant:                  50,
		GlobalConnectionLimit:    10,
		GlobalUploadSlots:        4,
		GlobalDownloadSpeedLimit: 0,
		GlobalUploadSpeedLimit:   0,
	}}
	sessionPath := filepath.Join(tmpDir, "session")
	require.NoError(t, os.MkdirAll(filepath.Join(sessionPath, "torrents"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(sessionPath, "resume"), 0o755))
	cl := client.New(cfg, sessionPath, false)
	defer cl.Shutdown()

	token := "scrape-test-token"
	httpSrv := httptest.NewServer(web.New(cl, token, false))
	defer httpSrv.Close()

	rpcURL := httpSrv.URL + "/json_rpc"

	resp := makeJSONRPCRequest(t, rpcURL, token, "torrent.add", map[string]any{
		"torrent_file": rawTorrent,
		"download_dir": filepath.Join(tmpDir, "downloads"),
	})
	requireNoRPCError(t, resp)
	var addRes map[string]string
	require.NoError(t, json.Unmarshal(resp.Result, &addRes))
	torrentHash := addRes["info_hash"]
	require.Len(t, torrentHash, 40)

	badURL := srv.URL + "/not_an_announce_endpoint"
	resp = makeJSONRPCRequest(t, rpcURL, token, "torrent.add_tracker", map[string]any{
		"info_hash": torrentHash,
		"url":       badURL,
		"tier":      1,
	})
	requireNoRPCError(t, resp)

	resp = makeJSONRPCRequest(t, rpcURL, token, "torrent.scrape", map[string]any{
		"info_hash": torrentHash,
	})
	requireNoRPCError(t, resp)

	var scrapeRes struct {
		Trackers []scrapeRPCTrackerResult `json:"trackers"`
	}
	require.NoError(t, json.Unmarshal(resp.Result, &scrapeRes))
	require.Len(t, scrapeRes.Trackers, 2)

	byURL := map[string]int{}
	for i, tr := range scrapeRes.Trackers {
		byURL[tr.URL] = i
	}

	okIdx, found := byURL[srv.URL+"/announce"]
	require.True(t, found)
	okTr := scrapeRes.Trackers[okIdx]
	require.Empty(t, okTr.Error)
	require.Equal(t, int64(50), okTr.Complete)
	require.Equal(t, int64(5), okTr.Incomplete)
	require.NotNil(t, okTr.Downloaded)
	require.Equal(t, int64(4096), *okTr.Downloaded)

	badIdx, found := byURL[badURL]
	require.True(t, found)
	require.NotEmpty(t, scrapeRes.Trackers[badIdx].Error)

	resp = makeJSONRPCRequest(t, rpcURL, token, "torrent.scrape", map[string]any{
		"info_hash": "not-a-hash",
	})
	require.NotNil(t, resp.Error)

	resp = makeJSONRPCRequest(t, rpcURL, token, "torrent.scrape", map[string]any{
		"info_hash": "0000000000000000000000000000000000000000",
	})
	require.NotNil(t, resp.Error)
}
