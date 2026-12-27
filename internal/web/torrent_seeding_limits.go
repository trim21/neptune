// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package web

import (
	"context"

	"github.com/swaggest/usecase"
	"github.com/trim21/errgo"

	"neptune/internal/client"
	"neptune/internal/web/jsonrpc"
)

// torrent.set_seeding_limits

type setSeedingLimitsRequest struct {
	SeedRatioLimit   *float64 `description:"per-torrent ratio override; >=0 sets limit (0 disables ratio limit even if global is set), omitted keeps current override"                                             json:"seed_ratio_limit"    validate:"omitempty,gte=0"`
	SeedTimeLimitSec *int64   `description:"per-torrent seed time override in seconds; >=0 sets limit (0 disables seed time limit), omitted keeps current override"                                                json:"seed_time_limit_sec" validate:"omitempty,gte=0,lte=9223372036"`
	SeedIdleLimitSec *int64   `description:"per-torrent idle (no uploaded bytes) time override in seconds; >=0 sets limit (0 disables idle limit), omitted keeps current override"                                 json:"seed_idle_limit_sec" validate:"omitempty,gte=0,lte=9223372036"`
	SeedLimitAction  *string  `description:"per-torrent action override on reaching a limit: stop pauses seeding and keeps the task, remove removes the task but keeps data files; omitted keeps current override" json:"seed_limit_action"   validate:"omitempty,oneof=stop remove"`
	InfoHash         string   `description:"torrent file hash"                                                                                                                                                     json:"info_hash"           required:"true"`
	Clear            bool     `description:"if true, clear all per-torrent overrides back to global config defaults before applying any non-null fields in this request"                                           json:"clear"`
}

type setSeedingLimitsResponse struct{}

func setSeedingLimits(h *jsonrpc.Handler, c *client.Client) {
	u := usecase.NewInteractor(
		func(ctx context.Context, req *setSeedingLimitsRequest, res *setSeedingLimitsResponse) error {
			ih, err := checkInfoHash(req.InfoHash)
			if err != nil {
				return err
			}

			if err := c.SetSeedingLimits(ih, req.SeedRatioLimit, req.SeedTimeLimitSec, req.SeedIdleLimitSec, req.SeedLimitAction, req.Clear); err != nil {
				return CodeError(1, errgo.Wrap(err, "failed to set seeding limits"))
			}
			return nil
		},
	)
	u.SetName("torrent.set_seeding_limits")
	h.Add(u)
}
