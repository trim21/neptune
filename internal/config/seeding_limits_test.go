// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSeedingLimitsDefaults(t *testing.T) {
	cfg, err := Load("", Overrides{})
	require.NoError(t, err)
	assert.Zero(t, cfg.App.SeedRatioLimit)
	assert.Zero(t, cfg.App.SeedTimeLimit)
	assert.Zero(t, cfg.App.SeedIdleLimit)
	assert.Equal(t, SeedLimitActionStop, cfg.App.SeedLimitAction)

	cfg, err = Load(writeConfig(t, "config.toml", "[application]\nseed-limit-action = \"\"\n"), Overrides{})
	require.NoError(t, err)
	assert.Equal(t, SeedLimitActionStop, cfg.App.SeedLimitAction)

	cfg, err = Load(writeConfig(t, "config.toml", `
[application]
seed-ratio-limit = 2.5
seed-time-limit = 9000000000000
seed-idle-limit = 900000000000
seed-limit-action = "remove"
`), Overrides{})
	require.NoError(t, err)
	assert.InDelta(t, 2.5, cfg.App.SeedRatioLimit, 1e-9)
	assert.Equal(t, 2*time.Hour+30*time.Minute, cfg.App.SeedTimeLimit)
	assert.Equal(t, 15*time.Minute, cfg.App.SeedIdleLimit)
	assert.Equal(t, SeedLimitActionRemove, cfg.App.SeedLimitAction)
}

func TestSeedingLimitsValidation(t *testing.T) {
	cases := []struct {
		name    string
		file    string
		content string
	}{
		{"toml negative ratio", "config.toml", "[application]\nseed-ratio-limit = -0.1\n"},
		{"toml negative seed time", "config.toml", "[application]\nseed-time-limit = -1000000000\n"},
		{"toml negative idle", "config.toml", "[application]\nseed-idle-limit = -1000000000\n"},
		{"toml invalid action", "config.toml", "[application]\nseed-limit-action = \"delete\"\n"},
		{"lua negative ratio", "config.lua", `neptune.set("application.seed-ratio-limit", -1)`},
		{"lua negative seed time", "config.lua", `neptune.set("application.seed-time-limit", "-10s")`},
		{"lua negative idle", "config.lua", `neptune.set("application.seed-idle-limit", "-1s")`},
		{"lua invalid action", "config.lua", `neptune.set("application.seed-limit-action", "delete")`},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tt.file, tt.content), Overrides{})
			require.ErrorContains(t, err, "invalid config")
		})
	}
}
