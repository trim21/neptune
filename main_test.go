// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

//go:build (windows && (amd64 || arm64)) || (darwin && (amd64 || arm64)) || (linux && (amd64 || arm64))

package main

import (
	"bytes"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestRootCmd(t *testing.T, args ...string) (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)

	root := newRootCmd()
	out := &bytes.Buffer{}
	errBuf := &bytes.Buffer{}
	root.SetOut(out)
	root.SetErr(errBuf)
	root.SetArgs(args)
	return root, out, errBuf
}

func TestRootHelp(t *testing.T) {
	root, out, _ := newTestRootCmd(t, "--help")
	require.NoError(t, root.Execute())

	s := out.String()
	assert.Contains(t, s, "daemon")
	assert.Contains(t, s, "seed")
	assert.NotContains(t, s, "skip-hash-check")
}

func TestDaemonSubcommandHelp(t *testing.T) {
	root, out, _ := newTestRootCmd(t, "daemon", "--help")
	require.NoError(t, root.Execute())

	s := out.String()
	assert.Contains(t, s, "neptune daemon [flags]")
	assert.Contains(t, s, "--p2p-port")
	assert.NotContains(t, s, "--version")
	assert.NotContains(t, s, "skip-hash-check")
}

func TestSeedHelp(t *testing.T) {
	root, out, _ := newTestRootCmd(t, "seed", "--help")
	require.NoError(t, root.Execute())

	s := out.String()
	assert.Contains(t, s, "neptune seed <torrent-file> <data-path>")
	assert.Contains(t, s, "--skip-hash-check")
	assert.Contains(t, s, "--p2p-port")
	assert.NotContains(t, s, "--version")
}

func TestUnknownCommandRejected(t *testing.T) {
	root, _, _ := newTestRootCmd(t, "unknown-sub")
	err := root.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown command")
}

func TestSubcommandArgsValidated(t *testing.T) {
	for _, args := range [][]string{
		{"seed", "only-one-arg"},
		{"seed", "a", "b", "c"},
		{"daemon", "extra"},
	} {
		root, _, _ := newTestRootCmd(t, args...)
		require.Error(t, root.Execute(), "args: %v", args)
	}
}

func TestVersionFlags(t *testing.T) {
	for _, args := range [][]string{{"-v"}, {"--version"}} {
		root, _, errBuf := newTestRootCmd(t, args...)
		require.NoError(t, root.Execute())
		assert.Contains(t, errBuf.String(), "version:")
	}
}

func TestPersistentFlagsBoundToViper(t *testing.T) {
	t.Run("explicit p2p-port after subcommand is visible to viper", func(t *testing.T) {
		root, _, _ := newTestRootCmd(t, "seed", "--p2p-port", "12345", "--skip-hash-check", "--help")
		require.NoError(t, root.Execute())

		assert.True(t, viper.IsSet("p2p-port"))
		assert.Equal(t, uint16(12345), viper.GetUint16("p2p-port"))
		assert.False(t, viper.IsSet("skip-hash-check"), "seed-only flags must not pollute global viper")
	})

	t.Run("p2p-port before subcommand is visible to viper", func(t *testing.T) {
		root, _, _ := newTestRootCmd(t, "--p2p-port", "23456", "seed", "--help")
		require.NoError(t, root.Execute())

		assert.True(t, viper.IsSet("p2p-port"))
		assert.Equal(t, uint16(23456), viper.GetUint16("p2p-port"))
	})

	t.Run("omitted p2p-port does not mark viper IsSet", func(t *testing.T) {
		root, _, _ := newTestRootCmd(t, "--help")
		require.NoError(t, root.Execute())

		assert.False(t, viper.IsSet("p2p-port"))
	})
}
