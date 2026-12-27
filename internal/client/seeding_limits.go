// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package client

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/rs/zerolog/log"

	"neptune/internal/config"
	"neptune/internal/download"
	"neptune/internal/metainfo"
)

const seedingLimitCheckInterval = time.Minute

// SeedingLimits is the effective seeding limit configuration for a torrent after
// merging the global config with per-torrent overrides.
type SeedingLimits struct {
	Action        string
	RatioLimit    float64
	SeedTimeLimit time.Duration
	SeedIdleLimit time.Duration
}

func seedingDurationFromSec(sec *int64) time.Duration {
	if sec == nil || *sec <= 0 {
		return 0
	}
	return time.Duration(*sec) * time.Second
}

func (c *Client) effectiveSeedingLimits(o download.SeedingLimitsOverride) SeedingLimits {
	app := c.session.Config.App
	l := SeedingLimits{
		RatioLimit:    app.SeedRatioLimit,
		SeedTimeLimit: app.SeedTimeLimit,
		SeedIdleLimit: app.SeedIdleLimit,
		Action:        app.SeedLimitAction,
	}
	if o.SeedRatioLimit != nil {
		l.RatioLimit = *o.SeedRatioLimit
	}
	if o.SeedTimeLimitSec != nil {
		l.SeedTimeLimit = seedingDurationFromSec(o.SeedTimeLimitSec)
	}
	if o.SeedIdleLimitSec != nil {
		l.SeedIdleLimit = seedingDurationFromSec(o.SeedIdleLimitSec)
	}
	if o.SeedLimitAction != nil {
		l.Action = *o.SeedLimitAction
	}
	if l.Action == "" {
		l.Action = config.SeedLimitActionStop
	}
	return l
}

// SetSeedingLimits updates per-torrent seeding limit overrides and persists them.
// A nil field leaves that override unchanged; a non-nil numeric value (including
// 0, which disables that limit) sets it. If clear is true, all existing overrides
// are cleared first so unspecified fields return to following the global config.
func (c *Client) SetSeedingLimits(
	h metainfo.Hash,
	ratio *float64,
	seedTimeSec *int64,
	seedIdleSec *int64,
	action *string,
	clearAll bool,
) error {
	const maxDurationSec int64 = math.MaxInt64 / int64(time.Second)
	if ratio != nil && (math.IsNaN(*ratio) || math.IsInf(*ratio, 0) || *ratio < 0) {
		return errors.New("seed_ratio_limit must be a non-negative finite number")
	}
	if seedTimeSec != nil && (*seedTimeSec < 0 || *seedTimeSec > maxDurationSec) {
		return fmt.Errorf("seed_time_limit_sec must be between 0 and %d", maxDurationSec)
	}
	if seedIdleSec != nil && (*seedIdleSec < 0 || *seedIdleSec > maxDurationSec) {
		return fmt.Errorf("seed_idle_limit_sec must be between 0 and %d", maxDurationSec)
	}
	if action != nil && *action != config.SeedLimitActionStop && *action != config.SeedLimitActionRemove {
		return fmt.Errorf("seed_limit_action must be %q or %q", config.SeedLimitActionStop, config.SeedLimitActionRemove)
	}

	c.m.RLock()
	d, ok := c.downloadMap[h]
	c.m.RUnlock()
	if !ok {
		return fmt.Errorf("torrent %s not exists", h)
	}

	d.UpdateSeedingLimits(func(o *download.SeedingLimitsOverride) {
		if clearAll {
			o.SeedRatioLimit = nil
			o.SeedTimeLimitSec = nil
			o.SeedIdleLimitSec = nil
			o.SeedLimitAction = nil
		}
		if ratio != nil {
			v := *ratio
			o.SeedRatioLimit = &v
		}
		if seedTimeSec != nil {
			v := *seedTimeSec
			o.SeedTimeLimitSec = &v
		}
		if seedIdleSec != nil {
			v := *seedIdleSec
			o.SeedIdleLimitSec = &v
		}
		if action != nil {
			v := *action
			o.SeedLimitAction = &v
		}
	})
	return nil
}

type seedingLimitProgress struct {
	enteredAt    time.Time
	lastUploadAt time.Time
	lastUploaded int64
}

// seedingLimitDecision reports whether the torrent has reached any enabled
// seeding limit and returns the resolved action ("stop" or "remove").
//
// Counters use the same cumulative semantics persisted in Resume: uploaded is
// total uploaded bytes and downloaded is total downloaded bytes (not reset per
// session). The ratio denominator is max(downloaded, totalLength) so pure
// seeding (downloaded == 0) does not inflate the ratio with a tiny denominator.
// Seed time is measured from CompletedAt, falling back to enteredAt (the time
// this run first observed the torrent in Seeding) when CompletedAt is unset.
// Idle time is measured from entering Seeding or the last observed increase in
// the uploaded counter, whichever is more recent.
func seedingLimitDecision(
	limits SeedingLimits,
	stats download.SeedingLimitStats,
	progress *seedingLimitProgress,
	now time.Time,
) (string, bool) {
	action := limits.Action
	if action == "" {
		action = config.SeedLimitActionStop
	}

	if stats.State != Seeding {
		*progress = seedingLimitProgress{}
		return action, false
	}
	if limits.RatioLimit <= 0 && limits.SeedTimeLimit <= 0 && limits.SeedIdleLimit <= 0 {
		*progress = seedingLimitProgress{}
		return action, false
	}

	if progress.enteredAt.IsZero() {
		progress.enteredAt = now
		progress.lastUploaded = stats.Uploaded
		progress.lastUploadAt = now
	} else if stats.Uploaded != progress.lastUploaded {
		progress.lastUploaded = stats.Uploaded
		progress.lastUploadAt = now
	}

	if limits.RatioLimit > 0 {
		denom := max(stats.Downloaded, stats.TotalLength)
		if denom > 0 && float64(stats.Uploaded)/float64(denom) >= limits.RatioLimit {
			return action, true
		}
	}

	if limits.SeedTimeLimit > 0 {
		start := stats.CompletedAt
		if start.IsZero() {
			start = progress.enteredAt
		}
		if now.Sub(start) >= limits.SeedTimeLimit {
			return action, true
		}
	}

	if limits.SeedIdleLimit > 0 && now.Sub(progress.lastUploadAt) >= limits.SeedIdleLimit {
		return action, true
	}

	return action, false
}

func (c *Client) runSeedingLimitChecker() {
	ticker := time.NewTicker(seedingLimitCheckInterval)
	defer ticker.Stop()

	progress := make(map[metainfo.Hash]seedingLimitProgress)
	for {
		select {
		case <-c.session.Ctx.Done():
			return
		case now := <-ticker.C:
			c.checkSeedingLimits(now, progress)
		}
	}
}

// checkSeedingLimits scans seeding torrents once. It never holds c.m or any
// Download internal lock while calling Stop or RemoveTorrent.
func (c *Client) checkSeedingLimits(now time.Time, progress map[metainfo.Hash]seedingLimitProgress) {
	c.m.RLock()
	torrents := append([]*Download(nil), c.downloads...)
	c.m.RUnlock()

	for _, d := range torrents {
		h := d.InfoHash()
		stats := d.SeedingLimitStats()
		if stats.State != Seeding {
			delete(progress, h)
			continue
		}

		limits := c.effectiveSeedingLimits(d.GetSeedingLimits())
		p := progress[h]
		action, reached := seedingLimitDecision(limits, stats, &p, now)
		progress[h] = p
		if !reached {
			continue
		}

		log.Info().Stringer("hash", h).Str("action", action).Msg("seeding limit reached")
		if action == config.SeedLimitActionRemove {
			// removeData=false: remove the task but keep data files on disk.
			if err := c.RemoveTorrent(h, false); err != nil {
				log.Warn().Stringer("hash", h).Err(err).Msg("failed to remove torrent after seeding limit")
			}
			delete(progress, h)
			continue
		}

		if err := d.Stop(); err != nil {
			log.Warn().Stringer("hash", h).Err(err).Msg("failed to stop torrent after seeding limit")
			continue
		}
		d.SaveResume()
	}
}
