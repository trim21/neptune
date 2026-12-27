// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package dht

import (
	"crypto/hmac"
	"crypto/sha1"
	"net/netip"
	"sync"
	"time"

	"neptune/internal/pkg/random"
)

const (
	tokenSize           = 16
	tokenSecretSize     = 20
	tokenRotateInterval = 5 * time.Minute
	tokenPrevGrace      = 10 * time.Minute
)

type tokenManager struct {
	rotatedAt      time.Time
	prevValidUntil time.Time
	mu             sync.Mutex
	secret         [tokenSecretSize]byte
	prevSecret     [tokenSecretSize]byte
}

func newTokenManager() *tokenManager {
	tm := &tokenManager{}
	copy(tm.secret[:], random.Bytes(tokenSecretSize))
	copy(tm.prevSecret[:], random.Bytes(tokenSecretSize))
	tm.rotatedAt = time.Now()
	return tm
}

func (tm *tokenManager) make(ip netip.Addr, now time.Time) []byte {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	tm.rotateIfDueLocked(now)
	return computeToken(tm.secret[:], ip)
}

func (tm *tokenManager) valid(token []byte, ip netip.Addr, now time.Time) bool {
	if len(token) != tokenSize {
		return false
	}

	tm.mu.Lock()
	defer tm.mu.Unlock()

	if hmac.Equal(token, computeToken(tm.secret[:], ip)) {
		return true
	}
	if !tm.prevValidUntil.IsZero() && now.Before(tm.prevValidUntil) {
		return hmac.Equal(token, computeToken(tm.prevSecret[:], ip))
	}
	return false
}

func (tm *tokenManager) rotateIfDue(now time.Time) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	tm.rotateIfDueLocked(now)
}

func (tm *tokenManager) rotate(now time.Time) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	tm.rotateLocked(now)
}

func (tm *tokenManager) rotateIfDueLocked(now time.Time) {
	if now.Sub(tm.rotatedAt) >= tokenRotateInterval {
		tm.rotateLocked(now)
	}
}

func (tm *tokenManager) rotateLocked(now time.Time) {
	tm.prevSecret = tm.secret
	tm.prevValidUntil = now.Add(tokenPrevGrace)
	copy(tm.secret[:], random.Bytes(tokenSecretSize))
	tm.rotatedAt = now
}

func computeToken(secret []byte, ip netip.Addr) []byte {
	mac := hmac.New(sha1.New, secret)
	_, _ = mac.Write([]byte(ip.Unmap().String()))
	sum := mac.Sum(nil)
	return sum[:tokenSize]
}
