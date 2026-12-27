// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package dht

import (
	"math/rand/v2"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func addrWithPort(i int) netip.AddrPort {
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, 0, byte(i / 256), byte(i%256 + 1)}), uint16(10000+i))
}

func TestRoutingTableInsertAndNearest(t *testing.T) {
	var self NodeID
	rt := newRoutingTable(self)
	now := time.Now()

	target := testNodeID(0x33)
	ids := []NodeID{
		{0x80}, {0x40}, {0x20}, {0x10}, {0x08}, {0x04},
		{0x02}, {0x01}, {0x00, 0x80}, {0x00, 0x40}, {0x00, 0x01}, {0x00, 0x20},
	}
	all := make([]nodeInfo, 0, len(ids))
	for i, id := range ids {
		n := nodeInfo{id: id, addr: addrWithPort(i + 1)}
		rt.addNode(n, now)
		all = append(all, n)
	}
	rt.addNode(nodeInfo{id: self, addr: addrWithPort(999)}, now) // self ignored

	wantAll := slices.Clone(all)
	slices.SortFunc(wantAll, func(a, b nodeInfo) int {
		return compareNodeDistance(target, a.id, b.id)
	})

	got := rt.nearest(target, 8)
	require.Len(t, got, 8)
	assert.Equal(t, wantAll[:8], got)
	assert.Equal(t, len(all), rt.count(), "each id must occupy a distinct bucket so none are evicted")

	// Re-adding an existing ID updates its address without growing the table.
	updated := nodeInfo{id: ids[0], addr: netip.MustParseAddrPort("192.0.2.99:7777")}
	rt.addNode(updated, now.Add(time.Minute))
	assert.Equal(t, len(all), rt.count())
	got0 := rt.nearest(ids[0], 1)
	require.Len(t, got0, 1)
	assert.Equal(t, updated.addr, got0[0].addr)

	// Distance helpers and bucket indices.
	d := xorDistance(NodeID{0x00, 0x80}, NodeID{0x00, 0x01})
	assert.Equal(t, byte(0x81), d[1])
	assert.Equal(t, -1, bucketIndex(self, self))
	for _, b := range []int{0, 1, 7, 8, 42, 158, 159} {
		rnd := randomTargetForBucket(self, b)
		assert.Equal(t, b, bucketIndex(self, rnd), "bucket %d target", b)
	}
}

func TestRoutingTableCapacityAndEviction(t *testing.T) {
	var self NodeID
	rt := newRoutingTable(self)
	t0 := time.Now()

	// All IDs with top bit set share bucket 0.
	for i := range kBucketSize {
		id := NodeID{byte(0x80 + i)}
		rt.addNode(nodeInfo{id: id, addr: addrWithPort(i + 1)}, t0)
	}
	assert.Equal(t, kBucketSize, rt.count())

	extra := nodeInfo{id: NodeID{0x88}, addr: addrWithPort(100)}
	rt.addNode(extra, t0.Add(time.Second))
	assert.Equal(t, kBucketSize, rt.count(), "full bucket must not exceed k entries")
	require.Len(t, rt.buckets[0].candidates, 1)

	now := t0.Add(time.Minute)
	pingList := rt.markForPing(now.Add(10*time.Minute), 10*time.Minute, kBucketSize)
	require.NotEmpty(t, pingList)

	// First target fails ping -> evicted and replaced by the waiting candidate.
	failed := pingList[0]
	rt.pingResult(failed, false, now.Add(time.Second))
	assert.Equal(t, kBucketSize, rt.count())

	got := rt.nearest(extra.id, kBucketSize)
	foundExtra := false
	for _, n := range got {
		assert.NotEqual(t, failed.addr, n.addr, "failed node must be evicted")
		if n.id == extra.id {
			foundExtra = true
		}
	}
	assert.True(t, foundExtra, "candidate must be promoted into the bucket")
	assert.Empty(t, rt.buckets[0].candidates)

	// A confirmed ping refreshes lastSeen and clears ping-in-flight.
	remaining := rt.markForPing(now.Add(2*time.Minute), time.Minute, 1)
	require.NotEmpty(t, remaining)
	refreshAt := now.Add(3 * time.Minute)
	rt.pingResult(remaining[0], true, refreshAt)
	assert.Equal(t, kBucketSize, rt.count())

	rt.mu.Lock()
	for i := range rt.buckets[0].entries {
		e := &rt.buckets[0].entries[i]
		if e.id == remaining[0].id {
			assert.False(t, e.pinging)
			assert.Equal(t, refreshAt, e.lastSeen)
		}
	}
	rt.mu.Unlock()

	// Without candidates, stale entries (older than staleAfter) are still pinged.
	stalePings := rt.markForPing(now.Add(time.Hour), 10*time.Minute, kBucketSize)
	assert.NotEmpty(t, stalePings)
}

func TestRoutingTableConcurrentAccess(t *testing.T) {
	var self NodeID
	rt := newRoutingTable(self)
	now := time.Now()

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := range 300 {
				id := NodeID{byte(0x80 + ((g*7 + i) % 100))}
				n := nodeInfo{id: id, addr: addrWithPort(g*1000 + i + 1)}
				rt.addNode(n, now)
				_ = rt.nearest(targetFor(i), kBucketSize)
				_ = rt.count()
				for _, t := range rt.markForPing(now.Add(time.Duration(i)*time.Second), time.Second, 8) {
					rt.pingResult(t, i%2 == 0, now)
				}
			}
		}(g)
	}
	wg.Wait()

	rt.mu.Lock()
	defer rt.mu.Unlock()
	for bi := range rt.buckets {
		assert.LessOrEqual(t, len(rt.buckets[bi].entries), kBucketSize)
	}
}

func targetFor(i int) NodeID {
	return NodeID{byte(i * 13)}
}

func TestRoutingTableMarkForPingSkipsHealthyWithCandidates(t *testing.T) {
	var self NodeID
	rt := newRoutingTable(self)
	t0 := time.Now()
	t1 := t0.Add(2 * time.Minute)

	// Stale entry in a much higher bucket index (age 11m at check time).
	highBucketID := NodeID{0x00, 0x40}
	highAddr := addrWithPort(50)
	rt.addNode(nodeInfo{id: highBucketID, addr: highAddr}, t0)

	// Low-numbered bucket 0 filled later at t1 (age 9m at check time, still fresh)
	// and holding waiting replacement candidates.
	for i := range kBucketSize {
		rt.addNode(nodeInfo{id: NodeID{0x80, byte(i)}, addr: addrWithPort(i + 1)}, t1)
	}
	rt.addNode(nodeInfo{id: NodeID{0x80, 0xff}, addr: addrWithPort(99)}, t1)
	require.NotEmpty(t, rt.buckets[0].candidates)

	checkAt := t0.Add(11 * time.Minute)
	picked := rt.markForPing(checkAt, 10*time.Minute, kBucketSize)
	require.Len(t, picked, 1, "only the stale entry should be selected, never fresh bucket-0 entries with candidates")
	assert.Equal(t, highAddr, picked[0].addr, "stale high-index bucket entry must not starve behind fresh bucket-0 candidates")
}

func TestRoutingTableLearnSenderCannotHijackOrOverflowBucket(t *testing.T) {
	var self NodeID
	rt := newRoutingTable(self)
	t0 := time.Now()

	idX := NodeID{0x80, 0x01}
	idY := NodeID{0x80, 0x02}
	addrA := netip.MustParseAddrPort("203.0.113.1:6881")
	addrB := netip.MustParseAddrPort("198.51.100.2:6881")
	addrLoopback2 := netip.MustParseAddrPort("127.0.0.1:7002")

	// Confirmed via verified ping response path.
	rt.addNode(nodeInfo{id: idX, addr: addrA}, t0)

	// Unverified query claiming idX from a different address must neither overwrite
	// addrA nor refresh the liveness timestamp of the confirmed entry.
	rt.learnSenderNode(nodeInfo{id: idX, addr: addrB}, t0.Add(2*time.Second))
	rt.mu.Lock()
	require.Len(t, rt.buckets[0].entries, 1)
	assert.Equal(t, addrA, rt.buckets[0].entries[0].addr, "unverified sender must not hijack node ID address")
	assert.Equal(t, t0, rt.buckets[0].entries[0].lastSeen, "spoofed ID claim must not refresh liveness")
	rt.mu.Unlock()

	// Distinct ports on the same IP are allowed (multiple local 127.0.0.1 instances).
	rt.learnSenderNode(nodeInfo{id: idY, addr: addrLoopback2}, t0.Add(3*time.Second))
	rt.mu.Lock()
	require.Len(t, rt.buckets[0].entries, 2)
	rt.mu.Unlock()

	// Unverified flood of distinct (id, addr) pairs never exceeds kBucketSize and
	// never stuffs the bucket's replacement candidate cache.
	for i := range 4 * kBucketSize {
		id := NodeID{0x80, byte(i + 10)}
		addr := netip.AddrPortFrom(netip.AddrFrom4([4]byte{198, 51, 100, byte(i%250 + 1)}), uint16(20000+i))
		rt.learnSenderNode(nodeInfo{id: id, addr: addr}, t0.Add(time.Duration(i)*time.Second))
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	assert.LessOrEqual(t, len(rt.buckets[0].entries), kBucketSize)
	assert.Empty(t, rt.buckets[0].candidates, "unverified sender queries must not fill candidate cache")
}

func TestMoveEntryToTailRotatesWithoutLosingOrDuplicating(t *testing.T) {
	entries := []bucketEntry{
		{id: NodeID{1}, lastSeen: time.Unix(1, 0)},
		{id: NodeID{2}, lastSeen: time.Unix(2, 0)},
		{id: NodeID{3}, lastSeen: time.Unix(3, 0)},
	}
	moveEntryToTail(entries, 0)
	require.Len(t, entries, 3)
	assert.Equal(t, NodeID{2}, entries[0].id)
	assert.Equal(t, NodeID{3}, entries[1].id)
	assert.Equal(t, NodeID{1}, entries[2].id)
}

func TestRoutingTableNoDuplicatesUnderCrossKeyCollisions(t *testing.T) {
	var self NodeID
	rt := newRoutingTable(self)
	t0 := time.Now()

	// All IDs land in bucket 0 (top bit differs from self=0) and share a tiny
	// address pool so id/addr pairings repeatedly cross-collide.
	var ids []NodeID
	for i := byte(1); i <= 16; i++ {
		ids = append(ids, NodeID{0x80, i})
	}
	var addrs []netip.AddrPort
	for p := 20000; p < 20016; p++ {
		addrs = append(addrs, netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(p)))
	}

	rnd := rand.New(rand.NewPCG(42, 99))
	assertInvariant := func(step int) {
		t.Helper()
		rt.mu.Lock()
		defer rt.mu.Unlock()
		for bi := range rt.buckets {
			be := rt.buckets[bi].entries
			if len(be) > kBucketSize {
				t.Fatalf("step %d bucket %d exceeds kBucketSize: %d", step, bi, len(be))
			}
			for i := range be {
				for j := i + 1; j < len(be); j++ {
					if be[i].id == be[j].id || be[i].addr == be[j].addr {
						t.Fatalf("step %d duplicate entry in bucket %d: %+v and %+v", step, bi, be[i], be[j])
					}
				}
			}
		}
	}

	for step := range 10000 {
		n := nodeInfo{
			id:   ids[rnd.IntN(len(ids))],
			addr: addrs[rnd.IntN(len(addrs))],
		}
		ts := t0.Add(time.Duration(step) * time.Millisecond)
		switch rnd.IntN(3) {
		case 0, 1:
			rt.addNode(n, ts)
		default:
			rt.learnSenderNode(n, ts)
		}
		if step%200 == 199 {
			for _, target := range rt.markForPing(ts.Add(11*time.Minute), 10*time.Minute, kBucketSize) {
				rt.pingResult(target, rnd.IntN(2) == 0, ts)
			}
		}
		assertInvariant(step)
	}
}
