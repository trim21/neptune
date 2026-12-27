// Copyright 2025 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"neptune/internal/pkg/null"
)

func writeConfig(t *testing.T, name, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	return path
}

// TestLuaConfigKeys pins the Lua key surface. Adding a config field changes this
// list, so the change has to be deliberate.
func TestLuaConfigKeys(t *testing.T) {
	want := []string{
		"application.connection-speed",
		"application.crypto",
		"application.dht",
		"application.download-dir",
		"application.download-slots",
		"application.fallocate",
		"application.global-connections-limit",
		"application.global-download-speed-limit",
		"application.global-upload-slots",
		"application.global-upload-speed-limit",
		"application.hook.on-download-completed",
		"application.hook.on-download-started",
		"application.hook.timeout",
		"application.max-http-parallel",
		"application.max-rpc-request-body-size",
		"application.num-want",
		"application.p2p-port",
		"application.piece-pick-strategy",
		"application.recheck-on-complete",
		"application.slow-download-speed-threshold",
		"application.torrent-connection-limit",
	}

	assert.Equal(t, want, validConfigKeys())
}

// TestLuaConfigRoundTrip writes and reads back every key through the Lua API, so
// a field whose converter or getter does not match its type fails here.
func TestLuaConfigRoundTrip(t *testing.T) {
	samples := map[reflect.Type]string{
		reflect.TypeFor[string](): `"sample"`,
		reflect.TypeFor[bool]():   `true`,
		reflect.TypeFor[int]():    `7`,
		reflect.TypeFor[int64]():  `7`,
		reflect.TypeFor[uint16](): `7`,
		durationType:              `"1m30s"`,
	}

	// Fields that constrain their value need a value validation accepts.
	explicit := map[string]string{
		"application.crypto":              `"force"`,
		"application.piece-pick-strategy": `"sequential"`,
	}

	var script strings.Builder

	for _, key := range validConfigKeys() {
		typ := configFieldType(t, key)

		sample, ok := explicit[key]
		if !ok {
			sample, ok = samples[typ]
		}
		require.Truef(t, ok, "no sample value for %s of type %s", key, typ)

		fmt.Fprintf(&script, "neptune.set(%q, %s)\nassert(neptune.get(%q) == %s, %q)\n", key, sample, key, sample, key)
	}

	_, err := Load(writeConfig(t, "config.lua", script.String()), Overrides{})
	require.NoError(t, err)
}

func configFieldType(t *testing.T, key string) reflect.Type {
	t.Helper()

	index, ok := configLeafFields[key]
	require.Truef(t, ok, "unknown config key %s", key)

	var cfg Config

	return reflect.ValueOf(&cfg).Elem().FieldByIndex(index).Type()
}

// TestLuaValueConversions pins the conversion rules: a field takes its own Lua
// type or a string parsed as the target type, and nothing else.
func TestLuaValueConversions(t *testing.T) {
	cases := []struct {
		key   string
		value string // Lua literal
		want  string // expected error substring, empty when the value is accepted
	}{
		// string
		{key: "application.download-dir", value: `"data"`},
		{key: "application.download-dir", value: `42`, want: "expected string, got number"},
		{key: "application.download-dir", value: `true`, want: "expected string, got boolean"},
		{key: "application.download-dir", value: `nil`, want: "expected string, got nil"},

		// boolean
		{key: "application.fallocate", value: `true`},
		{key: "application.fallocate", value: `false`},
		{key: "application.fallocate", value: `"true"`},
		{key: "application.fallocate", value: `"false"`},
		{key: "application.fallocate", value: `0`, want: "expected boolean or string, got number"},
		{key: "application.fallocate", value: `1`, want: "expected boolean or string, got number"},
		{key: "application.fallocate", value: `nil`, want: "expected boolean or string, got nil"},
		{key: "application.fallocate", value: `"0"`, want: `expected "true" or "false", got "0"`},
		{key: "application.fallocate", value: `"yes"`, want: `expected "true" or "false", got "yes"`},

		// uint16
		{key: "application.p2p-port", value: `12345`},
		{key: "application.p2p-port", value: `"12345"`},
		{key: "application.p2p-port", value: `12345.0`},
		{key: "application.p2p-port", value: `12345.5`, want: "expected an integer, got 12345.5"},
		{key: "application.p2p-port", value: `"12345.5"`, want: `"12345.5" is not an integer`},
		{key: "application.p2p-port", value: `"1e3"`, want: `"1e3" is not an integer`},
		{key: "application.p2p-port", value: `"abc"`, want: `"abc" is not an integer`},
		{key: "application.p2p-port", value: `" 12345"`, want: `" 12345" is not an integer`},
		{key: "application.p2p-port", value: `70000`, want: "out of range for uint16"},
		{key: "application.p2p-port", value: `"70000"`, want: "out of range for uint16"},
		{key: "application.p2p-port", value: `-1`, want: "out of range for uint16"},
		{key: "application.p2p-port", value: `"-1"`, want: `"-1" is not an integer`},
		{key: "application.p2p-port", value: `true`, want: "expected number or string, got boolean"},
		{key: "application.p2p-port", value: `nil`, want: "expected number or string, got nil"},

		// int
		{key: "application.max-http-parallel", value: `12`},
		{key: "application.max-http-parallel", value: `"12"`},
		{key: "application.max-http-parallel", value: `1.9`, want: "expected an integer, got 1.9"},

		// int64
		{key: "application.global-upload-speed-limit", value: `0`},
		{key: "application.global-upload-speed-limit", value: `"0"`},
		{key: "application.global-upload-speed-limit", value: `200 * 1024 * 1024`},
		{key: "application.global-upload-speed-limit", value: `1e3`},
		{key: "application.global-upload-speed-limit", value: `"1e3"`, want: `"1e3" is not an integer`},
		{key: "application.global-upload-speed-limit", value: `0.5`, want: "expected an integer, got 0.5"},
		{key: "application.global-upload-speed-limit", value: `"9223372036854775808"`, want: "out of range for int64"},

		// duration
		{key: "application.hook.timeout", value: `"30s"`},
		{key: "application.hook.timeout", value: `"1m30s"`},
		{key: "application.hook.timeout", value: `30`, want: "expected string, got number"},
		{key: "application.hook.timeout", value: `true`, want: "expected string, got boolean"},
		{key: "application.hook.timeout", value: `"30"`, want: "missing unit"},
	}

	for i, tt := range cases {
		t.Run(fmt.Sprintf("%02d %s", i, tt.key), func(t *testing.T) {
			script := writeConfig(t, "config.lua", fmt.Sprintf("neptune.set(%q, %s)", tt.key, tt.value))

			_, err := Load(script, Overrides{})
			if tt.want == "" {
				require.NoError(t, err)

				return
			}

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

// TestLuaGetTypes keeps neptune.get() returning the Lua type that matches the
// field, so a script can keep working with what it reads back.
func TestLuaGetTypes(t *testing.T) {
	script := writeConfig(t, "config.lua", `
assert(type(neptune.get("application.download-dir")) == "string")
assert(type(neptune.get("application.fallocate")) == "boolean")
assert(type(neptune.get("application.p2p-port")) == "number")
assert(type(neptune.get("application.global-upload-speed-limit")) == "number")
assert(type(neptune.get("application.hook.timeout")) == "string")
`)

	_, err := Load(script, Overrides{})
	require.NoError(t, err)
}

// TestLoadLuaRecheckOnComplete is a regression test: the key was reachable from
// TOML but missing from the hand-written Lua key table.
func TestLoadLuaRecheckOnComplete(t *testing.T) {
	script := writeConfig(t, "config.lua", `neptune.set("application.recheck-on-complete", true)`)

	cfg, err := Load(script, Overrides{})
	require.NoError(t, err)
	assert.True(t, cfg.App.RecheckOnComplete)
}

func TestLoadTOML(t *testing.T) {
	path := writeConfig(t, "config.toml", `
[application]
p2p-port = 12345
recheck-on-complete = true
piece-pick-strategy = "sequential"
crypto = "force"
`)

	cfg, err := Load(path, Overrides{})
	require.NoError(t, err)
	assert.Equal(t, uint16(12345), cfg.App.P2PPort)
	assert.True(t, cfg.App.RecheckOnComplete)
	assert.Equal(t, "sequential", cfg.App.PiecePickStrategy)
	assert.Equal(t, "force", cfg.App.Crypto)
}

func TestLoadEmptyPathUsesDefaults(t *testing.T) {
	cfg, err := Load("", Overrides{})
	require.NoError(t, err)
	assert.Equal(t, uint16(50047), cfg.App.P2PPort)
	assert.Equal(t, 100, cfg.App.MaxHTTPParallel)
	assert.NotEmpty(t, cfg.App.DownloadDir)
}

// TestLoadMissingFile: a path was given, so the file has to be there. The
// defaults only apply when no path was given at all.
func TestLoadMissingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "config.toml"), Overrides{})
	require.Error(t, err)
}

func TestLoadUnknownFormat(t *testing.T) {
	_, err := Load(writeConfig(t, "config.yaml", ""), Overrides{})
	require.ErrorContains(t, err, "unknown config format")
}

func TestLoadOverrideP2PPort(t *testing.T) {
	path := writeConfig(t, "config.toml", "[application]\np2p-port = 12345\n")

	cfg, err := Load(path, Overrides{App: AppOverrides{P2PPort: null.New(uint16(999))}})
	require.NoError(t, err)
	assert.Equal(t, uint16(999), cfg.App.P2PPort)
}

// TestLoadUnsetOverrideKeepsFileValue is a regression test: the flag used to be
// copied into the config unconditionally, so the file value never survived.
func TestLoadUnsetOverrideKeepsFileValue(t *testing.T) {
	path := writeConfig(t, "config.toml", "[application]\np2p-port = 12345\n")

	cfg, err := Load(path, Overrides{})
	require.NoError(t, err)
	assert.Equal(t, uint16(12345), cfg.App.P2PPort)
}

// TestLoadRejectsInvalidValues: validation happens once, after every source has
// been applied, so both formats reject the same values.
func TestLoadRejectsInvalidValues(t *testing.T) {
	cases := []struct {
		name    string
		file    string
		content string
	}{
		{"toml crypto", "config.toml", "[application]\ncrypto = \"bogus\"\n"},
		{"lua crypto", "config.lua", `neptune.set("application.crypto", "bogus")`},
		{"toml piece pick strategy", "config.toml", "[application]\npiece-pick-strategy = \"typo\"\n"},
		{"lua piece pick strategy", "config.lua", `neptune.set("application.piece-pick-strategy", "typo")`},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tt.file, tt.content), Overrides{})
			require.ErrorContains(t, err, "invalid config")
		})
	}
}

// TestLoadAcceptsEmptyOptionals: leaving an optional key empty means "use the
// default", which is not a validation error.
func TestLoadAcceptsEmptyOptionals(t *testing.T) {
	cases := []struct {
		name    string
		file    string
		content string
	}{
		{"toml", "config.toml", "[application]\ncrypto = \"\"\npiece-pick-strategy = \"\"\n"},
		{"lua", "config.lua", "neptune.set(\"application.crypto\", \"\")\nneptune.set(\"application.piece-pick-strategy\", \"\")"},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tt.file, tt.content), Overrides{})
			require.NoError(t, err)
		})
	}
}

// TestLoadAcceptsValidValues pins the accepted value sets, which the docs
// promise are the same for both formats.
func TestLoadAcceptsValidValues(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"crypto prefer", "[application]\ncrypto = \"prefer\"\n"},
		{"crypto force", "[application]\ncrypto = \"force\"\n"},
		{"crypto prefer-no-encryption", "[application]\ncrypto = \"prefer-no-encryption\"\n"},
		{"crypto none", "[application]\ncrypto = \"none\"\n"},
		{"piece pick strategy rarest-first", "[application]\npiece-pick-strategy = \"rarest-first\"\n"},
		{"piece pick strategy sequential", "[application]\npiece-pick-strategy = \"sequential\"\n"},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, "config.toml", tt.content), Overrides{})
			require.NoError(t, err)
		})
	}
}

func TestLoadLuaUnknownKeyListsSortedKeys(t *testing.T) {
	script := writeConfig(t, "config.lua", `neptune.set("application.nope", 1)`)

	_, err := Load(script, Overrides{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown config key")
	assert.Contains(t, err.Error(), "application.connection-speed, application.crypto,")
}

func TestDHTConfigKey(t *testing.T) {
	cfg, err := Load("", Overrides{})
	require.NoError(t, err)
	assert.True(t, cfg.App.DHT, "dht must default to enabled")

	tomlCfg, err := Load(writeConfig(t, "config.toml", "[application]\ndht = false\n"), Overrides{})
	require.NoError(t, err)
	assert.False(t, tomlCfg.App.DHT)

	luaCfg, err := Load(writeConfig(t, "config.lua", `neptune.set("application.dht", false)`), Overrides{})
	require.NoError(t, err)
	assert.False(t, luaCfg.App.DHT)
}
