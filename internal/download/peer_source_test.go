// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

//go:build !release

package download

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"neptune/internal/client/tracker"
	"neptune/internal/piece_store"
)

type peerSourceRoundTripper func(*http.Request) (*http.Response, error)

func (f peerSourceRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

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

func TestDownloadReannounceSemantics(t *testing.T) {
	t.Run("rejects inactive or pending lifecycle event", func(t *testing.T) {
		d := newTestDownload(t, 4, 1, piece_store.NewMemStore)
		assert.False(t, d.Reannounce(), "inactive tracker chain must reject manual reannounce")

		d.tracker.SetTiers([]tracker.TrackerTier{{Trackers: []*tracker.Tracker{{
			URL: "http://tracker.test/announce",
		}}}})
		d.tracker.Start(0)
		assert.False(t, d.Reannounce(), "unsent started event must block manual reannounce")
	})

	t.Run("fires regular round after min_interval", func(t *testing.T) {
		var regularRequests atomic.Int32
		httpClient := resty.New().SetTransport(peerSourceRoundTripper(func(req *http.Request) (*http.Response, error) {
			if req.URL.Query().Get("event") == "" {
				regularRequests.Add(1)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("d8:intervali3600e12:min intervali1e5:peers0:e")),
				Request:    req,
			}, nil
		}))

		d := newTestDownload(t, 4, 1, piece_store.NewMemStore)
		d.tracker = newTrackerSource(tracker.New(d.ctx, tracker.Config{
			HTTP:          httpClient,
			Uploaded:      &d.uploaded,
			Downloaded:    &d.downloaded,
			Corrupted:     &d.corrupted,
			WastedDupe:    &d.wastedDupe,
			WastedStale:   &d.wastedStale,
			Completed:     d.completedBm,
			InfoHash:      d.info.Hash.AsString(),
			PeerID:        d.peerID.AsString(),
			TotalSize:     d.info.TotalLength,
			PieceLength:   d.info.PieceLength,
			LastPieceSize: d.info.LastPieceSize,
		}))
		tr := &tracker.Tracker{URL: "http://tracker.test/announce"}
		d.tracker.SetTiers([]tracker.TrackerTier{{Trackers: []*tracker.Tracker{tr}}})

		runDone := make(chan struct{})
		go func() {
			d.tracker.runLoop()
			close(runDone)
		}()
		defer func() {
			d.cancel()
			select {
			case <-runDone:
			case <-time.After(3 * time.Second):
				t.Fatal("tracker runLoop did not exit on context cancel")
			}
		}()

		d.tracker.Start(0)
		require.Eventually(t, func() bool {
			return d.Reannounce()
		}, 5*time.Second, 20*time.Millisecond, "Reannounce must be accepted once started completed and min_interval elapsed")

		require.Eventually(t, func() bool {
			return regularRequests.Load() >= 1
		}, 3*time.Second, 10*time.Millisecond, "manual reannounce must dispatch a regular (eventless) announce request")
	})
}

func TestPeerSourceNilSafety(t *testing.T) {
	d := &Download{}
	d.syncPeerSourceState(Downloading)
	d.syncPeerSourceState(Stopped)

	var nilSource *trackerSource
	nilSource.runLoop()
	nilSource.onStateChange(Downloading)
}
