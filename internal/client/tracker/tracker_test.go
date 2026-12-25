// Copyright 2024 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package tracker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"neptune/internal/pkg/bm"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func successResponse(req *http.Request) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("d8:intervali1800e5:peers0:e")),
		Request:    req,
	}
}

func newTestTrackers(ctx context.Context, transport http.RoundTripper) *Trackers {
	return New(ctx, Config{
		HTTP:       resty.New().SetTransport(transport),
		Uploaded:   atomic.NewInt64(0),
		Downloaded: atomic.NewInt64(0),
	})
}

func TestSessionStatsRebaselineOnStart(t *testing.T) {
	type stats struct {
		event      string
		uploaded   string
		downloaded string
		left       string
	}
	got := make(chan stats, 8)
	httpClient := resty.New().SetTransport(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		q := req.URL.Query()
		got <- stats{event: q.Get("event"), uploaded: q.Get("uploaded"), downloaded: q.Get("downloaded"), left: q.Get("left")}
		return successResponse(req), nil
	}))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	uploaded := atomic.NewInt64(1000)
	downloaded := atomic.NewInt64(2000)
	trackers := New(ctx, Config{
		HTTP:          httpClient,
		Uploaded:      uploaded,
		Downloaded:    downloaded,
		Completed:     bm.New(1),
		TotalSize:     42,
		PieceLength:   42,
		LastPieceSize: 42,
	})
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{{URL: "http://tracker.test/announce"}}}})

	done := make(chan struct{})
	go func() {
		trackers.Run()
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	next := func(wantEvent, wantUp, wantDown string) {
		t.Helper()
		select {
		case s := <-got:
			require.Equal(t, wantEvent, s.event)
			require.Equal(t, wantUp, s.uploaded)
			require.Equal(t, wantDown, s.downloaded)
			require.Equal(t, "42", s.left)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for announce %s", wantEvent)
		}
	}

	// Lifetime totals already restored from resume must not appear in the new
	// session's started event.
	trackers.Start(0)
	next("started", "0", "0")

	uploaded.Add(400)
	downloaded.Add(600)
	trackers.Announce(EventStopped)
	next("stopped", "400", "600")

	trackers.Start(0)
	next("started", "0", "0")

	// A repeated Start on an active chain must not reset the session baseline.
	uploaded.Add(25)
	downloaded.Add(50)
	trackers.Start(0)
	next("started", "25", "50")

	trackers.Announce(EventCompleted)
	next("completed", "25", "50")
}

func TestLeftFromCompletedBitmap(t *testing.T) {
	completed := bm.New(3)
	trackers := New(context.Background(), Config{
		Completed:     completed,
		TotalSize:     25,
		PieceLength:   10,
		LastPieceSize: 5,
	})

	require.Equal(t, int64(25), trackers.Left())
	completed.Set(0)
	require.Equal(t, int64(15), trackers.Left())
	completed.Set(2)
	require.Equal(t, int64(10), trackers.Left())
	completed.Set(1)
	require.Equal(t, int64(0), trackers.Left())
}

func TestDownloadedAndCorruptParams(t *testing.T) {
	var lastQuery url.Values
	httpClient := resty.New().SetTransport(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		lastQuery = req.URL.Query()
		return successResponse(req), nil
	}))

	downloaded := atomic.NewInt64(50000)
	corrupted := atomic.NewInt64(1200)
	wastedDupe := atomic.NewInt64(800)
	wastedStale := atomic.NewInt64(200)
	uploaded := atomic.NewInt64(7000)

	trackers := New(context.Background(), Config{
		HTTP:        httpClient,
		Uploaded:    uploaded,
		Downloaded:  downloaded,
		Corrupted:   corrupted,
		WastedDupe:  wastedDupe,
		WastedStale: wastedStale,
	})

	requireParams := func(wantDown, wantCorrupt string) {
		t.Helper()
		lastQuery = nil
		_, err := trackers.announceReq(context.Background(), "").Get("http://tracker.test/announce")
		require.NoError(t, err)
		require.True(t, lastQuery.Has("corrupt"), "corrupt query param must always be present")
		require.Equal(t, wantDown, lastQuery.Get("downloaded"))
		require.Equal(t, wantCorrupt, lastQuery.Get("corrupt"))
	}

	// Restored lifetime totals must not appear in a fresh session's counters.
	trackers.Start(0)
	requireParams("0", "0")

	// received=10000, failed=400, redundant=(300+100)=400 -> effective=9200.
	downloaded.Add(10000)
	corrupted.Add(400)
	wastedDupe.Add(300)
	wastedStale.Add(100)
	requireParams("9200", "400")

	// Hash failure reduces downloaded and increases corrupt.
	corrupted.Add(2000)
	requireParams("7200", "2400")

	// Redundant bytes reduce downloaded without affecting corrupt.
	wastedDupe.Add(500)
	requireParams("6700", "2400")

	// Never report negative downloaded even if failed exceeds session downloads.
	corrupted.Add(100000)
	requireParams("0", "102400")

	// Stop -> Start re-baselines both values for the next session.
	trackers.Announce(EventStopped)
	downloaded.Add(50)
	corrupted.Add(30)
	trackers.Start(0)
	requireParams("0", "0")
}

// TestEarliestNextAnnounceWhileInflight verifies that the loop must not arm
// its timer on the stale NextAnnounce of an in-flight round: the times that
// started the round stay expired until applyAnnounceResult runs, so a timer
// set on them fires immediately and the loop busy-spins for the whole HTTP
// request. While a round is in flight the loop sleeps on the wake channel
// instead (finishRound always wakes it).
func TestEarliestNextAnnounceWhileInflight(t *testing.T) {
	trackers := New(context.Background(), Config{})
	due := time.Now().Add(-time.Minute) // stale: the in-flight round started at this time
	tr := &Tracker{URL: "http://tracker.test/announce", NextAnnounce: due}
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{tr}}})
	trackers.mu.Lock()
	trackers.inFlight = true
	trackers.mu.Unlock()

	next, ok := trackers.earliestNextAnnounce()
	require.False(t, ok, "loop must not arm a timer on the stale NextAnnounce while a round is in-flight")
	require.True(t, next.IsZero())
}

// TestEarliestNextAnnounceWhileInactive verifies that a stopped chain does not
// arm the loop timer on a tracker's stale NextAnnounce. Stop leaves the times
// of the last announce untouched, so once they expire a timer set on them
// fires immediately and the loop busy-spins instead of sleeping.
func TestEarliestNextAnnounceWhileInactive(t *testing.T) {
	trackers := New(context.Background(), Config{})
	due := time.Now().Add(-time.Minute) // expired before the chain was stopped
	tr := &Tracker{URL: "http://tracker.test/announce", NextAnnounce: due}
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{tr}}})

	next, ok := trackers.earliestNextAnnounce()
	require.False(t, ok, "inactive chain must not arm a timer on an expired NextAnnounce")
	require.True(t, next.IsZero())
}

// TestSchedulerRunsRegularRoundAtDueTime verifies that a regular (no-event)
// round fires when a tracker's NextAnnounce expires.
func TestSchedulerRunsRegularRoundAtDueTime(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan *http.Request, 1)
	trackers := newTestTrackers(ctx, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests <- req
		return successResponse(req), nil
	}))
	due := time.Now().Add(75 * time.Millisecond)
	tr := &Tracker{URL: "http://tracker.test/announce", NextAnnounce: due}
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{tr}}})
	trackers.mu.Lock()
	trackers.active = true
	trackers.mu.Unlock()

	done := make(chan struct{})
	go func() {
		trackers.Run()
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	select {
	case req := <-requests:
		require.False(t, time.Now().Before(due), "regular round fired before NextAnnounce")
		require.Empty(t, req.URL.Query().Get("event"), "regular round must carry no event")
	case <-time.After(time.Second):
		t.Fatal("regular announce was not scheduled at NextAnnounce")
	}
	require.Eventually(t, func() bool {
		trackers.mu.RLock()
		defer trackers.mu.RUnlock()
		return !trackers.inFlight && tr.NextAnnounce.After(time.Now())
	}, time.Second, time.Millisecond)
}

func TestStartSchedulesStartedWithinStaggerWindow(t *testing.T) {
	trackers := New(context.Background(), Config{})
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{
		{URL: "http://tracker.test/1"},
		{URL: "http://tracker.test/2"},
	}}})
	before := time.Now()
	trackers.Start(30 * time.Second)
	after := time.Now().Add(30 * time.Second)

	trackers.mu.RLock()
	defer trackers.mu.RUnlock()
	require.True(t, trackers.active)
	require.Equal(t, EventStarted, trackers.pendingEvent)
	require.False(t, trackers.pendingAt.Before(before))
	require.True(t, trackers.pendingAt.Before(after))
}

// TestAnnounceWhileInflight verifies that an event enqueued while a round is
// in flight is not pushed out to the next interval: the completing round must
// hand the newer event back to the loop promptly.
func TestAnnounceWhileInflight(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	block := make(chan struct{})
	requests := make(chan *http.Request, 10)
	trackers := newTestTrackers(ctx, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests <- req
		<-block
		return successResponse(req), nil
	}))
	tr := &Tracker{URL: "http://tracker.test/announce"}
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{tr}}})

	done := make(chan struct{})
	go func() {
		trackers.Run()
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	// First started round starts immediately and is blocked in the transport.
	trackers.Start(0)
	select {
	case <-requests:
	case <-time.After(2 * time.Second):
		t.Fatal("first announce did not start")
	}

	trackers.Announce(EventCompleted)

	// Release the in-flight round; the external event must fire promptly,
	// not at the next 30-minute interval.
	close(block)
	select {
	case req := <-requests:
		require.Equal(t, string(EventCompleted), req.URL.Query().Get("event"))
	case <-time.After(2 * time.Second):
		t.Fatal("external announce was not issued promptly")
	}
}

func TestStartWhileStoppedAnnounceIsInflight(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	releaseStop := make(chan struct{})
	var releaseStopOnce sync.Once
	requests := make(chan *http.Request, 4)
	trackers := newTestTrackers(ctx, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests <- req
		if req.URL.Query().Get("event") == string(EventStopped) {
			<-releaseStop
		}
		return successResponse(req), nil
	}))
	tr := &Tracker{URL: "http://tracker.test/announce"}
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{tr}}})
	done := make(chan struct{})
	go func() {
		trackers.Run()
		close(done)
	}()
	defer func() {
		releaseStopOnce.Do(func() { close(releaseStop) })
		cancel()
		<-done
	}()

	trackers.Start(0)
	require.Equal(t, string(EventStarted), (<-requests).URL.Query().Get("event"))
	require.Eventually(t, func() bool {
		trackers.mu.RLock()
		defer trackers.mu.RUnlock()
		return !trackers.inFlight
	}, time.Second, time.Millisecond)

	trackers.Announce(EventStopped)
	require.Equal(t, string(EventStopped), (<-requests).URL.Query().Get("event"))
	trackers.Start(0)
	releaseStopOnce.Do(func() { close(releaseStop) })

	select {
	case req := <-requests:
		require.Equal(t, string(EventStarted), req.URL.Query().Get("event"))
	case <-time.After(time.Second):
		t.Fatal("started announce did not follow the in-flight stopped announce")
	}
}

func TestJitterIntervalRange(t *testing.T) {
	interval := 30 * time.Minute
	minDelta := 15 * time.Minute

	lo := 0.85 * float64(interval)
	hi := 1.15 * float64(interval)

	var hitLo, hitHi bool
	for range 2000 {
		got := jitterInterval(interval, minDelta)
		g := float64(got)
		assert.GreaterOrEqual(t, g, lo, "must not jitter below -15%%")
		assert.LessOrEqual(t, g, hi, "must not jitter above +15%%")
		if g < lo+float64(time.Minute) {
			hitLo = true
		}
		if g > hi-float64(time.Minute) {
			hitHi = true
		}
	}

	assert.True(t, hitLo, "jitter should reach the lower bound")
	assert.True(t, hitHi, "jitter should reach the upper bound")
}

func TestJitterIntervalClampsToMinDelta(t *testing.T) {
	// When minDelta sits above the lower jitter bound, the result must be
	// clamped so the tracker's min_interval is never violated.
	interval := 10 * time.Minute
	minDelta := 9 * time.Minute // > 0.85*interval = 8.5min

	for range 1000 {
		got := jitterInterval(interval, minDelta)
		assert.GreaterOrEqual(t, got, minDelta, "must never announce before min_interval")
		assert.LessOrEqual(t, got, time.Duration(1.15*float64(interval)), "must not jitter above +15%%")
	}
}

func TestFailureBackoffInterval(t *testing.T) {
	for _, c := range []struct {
		failures int32
		want     time.Duration
	}{
		{1, time.Hour},
		{2, time.Hour + 30*time.Minute},
		{3, 2 * time.Hour},
	} {
		got := failureBackoffInterval(c.failures)
		assert.GreaterOrEqual(t, got, c.want-failureBackoffJitter, "failures=%d", c.failures)
		assert.LessOrEqual(t, got, c.want+failureBackoffJitter, "failures=%d", c.failures)
	}

	for _, failures := range []int32{47, 48, 1000} {
		assert.Equal(t, failureBackoffMax, failureBackoffInterval(failures), "failures=%d", failures)
	}
}

func TestApplyAnnounceResultFailureBackoff(t *testing.T) {
	trackers := New(context.Background(), Config{})
	tr := &Tracker{URL: "http://tracker.test/announce"}
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{tr}}})

	trackers.applyAnnounceResult(tr, AnnounceResponse{Err: errors.New("boom")})
	assert.EqualValues(t, 1, tr.failedCount)
	assert.InDelta(t, float64(time.Hour), float64(tr.Interval), float64(failureBackoffJitter))

	trackers.applyAnnounceResult(tr, AnnounceResponse{Err: errors.New("boom")})
	assert.EqualValues(t, 2, tr.failedCount)
	assert.InDelta(t, float64(time.Hour+30*time.Minute), float64(tr.Interval), float64(failureBackoffJitter))

	interval := 30 * time.Minute
	trackers.applyAnnounceResult(tr, AnnounceResponse{Interval: interval})
	assert.EqualValues(t, 0, tr.failedCount)
	require.NoError(t, tr.Err)
	assert.GreaterOrEqual(t, tr.Interval, interval)
	assert.LessOrEqual(t, tr.Interval, time.Duration(1.15*float64(interval)))
}

func TestFailureReasonTriggersBackoffAndFailover(t *testing.T) {
	backupHits := atomic.NewInt32(0)
	trackers := newTestTrackers(context.Background(), roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.String(), "tracker.test/backup") {
			backupHits.Inc()
			return successResponse(req), nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("d14:failure reason12:unregisterede")),
			Request:    req,
		}, nil
	}))
	primary := &Tracker{URL: "http://tracker.test/primary", NextAnnounce: time.Now().Add(-time.Second)}
	backup := &Tracker{URL: "http://tracker.test/backup"}
	trackers.SetTiers([]TrackerTier{
		{Trackers: []*Tracker{primary}},
		{Trackers: []*Tracker{backup}},
	})

	trackers.attemptTiers("", false)

	assert.Equal(t, int32(1), backupHits.Load(), "failure reason must advance to the backup tier")
	assert.EqualValues(t, 1, primary.failedCount)
	assert.Equal(t, "unregistered", primary.FailureMessage)
	assert.InDelta(t, float64(time.Hour), float64(primary.Interval), float64(failureBackoffJitter))
}

func TestTierFailoverSkipsFailureBackoffTracker(t *testing.T) {
	backupHits := atomic.NewInt32(0)
	trackers := newTestTrackers(context.Background(), roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.String(), "tracker.test/backup") {
			backupHits.Inc()
			return successResponse(req), nil
		}
		return nil, errors.New("connection refused")
	}))
	backingOff := &Tracker{
		URL:          "http://tracker.test/backing-off",
		failedCount:  3,
		NextAnnounce: time.Now().Add(24 * time.Hour),
	}
	primary := &Tracker{
		URL:          "http://tracker.test/primary",
		NextAnnounce: time.Now().Add(-time.Second),
	}
	backup := &Tracker{URL: "http://tracker.test/backup"}
	trackers.SetTiers([]TrackerTier{
		{Trackers: []*Tracker{backingOff, primary}},
		{Trackers: []*Tracker{backup}},
	})

	trackers.attemptTiers("", false)

	assert.Equal(t, int32(1), backupHits.Load(), "a tracker in failure backoff must not keep the round in its tier")
	assert.EqualValues(t, 3, backingOff.failedCount, "backing-off tracker must not be attempted")
	assert.EqualValues(t, 1, primary.failedCount)
}

func TestTierFailoverBlockedByAliveThrottledTracker(t *testing.T) {
	backupHits := atomic.NewInt32(0)
	trackers := newTestTrackers(context.Background(), roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.String(), "tracker.test/backup") {
			backupHits.Inc()
			return successResponse(req), nil
		}
		return nil, errors.New("connection refused")
	}))
	alive := &Tracker{
		URL:          "http://tracker.test/alive",
		NextAnnounce: time.Now().Add(time.Minute),
	}
	dead := &Tracker{
		URL:          "http://tracker.test/dead",
		NextAnnounce: time.Now().Add(-time.Second),
	}
	backup := &Tracker{URL: "http://tracker.test/backup"}
	trackers.SetTiers([]TrackerTier{
		{Trackers: []*Tracker{alive, dead}},
		{Trackers: []*Tracker{backup}},
	})

	trackers.attemptTiers("", false)

	assert.Zero(t, backupHits.Load(), "a success-throttled tracker means the tier is still alive")
	assert.EqualValues(t, 1, dead.failedCount)
}

func TestBackupDrivesRoundWhenPrimaryInFailureBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan *http.Request, 1)
	trackers := newTestTrackers(ctx, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests <- req
		return successResponse(req), nil
	}))
	primary := &Tracker{
		URL:          "http://tracker.test/primary",
		failedCount:  2,
		NextAnnounce: time.Now().Add(24 * time.Hour),
	}
	backup := &Tracker{
		URL:          "http://tracker.test/backup",
		NextAnnounce: time.Now().Add(-time.Second),
	}
	trackers.SetTiers([]TrackerTier{
		{Trackers: []*Tracker{primary}},
		{Trackers: []*Tracker{backup}},
	})
	trackers.mu.Lock()
	trackers.active = true
	trackers.mu.Unlock()

	done := make(chan struct{})
	go func() {
		trackers.Run()
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	select {
	case req := <-requests:
		assert.Contains(t, req.URL.String(), "tracker.test/backup")
	case <-time.After(time.Second):
		t.Fatal("backup NextAnnounce did not drive a round while the primary was in failure backoff")
	}
}

// TestDeepTierDoesNotDriveRoundPastAliveTier is the regression for the
// scheduling rule shared by anyDueLocked and earliestNextAnnounce: a tier
// after the first one still outside failure backoff cannot drive a round,
// because attemptTiers would stop at the alive tier before reaching it.
func TestDeepTierDoesNotDriveRoundPastAliveTier(t *testing.T) {
	ctx := t.Context()

	requests := make(chan *http.Request, 1)
	trackers := newTestTrackers(ctx, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests <- req
		return successResponse(req), nil
	}))

	now := time.Now()
	primary := &Tracker{URL: "http://tracker.test/primary", failedCount: 2, NextAnnounce: now.Add(time.Hour)}
	middle := &Tracker{URL: "http://tracker.test/middle", NextAnnounce: now.Add(30 * time.Minute)}
	deep := &Tracker{URL: "http://tracker.test/deep", failedCount: 1, NextAnnounce: now.Add(-time.Second)}
	trackers.SetTiers([]TrackerTier{
		{Trackers: []*Tracker{primary}},
		{Trackers: []*Tracker{middle}},
		{Trackers: []*Tracker{deep}},
	})
	trackers.mu.Lock()
	trackers.active = true
	due := trackers.anyDueLocked(now)
	trackers.mu.Unlock()

	require.False(t, due, "deep tier must not drive a round past an alive throttled tier")
	next, ok := trackers.earliestNextAnnounce()
	require.True(t, ok)
	require.WithinDuration(t, middle.NextAnnounce, next, time.Second)
	require.False(t, next.Before(now), "loop must not arm on the unreachable deep tier")

	require.False(t, trackers.runDueRound(), "no empty round should be dispatched")
	select {
	case req := <-requests:
		t.Fatalf("unexpected announce: %s", req.URL)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestDeepTierDrivesWhenEarlierTiersAreInBackoff verifies the other half of
// the rule: once every earlier tier is in failure backoff, a deeper tier's
// NextAnnounce may drive the round again.
func TestDeepTierDrivesWhenEarlierTiersAreInBackoff(t *testing.T) {
	trackers := New(context.Background(), Config{})
	now := time.Now()
	first := &Tracker{URL: "http://tracker.test/first", failedCount: 2, NextAnnounce: now.Add(time.Hour)}
	second := &Tracker{URL: "http://tracker.test/second", failedCount: 3, NextAnnounce: now.Add(2 * time.Hour)}
	deep := &Tracker{URL: "http://tracker.test/deep", failedCount: 1, NextAnnounce: now.Add(-time.Second)}
	trackers.SetTiers([]TrackerTier{
		{Trackers: []*Tracker{first}},
		{Trackers: []*Tracker{second}},
		{Trackers: []*Tracker{deep}},
	})
	trackers.mu.Lock()
	trackers.active = true
	due := trackers.anyDueLocked(now)
	trackers.mu.Unlock()

	require.True(t, due)
	next, ok := trackers.earliestNextAnnounce()
	require.True(t, ok)
	require.Equal(t, deep.NextAnnounce, next)
}

// TestShutdownConcurrentWithReplace exercises the URL snapshot in Shutdown
// while Replace rewrites the same tracker.
func TestShutdownConcurrentWithReplace(t *testing.T) {
	ctx := t.Context()

	trackers := newTestTrackers(ctx, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return successResponse(req), nil
	}))
	tr := &Tracker{URL: "http://tracker.test/old"}
	tr.everAttempted.Store(true)
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{tr}}})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		trackers.Shutdown()
	}()
	go func() {
		defer wg.Done()
		trackers.Replace(map[string]string{"http://tracker.test/old": "http://tracker.test/new"})
	}()
	wg.Wait()
}

func TestReplaceResetsFailureBackoff(t *testing.T) {
	trackers := New(context.Background(), Config{})
	tr := &Tracker{
		URL:              "http://tracker.test/old",
		Err:              errors.New("boom"),
		FailureMessage:   "down",
		failedCount:      5,
		LastAnnounceTime: time.Now().Add(-time.Hour),
		Interval:         time.Hour,
		PeerCount:        10,
		NextAnnounce:     time.Now().Add(24 * time.Hour),
		EarliestAnnounce: time.Now().Add(time.Hour),
	}
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{tr}}})
	trackers.mu.Lock()
	trackers.active = true
	trackers.mu.Unlock()

	trackers.Replace(map[string]string{"http://tracker.test/old": "http://tracker.test/new"})

	assert.Equal(t, "http://tracker.test/new", tr.URL)
	assert.Zero(t, tr.failedCount)
	require.NoError(t, tr.Err)
	assert.Empty(t, tr.FailureMessage)
	assert.True(t, tr.LastAnnounceTime.IsZero())
	assert.Zero(t, tr.Interval)
	assert.Zero(t, tr.PeerCount)
	assert.True(t, tr.EarliestAnnounce.IsZero())
	assert.WithinDuration(t, time.Now(), tr.NextAnnounce, time.Second)
}

func TestReplaceDuringInflightAnnounce(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	trackers := newTestTrackers(context.Background(), roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		close(started)
		<-release
		return successResponse(req), nil
	}))
	tr := &Tracker{URL: "http://tracker.test/old"}
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{tr}}})

	done := make(chan struct{})
	go func() {
		trackers.attemptTiers("", false)
		close(done)
	}()

	<-started
	trackers.Replace(map[string]string{"http://tracker.test/old": "http://tracker.test/new"})
	close(release)
	<-done

	assert.Equal(t, "http://tracker.test/new", tr.URL)
}

// TestApplyAnnounceResultDoesNotBlockAfterCancel verifies that a full peers
// channel cannot wedge the round goroutine after the download context is
// cancelled.
func TestApplyAnnounceResultDoesNotBlockAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	peersCh := make(chan []DiscoveredPeer, 1)
	peersCh <- nil
	cancel()

	trackers := New(ctx, Config{PeersCh: peersCh})
	tr := &Tracker{URL: "http://tracker.test/announce"}
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{tr}}})

	done := make(chan struct{})
	go func() {
		trackers.applyAnnounceResult(tr, AnnounceResponse{
			Interval: 30 * time.Minute,
			Peers:    []netip.AddrPort{netip.MustParseAddrPort("1.2.3.4:5678")},
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("applyAnnounceResult blocked on a full peers channel after cancellation")
	}
}

func TestLifecycleEventsCoalesceToLatestState(t *testing.T) {
	trackers := New(context.Background(), Config{})
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{{URL: "http://tracker.test/announce"}}}})

	trackers.Start(0)
	trackers.Announce(EventCompleted)
	trackers.Announce(EventStopped)
	trackers.Start(0)

	trackers.mu.RLock()
	defer trackers.mu.RUnlock()
	require.True(t, trackers.active)
	require.True(t, trackers.pendingCompleted)
	require.Equal(t, EventStarted, trackers.pendingEvent)
}

func TestImmediateLifecycleEventCoalescesStaggeredState(t *testing.T) {
	trackers := New(context.Background(), Config{})
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{{URL: "http://tracker.test/announce"}}}})

	trackers.Start(30 * time.Second)
	trackers.Announce(EventStopped)

	trackers.mu.RLock()
	defer trackers.mu.RUnlock()
	require.False(t, trackers.active)
	require.Equal(t, EventStopped, trackers.pendingEvent)
	require.False(t, trackers.pendingCompleted)
	require.WithinDuration(t, time.Now(), trackers.pendingAt, time.Second)
}

func TestCompletedPreservesStoppedState(t *testing.T) {
	trackers := New(context.Background(), Config{})
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{{URL: "http://tracker.test/announce"}}}})

	trackers.Start(0)
	trackers.Announce(EventStopped)
	trackers.Announce(EventCompleted)

	trackers.mu.RLock()
	defer trackers.mu.RUnlock()
	require.False(t, trackers.active)
	require.True(t, trackers.pendingCompleted)
	require.Equal(t, EventStopped, trackers.pendingEvent)
}

func TestCompletedAdvancesStaggeredStarted(t *testing.T) {
	trackers := New(context.Background(), Config{})
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{{URL: "http://tracker.test/announce"}}}})

	trackers.Start(30 * time.Second)
	trackers.Announce(EventCompleted)

	trackers.mu.RLock()
	defer trackers.mu.RUnlock()
	require.True(t, trackers.active)
	require.True(t, trackers.pendingCompleted)
	require.Equal(t, EventStarted, trackers.pendingEvent)
	require.WithinDuration(t, time.Now(), trackers.pendingAt, time.Second)
}

func TestLifecycleEventsPreserveCompletionBeforeLatestState(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan *http.Request, 8)
	trackers := newTestTrackers(ctx, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests <- req
		return successResponse(req), nil
	}))
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{{
		URL: "http://tracker.test/announce",
	}}}})

	trackers.Start(0)
	done := make(chan struct{})
	go func() {
		trackers.Run()
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	select {
	case req := <-requests:
		require.Equal(t, string(EventStarted), req.URL.Query().Get("event"))
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for started")
	}

	trackers.Announce(EventCompleted)
	trackers.Announce(EventStopped)
	trackers.Start(0)

	// The loop dispatches a due lifecycle event as soon as it is idle, so it
	// may send the stopped round between Announce and Start. An in-flight
	// stopped is allowed to complete; only the ordering is guaranteed:
	// completed first, the latest state (started) last.
	var got []AnnounceEvent
	for len(got) == 0 || got[len(got)-1] != EventStarted {
		select {
		case req := <-requests:
			got = append(got, AnnounceEvent(req.URL.Query().Get("event")))
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %q, got %v", EventStarted, got)
		}
	}

	require.Equal(t, EventCompleted, got[0], "completed must be announced before the latest lifecycle state")
	for _, event := range got[1 : len(got)-1] {
		require.Equal(t, EventStopped, event, "only an already in-flight stopped may be announced in between")
	}
}

// TestReannounceDoesNotOverridePendingLifecycle verifies that a manual regular
// announce cannot replace a lifecycle event during the resume stagger window.
func TestReannounceDoesNotOverridePendingLifecycle(t *testing.T) {
	trackers := New(context.Background(), Config{})
	tr := &Tracker{URL: "http://tracker.test/announce"}
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{tr}}})

	trackers.Start(30 * time.Second) // schedules started in the future

	trackers.mu.RLock()
	require.Equal(t, EventStarted, trackers.pendingEvent)
	trackers.mu.RUnlock()

	require.False(t, trackers.Reannounce())

	trackers.mu.RLock()
	require.Equal(t, EventStarted, trackers.pendingEvent, "reannounce must not consume pending lifecycle event")
	trackers.mu.RUnlock()
}

// TestManualReannounceSendsRegularRound verifies that Reannounce fires a
// regular round once a tracker reached its EarliestAnnounce.
func TestManualReannounceSendsRegularRound(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan *http.Request, 4)
	trackers := newTestTrackers(ctx, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests <- req
		return successResponse(req), nil
	}))
	tr := &Tracker{URL: "http://tracker.test/announce"}
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{tr}}})

	done := make(chan struct{})
	go func() {
		trackers.Run()
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	trackers.Start(0)
	select {
	case <-requests:
	case <-time.After(2 * time.Second):
		t.Fatal("started announce did not fire")
	}
	require.Eventually(t, func() bool {
		trackers.mu.RLock()
		defer trackers.mu.RUnlock()
		return !trackers.inFlight
	}, time.Second, time.Millisecond)

	trackers.mu.Lock()
	tr.EarliestAnnounce = time.Now().Add(-time.Second)
	trackers.mu.Unlock()

	require.True(t, trackers.Reannounce())
	select {
	case req := <-requests:
		require.Empty(t, req.URL.Query().Get("event"), "manual reannounce must carry no event")
	case <-time.After(2 * time.Second):
		t.Fatal("manual reannounce did not fire")
	}
}

// TestShutdownSendsStoppedForInflightTracker verifies that Shutdown sends
// stopped even to a tracker whose request is currently in flight instead of
// skipping it.
func TestShutdownSendsStoppedForInflightTracker(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	block := make(chan struct{})
	requests := make(chan *http.Request, 4)
	trackers := newTestTrackers(ctx, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests <- req
		if req.URL.Query().Get("event") == string(EventStarted) {
			<-block
		}
		return successResponse(req), nil
	}))
	tr := &Tracker{URL: "http://tracker.test/announce"}
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{tr}}})

	done := make(chan struct{})
	go func() {
		trackers.Run()
		close(done)
	}()
	defer func() {
		close(block)
		cancel()
		<-done
	}()

	trackers.Start(0)
	select {
	case <-requests:
	case <-time.After(2 * time.Second):
		t.Fatal("first announce did not start")
	}

	// The started announce is now blocked in flight. Shutdown must still send
	// stopped to this tracker instead of skipping it.
	trackers.Shutdown()
	select {
	case req := <-requests:
		require.Equal(t, string(EventStopped), req.URL.Query().Get("event"))
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown did not send stopped for in-flight tracker")
	}
}

// TestTierFailoverBackupUsedWhenPrimaryFails verifies BEP 12 failover: when
// tier 0 fails entirely, the round advances to tier 1.
func TestTierFailoverBackupUsedWhenPrimaryFails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan *http.Request, 4)
	trackers := newTestTrackers(ctx, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests <- req
		if strings.Contains(req.URL.String(), "tracker.test/1") {
			return nil, errors.New("connection refused")
		}
		return successResponse(req), nil
	}))
	tr1 := &Tracker{URL: "http://tracker.test/1"}
	tr2 := &Tracker{URL: "http://tracker.test/2"}
	trackers.SetTiers([]TrackerTier{
		{Trackers: []*Tracker{tr1}},
		{Trackers: []*Tracker{tr2}},
	})

	done := make(chan struct{})
	go func() {
		trackers.Run()
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	trackers.Start(0)
	require.Eventually(t, func() bool {
		trackers.mu.RLock()
		defer trackers.mu.RUnlock()
		return !trackers.inFlight
	}, 2*time.Second, time.Millisecond)

	require.Eventually(t, func() bool {
		trackers.mu.RLock()
		defer trackers.mu.RUnlock()
		return tr1.Err != nil && tr2.Err == nil
	}, time.Second, time.Millisecond)
}

// TestTierFailoverBackupUntouchedWhenPrimaryWorks verifies BEP 12: when tier 0
// succeeds, the backup tier is left untouched.
func TestTierFailoverBackupUntouchedWhenPrimaryWorks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan *http.Request, 4)
	backupHits := atomic.NewInt32(0)
	trackers := newTestTrackers(ctx, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests <- req
		if strings.Contains(req.URL.String(), "tracker.test/backup") {
			backupHits.Inc()
		}
		return successResponse(req), nil
	}))
	tr1 := &Tracker{URL: "http://tracker.test/primary"}
	tr2 := &Tracker{URL: "http://tracker.test/backup"}
	trackers.SetTiers([]TrackerTier{
		{Trackers: []*Tracker{tr1}},
		{Trackers: []*Tracker{tr2}},
	})

	done := make(chan struct{})
	go func() {
		trackers.Run()
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	trackers.Start(0)
	select {
	case <-requests:
	case <-time.After(2 * time.Second):
		t.Fatal("primary announce did not fire")
	}
	require.Eventually(t, func() bool {
		trackers.mu.RLock()
		defer trackers.mu.RUnlock()
		return !trackers.inFlight
	}, time.Second, time.Millisecond)

	time.Sleep(50 * time.Millisecond)
	require.Zero(t, backupHits.Load(), "backup tier must not be announced while tier 0 works")
}

// TestStoppedBroadcastOnlyToAttemptedTrackers verifies that the stopped round
// reaches only trackers that ever received a request.
func TestStoppedBroadcastOnlyToAttemptedTrackers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan *http.Request, 4)
	trackers := newTestTrackers(ctx, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests <- req
		return successResponse(req), nil
	}))
	tr1 := &Tracker{URL: "http://tracker.test/primary"}
	tr2 := &Tracker{URL: "http://tracker.test/backup"}
	trackers.SetTiers([]TrackerTier{
		{Trackers: []*Tracker{tr1}},
		{Trackers: []*Tracker{tr2}},
	})

	done := make(chan struct{})
	go func() {
		trackers.Run()
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	trackers.Start(0)
	select {
	case <-requests:
	case <-time.After(2 * time.Second):
		t.Fatal("primary announce did not fire")
	}
	require.Eventually(t, func() bool {
		trackers.mu.RLock()
		defer trackers.mu.RUnlock()
		return !trackers.inFlight
	}, time.Second, time.Millisecond)

	trackers.Announce(EventStopped)
	select {
	case req := <-requests:
		require.Equal(t, string(EventStopped), req.URL.Query().Get("event"))
		require.Contains(t, req.URL.String(), "tracker.test/primary")
	case <-time.After(2 * time.Second):
		t.Fatal("stopped announce did not fire")
	}

	// The backup was never announced; a second stopped request must not arrive.
	select {
	case req := <-requests:
		t.Fatalf("unexpected request to backup tracker: %s", req.URL.String())
	case <-time.After(100 * time.Millisecond):
	}
}

// TestBackupNotDueDoesNotDriveRegularRound verifies that a backup tier's
// expiry never starts a regular round while the leading tier is alive: the
// leading tier alone drives the rhythm (BEP 12 failover).
func TestBackupNotDueDoesNotDriveRegularRound(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan *http.Request, 4)
	backupHits := atomic.NewInt32(0)
	trackers := newTestTrackers(ctx, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests <- req
		if strings.Contains(req.URL.String(), "tracker.test/backup") {
			backupHits.Inc()
		}
		return successResponse(req), nil
	}))
	tr1 := &Tracker{URL: "http://tracker.test/primary"}
	tr2 := &Tracker{URL: "http://tracker.test/backup", NextAnnounce: time.Now()}
	trackers.SetTiers([]TrackerTier{
		{Trackers: []*Tracker{tr1}},
		{Trackers: []*Tracker{tr2}},
	})

	done := make(chan struct{})
	go func() {
		trackers.Run()
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	trackers.Start(0)
	select {
	case req := <-requests:
		require.Contains(t, req.URL.String(), "tracker.test/primary")
	case <-time.After(2 * time.Second):
		t.Fatal("primary announce did not fire")
	}
	require.Eventually(t, func() bool {
		trackers.mu.RLock()
		defer trackers.mu.RUnlock()
		return !trackers.inFlight
	}, time.Second, time.Millisecond)

	time.Sleep(100 * time.Millisecond)
	require.Zero(t, backupHits.Load(), "backup tier must not be announced while tier 0 is alive")

	// The loop must stay responsive (no busy loop) and still deliver a stopped
	// round afterwards.
	trackers.Announce(EventStopped)
	select {
	case req := <-requests:
		require.Equal(t, string(EventStopped), req.URL.Query().Get("event"))
	case <-time.After(2 * time.Second):
		t.Fatal("stopped announce did not fire after backup-expiry round")
	}
}

// TestSuccessfulTrackerMovedToFrontOfTier verifies BEP 12: a successful
// tracker is moved to the front of its tier.
func TestSuccessfulTrackerMovedToFrontOfTier(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan *http.Request, 4)
	trackers := newTestTrackers(ctx, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests <- req
		if strings.Contains(req.URL.String(), "tracker.test/1") {
			return nil, errors.New("connection refused")
		}
		return successResponse(req), nil
	}))
	tr1 := &Tracker{URL: "http://tracker.test/1"}
	tr2 := &Tracker{URL: "http://tracker.test/2"}
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{tr1, tr2}}})

	done := make(chan struct{})
	go func() {
		trackers.Run()
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	trackers.Start(0)
	select {
	case <-requests:
	case <-time.After(2 * time.Second):
		t.Fatal("started announce did not fire")
	}
	require.Eventually(t, func() bool {
		trackers.mu.RLock()
		defer trackers.mu.RUnlock()
		return !trackers.inFlight && len(trackers.tiers) == 1 &&
			len(trackers.tiers[0].Trackers) == 2 && trackers.tiers[0].Trackers[0] == tr2
	}, 2*time.Second, time.Millisecond)

	trackers.mu.RLock()
	defer trackers.mu.RUnlock()
	require.Len(t, trackers.tiers, 1)
	require.Len(t, trackers.tiers[0].Trackers, 2)
	require.Same(t, tr2, trackers.tiers[0].Trackers[0], "successful tracker must move to front of tier")
}

// TestRemovedTrackerLateResponseNoSideEffects verifies that a late response
// from a tracker removed while its request was in flight does not repopulate
// deleted swarm statistics.
func TestRemovedTrackerLateResponseNoSideEffects(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	block := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(block) }) }
	httpClient := resty.New().SetTransport(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Get("event") != string(EventStarted) {
			return successResponse(req), nil
		}
		<-block
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("d8:completei5e8:intervali1800e8:incompletei3e5:peers0:e")),
			Request:    req,
		}, nil
	}))
	trackers := New(ctx, Config{
		HTTP:       httpClient,
		Uploaded:   atomic.NewInt64(0),
		Downloaded: atomic.NewInt64(0),
	})
	tr := &Tracker{URL: "http://tracker.test/announce"}
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{tr}}})

	done := make(chan struct{})
	go func() {
		trackers.Run()
		close(done)
	}()
	defer func() {
		release()
		cancel()
		<-done
	}()

	trackers.Start(0)
	require.Eventually(t, func() bool {
		trackers.mu.RLock()
		defer trackers.mu.RUnlock()
		return trackers.inFlight
	}, time.Second, time.Millisecond)

	trackers.Remove(tr.URL)
	release()
	require.Eventually(t, func() bool {
		trackers.mu.RLock()
		defer trackers.mu.RUnlock()
		return !trackers.inFlight
	}, time.Second, time.Millisecond)

	_, ok := trackers.Seeds.Load(tr.URL)
	require.False(t, ok, "late response repopulated seeders for removed tracker")
	_, ok = trackers.Leechers.Load(tr.URL)
	require.False(t, ok, "late response repopulated leechers for removed tracker")
	_, ok = trackers.Errors.Load(tr.URL)
	require.False(t, ok, "late response repopulated errors for removed tracker")
}
