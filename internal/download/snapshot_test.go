// Copyright 2025 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

//go:build !release

package download

import (
	"testing"

	"github.com/stretchr/testify/require"

	"neptune/internal/piece_store"
	"neptune/internal/pkg/bm"
)

// Callers serialize Info outside d.s.mu while RPCs mutate the metadata, so the
// returned custom map and tags slice must not alias d.s state.
func TestInfoReturnsDetachedMetadata(t *testing.T) {
	d := newTestDownload(t, 2, 4, piece_store.NewMemStore)
	seedMetadata(d, "old", []string{"alpha", "beta"})

	info := d.Info(nil)

	d.SetCustom("key", "new")
	d.RemoveTag("alpha")

	require.Equal(t, "old", info.Custom["key"])
	require.Equal(t, []string{"alpha", "beta"}, info.Tags)
}

func TestResumeRecordReturnsDetachedMetadata(t *testing.T) {
	d := newTestDownload(t, 2, 4, piece_store.NewMemStore)
	seedMetadata(d, "old", []string{"alpha", "beta"})

	r := d.resumeRecord()

	d.SetCustom("key", "new")
	d.RemoveTag("alpha")

	require.Equal(t, "old", r.Custom["key"])
	require.Equal(t, []string{"alpha", "beta"}, r.Tags)
}

func TestInfoCommentFallsBackToMetainfo(t *testing.T) {
	d := newTestDownload(t, 2, 4, piece_store.NewMemStore)
	d.info.Comment = "original"

	require.Equal(t, "original", d.Info(nil).Comment)

	d.SetComment("local")
	require.Equal(t, "local", d.Info(nil).Comment)

	d.SetComment("")
	require.Equal(t, "original", d.Info(nil).Comment)
}

func TestResumeRecordIncludesComment(t *testing.T) {
	d := newTestDownload(t, 2, 4, piece_store.NewMemStore)
	seedMetadata(d, "old", nil)

	d.SetComment("local")

	require.Equal(t, "local", d.resumeRecord().Comment)
}

func seedMetadata(d *Download, custom string, tags []string) {
	d.s.mu.Lock()
	d.s.custom = map[string]string{"key": custom}
	d.s.tags = tags
	d.s.mu.Unlock()
	d.selectedFilesSet = bm.New(uint32(len(d.info.Files)))
	d.selectedFilesSet.Fill()
}
