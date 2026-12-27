// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package download

import (
	"time"
)

// SeedingLimitsOverride holds per-torrent seeding limit overrides. A nil field
// follows the global config; a non-nil value (including 0) overrides it.
type SeedingLimitsOverride struct {
	SeedRatioLimit   *float64
	SeedTimeLimitSec *int64
	SeedIdleLimitSec *int64
	SeedLimitAction  *string
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneFloat64Ptr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func (o SeedingLimitsOverride) clone() SeedingLimitsOverride {
	return SeedingLimitsOverride{
		SeedRatioLimit:   cloneFloat64Ptr(o.SeedRatioLimit),
		SeedTimeLimitSec: cloneInt64Ptr(o.SeedTimeLimitSec),
		SeedIdleLimitSec: cloneInt64Ptr(o.SeedIdleLimitSec),
		SeedLimitAction:  cloneStringPtr(o.SeedLimitAction),
	}
}

// GetSeedingLimits returns a copy of the current per-torrent overrides.
func (d *Download) GetSeedingLimits() SeedingLimitsOverride {
	d.seedingLimitsMu.RLock()
	defer d.seedingLimitsMu.RUnlock()
	return d.seedingLimits.clone()
}

// UpdateSeedingLimits applies fn to a copy of the overrides and persists the result.
func (d *Download) UpdateSeedingLimits(fn func(*SeedingLimitsOverride)) {
	d.seedingLimitsMu.Lock()
	next := d.seedingLimits.clone()
	fn(&next)
	d.seedingLimits = next
	d.seedingLimitsMu.Unlock()

	d.saveResume()
}

// SeedingLimitStats is a snapshot of the counters and timestamps used by the
// client seeding-limit checker.
type SeedingLimitStats struct {
	CompletedAt time.Time // zero when completion time is not set
	TotalLength int64
	Uploaded    int64
	Downloaded  int64
	State       State
}

// SeedingLimitStats returns a lightweight snapshot without taking d.s.mu.
func (d *Download) SeedingLimitStats() SeedingLimitStats {
	var completedAt time.Time
	if ns := d.completedAt.Load(); ns > 0 {
		completedAt = time.Unix(0, ns)
	}
	return SeedingLimitStats{
		State:       d.GetState(),
		TotalLength: d.info.TotalLength,
		Uploaded:    d.uploaded.Load(),
		Downloaded:  d.downloaded.Load(),
		CompletedAt: completedAt,
	}
}
