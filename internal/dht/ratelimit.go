// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package dht

import (
	"net/netip"
	"sync"
	"time"
)

const (
	defaultRatePerSec = 100
	defaultRateBurst  = 200
	limiterIdleExpiry = 5 * time.Minute
	maxRateLimiterIPs = 65536
)

type ipRateLimiter struct {
	buckets map[netip.Addr]*ipTokenBucket
	rate    float64
	burst   float64
	mu      sync.Mutex
}

type ipTokenBucket struct {
	last   time.Time
	tokens float64
}

func newIPRateLimiter(rate, burst float64) *ipRateLimiter {
	return &ipRateLimiter{
		buckets: make(map[netip.Addr]*ipTokenBucket),
		rate:    rate,
		burst:   burst,
	}
}

func (l *ipRateLimiter) allow(ip netip.Addr, now time.Time) bool {
	ip = ip.Unmap()
	if !ip.IsValid() {
		return false
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[ip]
	if !ok {
		if len(l.buckets) >= maxRateLimiterIPs {
			return false
		}
		l.buckets[ip] = &ipTokenBucket{last: now, tokens: l.burst - 1}
		return l.burst >= 1
	}
	b.tokens = min(l.burst, b.tokens+now.Sub(b.last).Seconds()*l.rate)
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func (l *ipRateLimiter) cleanup(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for ip, b := range l.buckets {
		if now.Sub(b.last) > limiterIdleExpiry {
			delete(l.buckets, ip)
		}
	}
}
