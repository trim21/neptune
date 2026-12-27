// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package dht

import (
	"bytes"
	"math/bits"
	"math/rand/v2"
	"net/netip"
	"slices"
	"sync"
	"time"

	"neptune/internal/pkg/random"
)

const (
	kBucketSize       = 8
	numRoutingBuckets = 20 * 8
	maxBucketCands    = 16
	stalePingMaxAge   = 2 * time.Minute
)

type NodeID [20]byte

type nodeInfo struct {
	addr netip.AddrPort
	id   NodeID
}

type bucketEntry struct {
	lastSeen   time.Time
	pingSentAt time.Time
	addr       netip.AddrPort
	id         NodeID
	pinging    bool
}

type kBucket struct {
	entries    []bucketEntry
	candidates []nodeInfo
}

// routingTable maps the 160 possible highest-differing-bit positions to fixed
// k-buckets. Every method locks internally and never performs socket I/O.
type routingTable struct {
	buckets [numRoutingBuckets]kBucket
	mu      sync.Mutex
	self    NodeID
}

func newRoutingTable(self NodeID) *routingTable {
	return &routingTable{self: self}
}

func randomNodeID() NodeID {
	var id NodeID
	copy(id[:], random.Bytes(len(id)))
	return id
}

func xorDistance(a, b NodeID) [20]byte {
	var d [20]byte
	for i := range d {
		d[i] = a[i] ^ b[i]
	}
	return d
}

func compareNodeDistance(target NodeID, a, b NodeID) int {
	da, db := xorDistance(target, a), xorDistance(target, b)
	if c := bytes.Compare(da[:], db[:]); c != 0 {
		return c
	}
	return bytes.Compare(a[:], b[:])
}

// bucketIndex returns the position (0..159) of the most significant bit where
// self and other differ, or -1 when the IDs are identical.
func bucketIndex(self, other NodeID) int {
	for i := range 20 {
		if x := self[i] ^ other[i]; x != 0 {
			return i*8 + bits.LeadingZeros8(x)
		}
	}
	return -1
}

func normalizeNode(n nodeInfo) (nodeInfo, bool) {
	if !n.addr.IsValid() || n.addr.Port() == 0 {
		return nodeInfo{}, false
	}
	ip := n.addr.Addr().Unmap()
	if !ip.Is4() || ip.IsUnspecified() {
		return nodeInfo{}, false
	}
	n.addr = netip.AddrPortFrom(ip, n.addr.Port())
	return n, true
}

// addNode inserts or refreshes a confirmed node. Each bucket invariant keeps
// node IDs and IP:port addresses pairwise distinct so partial-key updates can
// never replicate one node's key across slots. When the bucket is full the node
// is kept in a bounded candidate list and a liveness ping is signalled.
func (rt *routingTable) addNode(n nodeInfo, now time.Time) {
	n, ok := normalizeNode(n)
	if !ok {
		return
	}
	idx := bucketIndex(rt.self, n.id)
	if idx < 0 {
		return
	}

	rt.mu.Lock()
	defer rt.mu.Unlock()

	b := &rt.buckets[idx]
	for {
		idIdx, addrIdx := -1, -1
		for i := range b.entries {
			if b.entries[i].id == n.id {
				idIdx = i
			}
			if b.entries[i].addr == n.addr {
				addrIdx = i
			}
		}
		if idIdx >= 0 && addrIdx >= 0 && idIdx != addrIdx {
			// Confirmed response from n.id at n.addr supersedes its old address
			// entry; drop that stale entry before updating the target entry.
			b.entries = slices.Delete(b.entries, idIdx, idIdx+1)
			continue
		}
		i := idIdx
		if i < 0 {
			i = addrIdx
		}
		if i >= 0 {
			b.entries[i].id = n.id
			b.entries[i].addr = n.addr
			b.entries[i].lastSeen = now
			b.entries[i].pinging = false
			moveEntryToTail(b.entries, i)
			return
		}
		break
	}

	if len(b.entries) < kBucketSize {
		b.entries = append(b.entries, bucketEntry{id: n.id, addr: n.addr, lastSeen: now})
		return
	}

	for i := len(b.candidates) - 1; i >= 0; i-- {
		if b.candidates[i].id == n.id || b.candidates[i].addr == n.addr {
			b.candidates = slices.Delete(b.candidates, i, i+1)
		}
	}
	b.candidates = append(b.candidates, n)
	if len(b.candidates) > maxBucketCands {
		b.candidates = slices.Delete(b.candidates, 0, len(b.candidates)-maxBucketCands)
	}
}

// learnSenderNode learns a node from an unverified incoming query while keeping
// the bucket's ID and address uniqueness invariant. A claim for an already-known
// node ID is ignored; an existing endpoint may adopt a new (not-yet-known) node
// ID. Distinct ports on the same IP remain allowed so multiple local instances
// sharing 127.0.0.1 interoperate.
func (rt *routingTable) learnSenderNode(n nodeInfo, now time.Time) {
	n, ok := normalizeNode(n)
	if !ok {
		return
	}
	idx := bucketIndex(rt.self, n.id)
	if idx < 0 {
		return
	}

	rt.mu.Lock()
	defer rt.mu.Unlock()

	b := &rt.buckets[idx]
	for i := range b.entries {
		if b.entries[i].id == n.id {
			return
		}
	}
	for i := range b.entries {
		if b.entries[i].addr == n.addr {
			b.entries[i].id = n.id
			b.entries[i].lastSeen = now
			moveEntryToTail(b.entries, i)
			return
		}
	}

	if len(b.entries) >= kBucketSize {
		return
	}
	b.entries = append(b.entries, bucketEntry{id: n.id, addr: n.addr, lastSeen: now})
}

func moveEntryToTail(entries []bucketEntry, i int) {
	if i < 0 || i >= len(entries)-1 {
		return
	}
	cur := entries[i]
	copy(entries[i:], entries[i+1:])
	entries[len(entries)-1] = cur
}

// markForPing picks up to limit entries whose lastSeen is older than staleAfter,
// marking them as ping-in-flight so they are not pinged twice. Healthy entries
// are never pinged merely because a bucket holds replacement candidates.
func (rt *routingTable) markForPing(now time.Time, staleAfter time.Duration, limit int) []nodeInfo {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	var out []nodeInfo
	for bi := range rt.buckets {
		b := &rt.buckets[bi]
		for i := range b.entries {
			if len(out) >= limit {
				return out
			}
			e := &b.entries[i]
			if e.pinging {
				if now.Sub(e.pingSentAt) < stalePingMaxAge {
					continue
				}
				e.pinging = false
			}
			if now.Sub(e.lastSeen) >= staleAfter {
				e.pinging = true
				e.pingSentAt = now
				out = append(out, nodeInfo{id: e.id, addr: e.addr})
			}
		}
	}
	return out
}

// pingResult applies an out-of-lock liveness probe result. Failed nodes are
// removed and their slot is filled from the bucket's waiting candidates.
func (rt *routingTable) pingResult(target nodeInfo, confirmed bool, now time.Time) {
	idx := bucketIndex(rt.self, target.id)
	if idx < 0 {
		return
	}

	rt.mu.Lock()
	defer rt.mu.Unlock()

	b := &rt.buckets[idx]
	for i := range b.entries {
		e := &b.entries[i]
		if e.id != target.id || e.addr != target.addr {
			continue
		}
		if confirmed {
			e.pinging = false
			e.lastSeen = now
			return
		}

		b.entries = slices.Delete(b.entries, i, i+1)
		rt.promoteCandidatesLocked(b, now)
		return
	}
}

func (rt *routingTable) promoteCandidatesLocked(b *kBucket, now time.Time) {
	for len(b.candidates) > 0 && len(b.entries) < kBucketSize {
		cand := b.candidates[0]
		copy(b.candidates, b.candidates[1:])
		b.candidates[len(b.candidates)-1] = nodeInfo{}
		b.candidates = b.candidates[:len(b.candidates)-1]

		dup := false
		for i := range b.entries {
			if b.entries[i].id == cand.id || b.entries[i].addr == cand.addr {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		b.entries = append(b.entries, bucketEntry{id: cand.id, addr: cand.addr, lastSeen: now})
	}
}

func (rt *routingTable) nearest(target NodeID, k int) []nodeInfo {
	rt.mu.Lock()
	out := make([]nodeInfo, 0, 64)
	for bi := range rt.buckets {
		for i := range rt.buckets[bi].entries {
			e := &rt.buckets[bi].entries[i]
			out = append(out, nodeInfo{id: e.id, addr: e.addr})
		}
	}
	rt.mu.Unlock()

	slices.SortFunc(out, func(a, b nodeInfo) int {
		return compareNodeDistance(target, a.id, b.id)
	})
	if len(out) > k {
		out = out[:k]
	}
	return out
}

func (rt *routingTable) count() int {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	total := 0
	for bi := range rt.buckets {
		total += len(rt.buckets[bi].entries)
	}
	return total
}

// randomTargetForBucket picks a random ID whose highest differing bit with self
// is exactly bucket b.
func randomTargetForBucket(self NodeID, b int) NodeID {
	id := self
	rnd := random.Bytes(20)
	byteIdx := b / 8
	bitPos := uint(7 - b%8)
	id[byteIdx] ^= byte(1) << bitPos

	mask := byte((1 << bitPos) - 1)
	id[byteIdx] = (id[byteIdx] &^ mask) | (rnd[byteIdx] & mask)
	copy(id[byteIdx+1:], rnd[byteIdx+1:])
	return id
}

func nonEmptyBucketIndices(rt *routingTable) []int {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	var out []int
	for bi := range rt.buckets {
		if len(rt.buckets[bi].entries) > 0 {
			out = append(out, bi)
		}
	}
	return out
}

func shuffledInts(in []int) []int {
	out := slices.Clone(in)
	rand.Shuffle(len(out), func(i, j int) {
		out[i], out[j] = out[j], out[i]
	})
	return out
}
