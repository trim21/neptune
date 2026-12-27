// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package dht

import (
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTokenValidationAndRotation(t *testing.T) {
	tm := newTokenManager()
	ip1 := netip.MustParseAddr("192.0.2.10")
	ip2 := netip.MustParseAddr("192.0.2.11")
	t0 := time.Now()

	tok1 := tm.make(ip1, t0)
	require.Len(t, tok1, tokenSize)

	assert.True(t, tm.valid(tok1, ip1, t0), "same IP token must validate")
	assert.False(t, tm.valid(tok1, ip2, t0), "different IP must fail")

	tampered := append([]byte(nil), tok1...)
	tampered[0] ^= 0x01
	assert.False(t, tm.valid(tampered, ip1, t0), "tampered token must fail")
	assert.False(t, tm.valid(tok1[:tokenSize-1], ip1, t0), "truncated token must fail")
	assert.False(t, tm.valid(nil, ip1, t0))

	// Rotate into previous secret: still valid inside grace window, not after.
	rotateAt := t0.Add(tokenRotateInterval)
	tm.rotate(rotateAt)
	assert.True(t, tm.valid(tok1, ip1, rotateAt), "previous secret accepted during grace period")

	tok2 := tm.make(ip1, rotateAt)
	assert.True(t, tm.valid(tok2, ip1, rotateAt), "new secret issued after rotation is valid")
	assert.False(t, tm.valid(tok1, ip2, rotateAt))

	afterGrace := rotateAt.Add(tokenPrevGrace + time.Second)
	assert.False(t, tm.valid(tok1, ip1, afterGrace), "previous secret rejected after grace expires")
	assert.True(t, tm.valid(tok2, ip1, afterGrace))

	// make() auto-rotates once rotate interval elapsed; new secret is distinct.
	tm2 := newTokenManager()
	autoTok1 := tm2.make(ip1, t0)
	autoTok2 := tm2.make(ip1, t0.Add(tokenRotateInterval+time.Second))
	assert.NotEqual(t, autoTok1, autoTok2, "rotation must generate a fresh secret")
}
