// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package download

import (
	"neptune/internal/client/tracker"
)

// peerSource is a lifecycle-managed source of candidate peers for a Download.
// Each source owns its background loop (runLoop, started via d.goBackground in
// startRuntime) and translates download state transitions into its own
// scheduling actions (onStateChange, dispatched via syncPeerSourceState).
// Discovered peers are pushed into d.peersCh tagged with their PeerSource, and
// startPeerIntake merges them into the shared peerList. Purely event-driven
// sources such as PEX push into d.peersCh directly from peer message handling
// instead of implementing peerSource.
type peerSource interface {
	runLoop()
	onStateChange(to State)
}

var (
	_ peerSource = (*trackerSource)(nil)
	_ peerSource = (*dhtSource)(nil)
)

// trackerSource adapts the per-download Trackers announce scheduler to peerSource
// by embedding it: Trackers keeps HTTP/UDP scheme dispatch, tiering, interval and
// backoff scheduling and trackerSem concurrency control unchanged, while its
// methods and exported fields remain directly reachable via d.tracker.
type trackerSource struct {
	*tracker.Trackers
}

func newTrackerSource(trackers *tracker.Trackers) *trackerSource {
	return &trackerSource{Trackers: trackers}
}

func (s *trackerSource) runLoop() {
	if s == nil || s.Trackers == nil {
		return
	}
	s.Run()
}

func (s *trackerSource) onStateChange(to State) {
	if s == nil || s.Trackers == nil {
		return
	}
	switch to {
	case Stopped, Error:
		if s.IsActive() {
			s.Announce(tracker.EventStopped)
		}
	case Downloading, Seeding:
		if !s.IsActive() {
			s.Start(0)
		}
	}
}
