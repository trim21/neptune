// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package download

import (
	"context"
	"math/rand/v2"
	"net/netip"
	"sync"
	"time"

	"neptune/internal/client/tracker"
)

const (
	dhtInitialStaggerMin = 3 * time.Second
	dhtInitialStaggerMax = 30 * time.Second
	dhtLookupTimeout     = 60 * time.Second
)

// dhtSource is the per-download DHT peerSource: it drives GetPeers lookups and
// announcements against the shared session DHT node and emits PeerSourceDHT peers.
type dhtSource struct {
	d            *Download
	wakeCh       chan struct{}
	lookupCancel context.CancelFunc
	lookupMu     sync.Mutex
}

func newDHTSource(d *Download) *dhtSource {
	return &dhtSource{
		d:      d,
		wakeCh: make(chan struct{}, 1),
	}
}

// dhtRunning reports whether DHT peer discovery may run for this download:
// never for private torrents and only when a running session DHT node exists.
func (d *Download) dhtRunning() bool {
	return d != nil &&
		!d.private &&
		!d.info.Private &&
		d.session != nil &&
		d.session.DHT != nil &&
		d.session.DHT.Running()
}

func (s *dhtSource) onStateChange(_ State) {
	s.signal()
}

// signal wakes runLoop for an immediate lookup when active (coalesced via the
// capacity-1 channel), and immediately aborts any in-flight lookup when the
// download is no longer alive. Non-blocking and safe on a nil receiver.
func (s *dhtSource) signal() {
	if s == nil || s.d == nil {
		return
	}
	d := s.d
	if !d.IsAlive() {
		s.lookupMu.Lock()
		if s.lookupCancel != nil {
			s.lookupCancel()
		}
		s.lookupMu.Unlock()
	}
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func (s *dhtSource) runLoop() {
	if s == nil || s.d == nil || !s.d.dhtRunning() {
		return
	}
	d := s.d
	ctx := d.ctx

	stagger := dhtInitialStaggerMin + time.Duration(rand.Int64N(int64(dhtInitialStaggerMax-dhtInitialStaggerMin)))
	timer := time.NewTimer(stagger)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wakeCh:
		case <-timer.C:
		}

		if d.dhtRunning() && d.IsAlive() {
			lookupCtx, cancel := context.WithTimeout(ctx, dhtLookupTimeout)
			s.lookupMu.Lock()
			if !d.IsAlive() {
				s.lookupMu.Unlock()
				cancel()
			} else {
				s.lookupCancel = cancel
				s.lookupMu.Unlock()

				s.lookupOnce(lookupCtx)

				s.lookupMu.Lock()
				s.lookupCancel = nil
				s.lookupMu.Unlock()
				cancel()
			}
		}

		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(s.nextInterval())
	}
}

func (s *dhtSource) nextInterval() time.Duration {
	base := min(max(s.d.session.DHT.ReannounceInterval(), 15*time.Minute), 30*time.Minute)
	spread := int64(base) / 20
	jitter := rand.Int64N(2*spread+1) - spread
	return base + time.Duration(jitter)
}

func (s *dhtSource) lookupOnce(ctx context.Context) {
	if s == nil || s.d == nil {
		return
	}
	d := s.d
	if !d.dhtRunning() || !d.IsAlive() {
		return
	}

	peers, err := d.session.DHT.GetPeers(ctx, [20]byte(d.info.Hash))
	if err != nil || len(peers) == 0 || ctx.Err() != nil || !d.IsAlive() {
		return
	}

	seen := make(map[netip.AddrPort]struct{}, len(peers))
	dp := make([]tracker.DiscoveredPeer, 0, len(peers))
	for _, addr := range peers {
		if !addr.IsValid() || addr.Port() == 0 || addr.Addr().IsUnspecified() {
			continue
		}
		addr = netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
		if _, dup := seen[addr]; dup {
			continue
		}
		seen[addr] = struct{}{}
		dp = append(dp, tracker.DiscoveredPeer{AddrPort: addr, Source: tracker.PeerSourceDHT})
	}
	if len(dp) == 0 {
		return
	}

	select {
	case d.peersCh <- dp:
	case <-ctx.Done():
	case <-d.ctx.Done():
	}
}
