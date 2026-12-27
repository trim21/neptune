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
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/stretchr/testify/require"
	"github.com/trim21/go-bencode"
	"go.uber.org/atomic"
)

type trackerIDFixtureBody struct {
	TrackerID string `bencode:"tracker id,omitempty"`
	Peers     string `bencode:"peers"`
	Interval  int64  `bencode:"interval"`
}

func nextRecordedQuery(t *testing.T, ch <-chan url.Values) url.Values {
	t.Helper()
	select {
	case q := <-ch:
		return q
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tracker request")
		return nil
	}
}

func TestHTTPAnnounceTrackerIDRoundTrip(t *testing.T) {
	ids := make(chan string, 4)
	for _, id := range []string{"abc-tid", "", "second-tid", "fourth-tid"} {
		ids <- id
	}
	queries := make(chan url.Values, 16)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries <- r.URL.Query()
		var id string
		select {
		case id = <-ids:
		default:
		}
		body, err := bencode.Marshal(trackerIDFixtureBody{Interval: 1800, Peers: "", TrackerID: id})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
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

	for range 4 {
		trackers.attemptTiers(EventStarted, false)
	}

	q1 := nextRecordedQuery(t, queries)
	require.False(t, q1.Has("trackerid"), "first announce must not send trackerid before tracker provides one")

	q2 := nextRecordedQuery(t, queries)
	require.Equal(t, "abc-tid", q2.Get("trackerid"))

	q3 := nextRecordedQuery(t, queries)
	require.False(t, q3.Has("trackerid"), "empty tracker id in response must clear old trackerid")

	q4 := nextRecordedQuery(t, queries)
	require.Equal(t, "second-tid", q4.Get("trackerid"))

	trackers.announceStopped()
	q5 := nextRecordedQuery(t, queries)
	require.Equal(t, "stopped", q5.Get("event"))
	require.Equal(t, "fourth-tid", q5.Get("trackerid"), "stopped event must carry the latest trackerid")
}

func TestHTTPTrackerIDIsolatedPerTracker(t *testing.T) {
	newServer := func(id string, label string, ch chan<- string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ch <- label + ":" + r.URL.Query().Get("trackerid")
			body, err := bencode.Marshal(trackerIDFixtureBody{Interval: 1800, TrackerID: id})
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write(body)
		}))
	}

	seen := make(chan string, 16)
	srvA := newServer("id-a", "A", seen)
	defer srvA.Close()
	srvB := newServer("id-b", "B", seen)
	defer srvB.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	trackers := New(ctx, Config{
		HTTP:     resty.New(),
		InfoHash: strings.Repeat("i", 20),
		Uploaded: atomic.NewInt64(0),
	})
	trackers.SetTiers([]TrackerTier{{
		Trackers: []*Tracker{{URL: srvA.URL + "/announce"}, {URL: srvB.URL + "/announce"}},
	}})

	trackers.attemptTiers(EventStarted, false)
	first1 := <-seen
	first2 := <-seen
	require.ElementsMatch(t, []string{"A:", "B:"}, []string{first1, first2})

	trackers.attemptTiers(EventStarted, false)
	second1 := <-seen
	second2 := <-seen
	require.ElementsMatch(t, []string{"A:id-a", "B:id-b"}, []string{second1, second2}, "tracker id from one tracker must not be sent to another")
}
