// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package download

import (
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"neptune/internal/client/tracker"
	"neptune/internal/session"
)

func newPeerListPruneTestList(state State) *peerList {
	d := &Download{session: &session.Session{}}
	d.state.Store(uint32(state))
	return newPeerList(d)
}

func pruneTestAddr(i int) netip.AddrPort {
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte{
		10, byte(i >> 16), byte(i >> 8), byte(i),
	}), 6881)
}

func makePruneTestPeer(addr netip.AddrPort, source tracker.PeerSource) *persistentPeer {
	return &persistentPeer{
		addrPort:         addr,
		source:           source,
		cachedSourceRank: tracker.SourceRank(source),
		connectable:      true,
	}
}

func requirePeerListConsistent(t *testing.T, pl *peerList) {
	t.Helper()
	pl.mu.Lock()
	defer pl.mu.Unlock()

	count := 0
	for i, pp := range pl.peers {
		if i > 0 {
			require.Negative(t, compareAddr(pl.peers[i-1].addrPort, pp.addrPort), "peers must be strictly sorted by addrPort")
		}
		idx, found := pl.findPeer(pp.addrPort)
		require.True(t, found, "findPeer must find retained peer %s", pp.addrPort)
		require.Equal(t, i, idx)
		if pp.isConnectCandidate(pl.maxFailcount()) {
			count++
		}
	}
	require.Equal(t, count, pl.numConnectCandidates, "numConnectCandidates mismatch")
	require.GreaterOrEqual(t, pl.numConnectCandidates, 0)
}

// TestPeerListAddPeerPruneWatermark checks that len == threshold does not prune,
// len == threshold+1 prunes non-active backlog back to target, and findPeer stays valid.
func TestPeerListAddPeerPruneWatermark(t *testing.T) {
	pl := newPeerListPruneTestList(Downloading)

	// Insert in a permuted order so addPeer exercises middle inserts as well.
	const permStep = 7919 // coprime with 3000
	for i := range peerListPruneThreshold {
		j := (i * permStep) % peerListPruneThreshold
		pl.addPeer(pruneTestAddr(j), tracker.PeerSourceTracker)
	}
	require.Len(t, pl.peers, peerListPruneThreshold, "exact threshold must not trigger pruning")

	pl.addPeer(pruneTestAddr(99999), tracker.PeerSourceTracker)
	require.Len(t, pl.peers, peerListTargetSize)
	require.Empty(t, pl.candidateCache)
	requirePeerListConsistent(t, pl)
	require.Equal(t, peerListTargetSize, pl.numConnectCandidates)
}

// TestPeerListPrunePrioritizesQualityAndProtectsActive checks retention tiers,
// candidate cache invalidation, and incremental counter updates after pruning.
func TestPeerListPrunePrioritizesQualityAndProtectsActive(t *testing.T) {
	pl := newPeerListPruneTestList(Downloading)
	maxFail := pl.maxFailcount()

	var nextAddr int
	mkAddr := func() netip.AddrPort {
		addr := pruneTestAddr(nextAddr)
		nextAddr++
		return addr
	}

	type entry struct {
		pp  *persistentPeer
		typ string
	}
	var entries []entry
	add := func(typ string, pp *persistentPeer) {
		entries = append(entries, entry{pp: pp, typ: typ})
	}

	for range 6 {
		pp := makePruneTestPeer(mkAddr(), tracker.PeerSourceTracker)
		pp.connection = &peerImpl{}
		pp.failcount = 50 // poor quality; protection must come from being connected
		add("connected", pp)
	}
	for range 4 {
		pp := makePruneTestPeer(mkAddr(), tracker.PeerSourceTracker)
		pp.dialing = true
		pp.failcount = 50
		add("dialing", pp)
	}

	for range 900 {
		pp := makePruneTestPeer(mkAddr(), tracker.PeerSourceTracker)
		pp.connectable = false
		add("dead", pp)
	}
	for range 900 {
		pp := makePruneTestPeer(mkAddr(), tracker.PeerSourceTracker)
		pp.failcount = uint8(maxFail)
		add("dead", pp)
	}

	bestAddrs := make([]netip.AddrPort, 0, 800)
	for range 800 {
		pp := makePruneTestPeer(mkAddr(), tracker.PeerSourceTracker)
		pp.priority = 5
		bestAddrs = append(bestAddrs, pp.addrPort)
		add("best", pp)
	}
	for range 2200 {
		pp := makePruneTestPeer(mkAddr(), tracker.PeerSourcePEX)
		pp.failcount = 2
		pp.lastSeen = 5000
		add("good", pp)
	}

	// Seed peers into pl.peers in reverse order (unsorted by address) and put
	// stale candidates into candidateCache to verify prune clears it.
	pl.mu.Lock()
	for _, e := range slices.Backward(entries) {
		pl.peers = append(pl.peers, e.pp)
	}
	for i := range 5 {
		pl.candidateCache = append(pl.candidateCache, candidateEntry{p: entries[i].pp})
	}
	pl.prunePeersLocked()
	pl.mu.Unlock()

	// Keep all 10 active entries plus peerListTargetSize non-active entries.
	require.Len(t, pl.peers, 10+peerListTargetSize)
	require.Empty(t, pl.candidateCache, "candidateCache must be cleared after pruning")
	requirePeerListConsistent(t, pl)

	pl.mu.Lock()
	for _, e := range entries {
		idx, found := pl.findPeer(e.pp.addrPort)
		switch e.typ {
		case "connected", "dialing":
			require.True(t, found, "%s peer must never be pruned", e.typ)
			require.Same(t, e.pp, pl.peers[idx])
		case "dead":
			require.False(t, found, "dead weight must be evicted before normal candidates")
		}
	}
	for _, addr := range bestAddrs {
		_, found := pl.findPeer(addr)
		require.True(t, found, "all top-tier comparePeer candidates should survive")
	}

	// Rebuild candidate cache and verify every cached pointer belongs to pl.peers.
	ok := pl.prepareCandidateCacheLocked(time.Now().Unix())
	require.True(t, ok)
	require.NotEmpty(t, pl.candidateCache)
	for _, ce := range pl.candidateCache {
		idx, found := pl.findPeer(ce.p.addrPort)
		require.True(t, found)
		require.Same(t, ce.p, pl.peers[idx], "candidateCache entry must point to a peer in pl.peers")
	}
	beforeCount := pl.numConnectCandidates
	pl.mu.Unlock()

	// Subsequent incremental updates via addPeer keep working on recomputed counter.
	newAddr := pruneTestAddr(120000)
	pl.addPeer(newAddr, tracker.PeerSourceTracker)
	require.Equal(t, beforeCount+1, pl.numConnectCandidates)
	pl.addPeer(newAddr, tracker.PeerSourceTracker)
	require.Equal(t, beforeCount+1, pl.numConnectCandidates, "re-adding existing peer must not double count")
	requirePeerListConsistent(t, pl)
}

// TestPeerListPruneSeedingRemovesKnownSeeds verifies seeding downloads prefer leechers
// over known seeds (which isConnectCandidateLocked would never dial anyway).
func TestPeerListPruneSeedingRemovesKnownSeeds(t *testing.T) {
	pl := newPeerListPruneTestList(Seeding)

	pl.mu.Lock()
	for i := range 1500 {
		pp := makePruneTestPeer(pruneTestAddr(200000+i), tracker.PeerSourceTracker)
		pp.seed = true
		pl.peers = append(pl.peers, pp)
	}
	for i := range 2500 {
		pp := makePruneTestPeer(pruneTestAddr(300000+i), tracker.PeerSourceTracker)
		pl.peers = append(pl.peers, pp)
	}
	pl.prunePeersLocked()
	pl.mu.Unlock()

	require.Len(t, pl.peers, peerListTargetSize)
	require.Equal(t, peerListTargetSize, pl.numConnectCandidates)
	pl.mu.Lock()
	for _, pp := range pl.peers {
		require.False(t, pp.seed, "known seeds must be evicted before leechers when seeding")
	}
	pl.mu.Unlock()
	requirePeerListConsistent(t, pl)
}
