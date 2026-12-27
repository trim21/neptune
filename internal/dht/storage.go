// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package dht

import (
	"maps"
	"net/netip"
	"slices"
	"sync"
	"time"
)

const (
	peerTTL                = 30 * time.Minute
	maxPeersPerHash        = 256
	maxInfoHashes          = 10000
	maxGetPeersReplyValues = 32
)

type peerStorage struct {
	entries map[string]map[netip.AddrPort]time.Time
	mu      sync.Mutex
}

func newPeerStorage() *peerStorage {
	return &peerStorage{entries: make(map[string]map[netip.AddrPort]time.Time)}
}

func (s *peerStorage) put(infoHash string, peer netip.AddrPort, now time.Time) bool {
	if len(infoHash) != 20 || !peer.IsValid() || peer.Port() == 0 {
		return false
	}
	peer = netip.AddrPortFrom(peer.Addr().Unmap(), peer.Port())
	if !peer.Addr().Is4() || peer.Addr().IsUnspecified() {
		return false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	m, ok := s.entries[infoHash]
	if !ok {
		if len(s.entries) >= maxInfoHashes {
			return false
		}
		m = make(map[netip.AddrPort]time.Time)
		s.entries[infoHash] = m
	}
	if _, exists := m[peer]; !exists && len(m) >= maxPeersPerHash {
		return false
	}
	m[peer] = now.Add(peerTTL)
	return true
}

// get returns up to maxGetPeersReplyValues unexpired peers as 6-byte compact
// IPv4:port strings. Capping before sorting samples an unbiased subset from map
// order and keeps replies small enough to avoid IP fragmentation. The selected
// values are sorted for deterministic wire output.
func (s *peerStorage) get(infoHash string, now time.Time) []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	m := s.entries[infoHash]
	out := make([]string, 0, min(len(m), maxGetPeersReplyValues))
	for peer, exp := range m {
		if now.After(exp) {
			continue
		}
		out = append(out, compactValueString(peer))
		if len(out) >= maxGetPeersReplyValues {
			break
		}
	}
	slices.Sort(out)
	return out
}

func (s *peerStorage) cleanup(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for key, m := range s.entries {
		maps.DeleteFunc(m, func(_ netip.AddrPort, exp time.Time) bool {
			return now.After(exp)
		})
		if len(m) == 0 {
			delete(s.entries, key)
		}
	}
}
