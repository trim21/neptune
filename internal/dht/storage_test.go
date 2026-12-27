// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package dht

import (
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPeerStorageTTLAndLimits(t *testing.T) {
	s := newPeerStorage()
	t0 := time.Now()
	ih1 := string(make([]byte, 19)) + "a"
	ih2 := string(make([]byte, 19)) + "b"

	p1 := netip.MustParseAddrPort("203.0.113.1:1111")
	p2 := netip.MustParseAddrPort("203.0.113.2:2222")
	require.True(t, s.put(ih1, p1, t0))
	require.True(t, s.put(ih1, p2, t0))

	got := s.get(ih1, t0.Add(time.Minute))
	assert.Equal(t, []string{compactValueString(p1), compactValueString(p2)}, got)

	// Expiry: at TTL boundary (now.After(exp) false at exact exp) still valid; after TTL dropped.
	assert.Len(t, s.get(ih1, t0.Add(peerTTL)), 2)
	assert.Empty(t, s.get(ih1, t0.Add(peerTTL+time.Second)))
	assert.Empty(t, s.get(ih1, t0.Add(peerTTL+time.Second)), "expired entries never returned")
	s.cleanup(t0.Add(peerTTL + time.Second))
	assert.Empty(t, s.entries[ih1], "cleanup deletes empty buckets")

	// Per-hash peer cap: refresh existing still allowed, new peers rejected once full.
	s2 := newPeerStorage()
	for i := range maxPeersPerHash {
		require.True(t, s2.put(ih2, netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, 1, byte(i / 256), byte(i % 256)}), uint16(20000+i)), t0))
	}
	overflow := netip.MustParseAddrPort("203.0.113.250:39999")
	assert.False(t, s2.put(ih2, overflow, t0), "new peer beyond maxPeersPerHash rejected")
	assert.True(t, s2.put(ih2, netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, 1, 0, 0}), 20000), t0.Add(time.Second)), "existing peer refresh still allowed")
	replyValues := s2.get(ih2, t0)
	require.Len(t, replyValues, maxGetPeersReplyValues, "get_peers reply caps returned values below MTU")
	uniq := make(map[string]bool, len(replyValues))
	for _, v := range replyValues {
		assert.Len(t, v, 6)
		uniq[v] = true
	}
	assert.Len(t, uniq, maxGetPeersReplyValues, "capped sample values are distinct")
	wireReply := encodeGetPeersReply("t1", NodeID{1}, []byte("0123456789012345"), replyValues, nil)
	assert.Less(t, len(wireReply), 1400, "encoded get_peers values reply stays well under 1500-byte MTU")

	// Info-hash map count cap.
	s3 := newPeerStorage()
	for i := range maxInfoHashes {
		key := fmt.Sprintf("%020d", i)
		require.True(t, s3.put(key, p1, t0))
	}
	extraKey := fmt.Sprintf("%020d", maxInfoHashes+1)
	assert.False(t, s3.put(extraKey, p1, t0), "info_hash map cap blocks memory flood")
	assert.True(t, s3.put(ih1OfIndex(0), p2, t0), "existing info_hash still accepts peers")
}

func ih1OfIndex(i int) string {
	return fmt.Sprintf("%020d", i)
}

func TestIPRateLimiter(t *testing.T) {
	rl := newIPRateLimiter(10, 5)
	ip := netip.MustParseAddr("127.0.0.1")
	other := netip.MustParseAddr("127.0.0.2")
	t0 := time.Now()

	for range 5 {
		assert.True(t, rl.allow(ip, t0))
	}
	assert.False(t, rl.allow(ip, t0), "burst exhausted -> drop")
	assert.True(t, rl.allow(other, t0), "other IP has independent bucket")

	// Refill after 200ms at 10/s adds 2 tokens.
	assert.True(t, rl.allow(ip, t0.Add(200*time.Millisecond)))
	assert.True(t, rl.allow(ip, t0.Add(200*time.Millisecond)))
	assert.False(t, rl.allow(ip, t0.Add(200*time.Millisecond)))

	// Idle entries are garbage-collected.
	rl.cleanup(t0.Add(limiterIdleExpiry + time.Second))
	rl.mu.Lock()
	assert.Empty(t, rl.buckets)
	rl.mu.Unlock()
}

func TestIPRateLimiterMapCap(t *testing.T) {
	rl := newIPRateLimiter(10, 5)
	now := time.Now()

	for i := range maxRateLimiterIPs {
		ip := netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)})
		if !rl.allow(ip, now) {
			t.Fatalf("IP %v unexpectedly rejected before map cap", ip)
		}
	}
	require.Len(t, rl.buckets, maxRateLimiterIPs)

	overflowIP := netip.MustParseAddr("203.0.113.254")
	assert.False(t, rl.allow(overflowIP, now), "unknown IP beyond cap must be rejected without growing map")
	assert.Len(t, rl.buckets, maxRateLimiterIPs, "bucket map must never exceed hard cap")

	knownIP := netip.AddrFrom4([4]byte{10, 0, 0, 1})
	assert.True(t, rl.allow(knownIP, now), "existing IP bucket is still served when map is full")
}
