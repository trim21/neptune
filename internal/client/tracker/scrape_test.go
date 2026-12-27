// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package tracker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-resty/resty/v2"
	"github.com/stretchr/testify/require"
	"github.com/trim21/go-bencode"
	"go.uber.org/atomic"
)

type scrapeFixtureEntry struct {
	Complete   int64 `bencode:"complete"`
	Incomplete int64 `bencode:"incomplete"`
	Downloaded int64 `bencode:"downloaded"`
}

type scrapeFixtureBody struct {
	Files         map[string]scrapeFixtureEntry `bencode:"files"`
	FailureReason string                        `bencode:"failure reason,omitempty"`
}

func TestHTTPScrapeURLFilesAndFailureIsolation(t *testing.T) {
	infoHash := strings.Repeat("z", 20)

	body, err := bencode.Marshal(scrapeFixtureBody{
		Files: map[string]scrapeFixtureEntry{
			infoHash: {Complete: 21, Incomplete: 9, Downloaded: 1234},
		},
	})
	require.NoError(t, err)

	paths := make(chan string, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths <- r.URL.Path
		if r.URL.Query().Get("info_hash") != infoHash {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/broken/scrape") {
			_, _ = w.Write([]byte("not bencode"))
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	trackers := New(ctx, Config{
		HTTP:     resty.New(),
		InfoHash: infoHash,
	})
	trackers.SetTiers([]TrackerTier{{
		Trackers: []*Tracker{
			{URL: srv.URL + "/announce"},
			{URL: srv.URL + "/tracker/announce"},
			{URL: srv.URL + "/broken/announce"},
			{URL: srv.URL + "/custom_path"},
		},
	}})

	results := trackers.Scrape(ctx)
	require.Len(t, results, 4)

	require.Empty(t, results[0].Error)
	require.Equal(t, int64(21), results[0].Complete)
	require.Equal(t, int64(9), results[0].Incomplete)
	require.NotNil(t, results[0].Downloaded)
	require.Equal(t, int64(1234), *results[0].Downloaded)

	require.Empty(t, results[1].Error)
	require.Equal(t, int64(21), results[1].Complete)

	require.NotEmpty(t, results[2].Error)
	require.NotEmpty(t, results[3].Error, "non-/announce URL must fail with explicit error")

	var gotPaths []string
	close(paths)
	for p := range paths {
		gotPaths = append(gotPaths, p)
	}
	require.ElementsMatch(t, []string{"/scrape", "/tracker/scrape", "/broken/scrape"}, gotPaths)
}

type announceFixtureBody struct {
	Peers     string `bencode:"peers"`
	TrackerID string `bencode:"tracker id,omitempty"`
	Interval  int64  `bencode:"interval"`
}

func TestHTTPAnnounceTrackerIDRoundTrip(t *testing.T) {
	rawQueries := make(chan string, 8)
	responses := []string{"abc-tid", "", "second-tid"}
	idx := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawQueries <- r.URL.RawQuery
		body, err := bencode.Marshal(announceFixtureBody{
			Interval:  1800,
			Peers:     "",
			TrackerID: responses[idx],
		})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		idx++
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	trackers := New(ctx, Config{
		HTTP:     resty.New(),
		InfoHash: strings.Repeat("i", 20),
		Uploaded: atomic.NewInt64(0),
	})
	trackers.SetTiers([]TrackerTier{{
		Trackers: []*Tracker{{URL: srv.URL + "/announce"}},
	}})

	for range 3 {
		trackers.attemptTiers(EventStarted, false)
	}

	q1, err := url.ParseQuery(<-rawQueries)
	require.NoError(t, err)
	require.False(t, q1.Has("trackerid"))

	q2, err := url.ParseQuery(<-rawQueries)
	require.NoError(t, err)
	require.True(t, q2.Has("trackerid"))
	require.Equal(t, "abc-tid", q2.Get("trackerid"))

	q3, err := url.ParseQuery(<-rawQueries)
	require.NoError(t, err)
	require.False(t, q3.Has("trackerid"), "empty tracker id in response must clear old trackerid")
}
