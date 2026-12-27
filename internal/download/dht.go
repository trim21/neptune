// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package download

import (
	"context"
	"math/rand/v2"
	"net/netip"
	"time"

	"neptune/internal/client/tracker"
)

const (
	dhtInitialStaggerMin = 3 * time.Second
	dhtInitialStaggerMax = 30 * time.Second
	dhtLookupTimeout     = 60 * time.Second
)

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

// signalDHT wakes dhtPeerLoop for an immediate lookup when active (coalesced via
// the buffered channel), and immediately aborts any in-flight lookup when the
// download is no longer alive. Safe to call with a nil dhtWakeCh.
func (d *Download) signalDHT() {
	if !d.IsAlive() {
		d.dhtLookupMu.Lock()
		if d.dhtLookupCancel != nil {
			d.dhtLookupCancel()
		}
		d.dhtLookupMu.Unlock()
	}
	select {
	case d.dhtWakeCh <- struct{}{}:
	default:
	}
}

func (d *Download) dhtPeerLoop() {
	if !d.dhtRunning() {
		return
	}

	stagger := dhtInitialStaggerMin + time.Duration(rand.Int64N(int64(dhtInitialStaggerMax-dhtInitialStaggerMin)))
	timer := time.NewTimer(stagger)
	defer timer.Stop()

	for {
		select {
		case <-d.ctx.Done():
			return
		case <-d.dhtWakeCh:
		case <-timer.C:
		}

		if d.dhtRunning() && d.IsAlive() {
			ctx, cancel := context.WithTimeout(d.ctx, dhtLookupTimeout)
			d.dhtLookupMu.Lock()
			if !d.IsAlive() {
				d.dhtLookupMu.Unlock()
				cancel()
			} else {
				d.dhtLookupCancel = cancel
				d.dhtLookupMu.Unlock()

				d.dhtLookupOnce(ctx)

				d.dhtLookupMu.Lock()
				d.dhtLookupCancel = nil
				d.dhtLookupMu.Unlock()
				cancel()
			}
		}

		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(d.nextDHTInterval())
	}
}

func (d *Download) nextDHTInterval() time.Duration {
	base := min(max(d.session.DHT.ReannounceInterval(), 15*time.Minute), 30*time.Minute)
	spread := int64(base) / 20
	jitter := rand.Int64N(2*spread+1) - spread
	return base + time.Duration(jitter)
}

func (d *Download) dhtLookupOnce(ctx context.Context) {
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
