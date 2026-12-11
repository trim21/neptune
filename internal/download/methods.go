// Copyright 2024 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package download

import (
	"maps"
	"path/filepath"
	"slices"

	"neptune/internal/metainfo"
	"neptune/internal/pkg/gslice"
)

// AddTags adds tags to the download and persists.
func (d *Download) AddTags(tags []string) {
	d.s.mu.Lock()
	for _, tag := range tags {
		if !slices.Contains(d.s.tags, tag) {
			d.s.tags = append(d.s.tags, tag)
		}
	}
	d.s.mu.Unlock()
	d.saveResume()
}

// RemoveTag removes a tag from the download and persists.
func (d *Download) RemoveTag(tag string) {
	d.s.mu.Lock()
	d.s.tags = gslice.Remove(d.s.tags, tag)
	d.s.mu.Unlock()
	d.saveResume()
}

// SetComment sets a local comment override and persists. An empty comment clears
// the override so the metainfo comment is used again.
func (d *Download) SetComment(comment string) {
	d.comment.Store(comment)
	d.saveResume()
}

// SetCustom sets a custom key-value pair and persists.
func (d *Download) SetCustom(key, value string) {
	d.s.mu.Lock()
	d.s.custom[key] = value
	d.s.mu.Unlock()
	d.saveResume()
}

// UpdateCustom replaces all custom key-value pairs and persists.
func (d *Download) UpdateCustom(c map[string]string) {
	d.s.mu.Lock()
	maps.Copy(d.s.custom, c)
	d.s.mu.Unlock()
	d.saveResume()
}

// DelCustom removes a custom key and persists.
func (d *Download) DelCustom(key string) {
	d.s.mu.Lock()
	delete(d.s.custom, key)
	d.s.mu.Unlock()
	d.saveResume()
}

// SetDownloadLimit updates the per-torrent download rate limit and persists.
func (d *Download) SetDownloadLimit(limit int64) {
	d.downloadLimiter.Update(limit)
	d.saveResume()
}

// SetUploadLimit updates the per-torrent upload rate limit and persists.
func (d *Download) SetUploadLimit(limit int64) {
	d.uploadLimiter.Update(limit)
	d.saveResume()
}

// SaveResume persists the current download state to the resume file.
func (d *Download) SaveResume() {
	d.saveResume()
}

// Cancel cancels the download context.
func (d *Download) Cancel() {
	d.cancel()
}

// PeerCount returns the number of currently connected peers.
func (d *Download) PeerCount() int { return d.peerList.Size() }

// BackgroundWgWait waits for all background goroutines to finish.
func (d *Download) BackgroundWgWait() {
	d.backgroundWg.Wait()
}

// InfoHashHex returns the torrent info hash as a hex string.
func (d *Download) InfoHashHex() string {
	return d.info.Hash.Hex()
}

// InfoHashBytes returns the torrent info hash as a byte slice.
func (d *Download) InfoHashBytes() []byte {
	return d.info.Hash[:]
}

// TorrentFilePath returns the path to the .torrent file.
func (d *Download) TorrentFilePath() string {
	h := d.info.Hash.Hex()
	return filepath.Join(d.session.TorrentPath, h[:2], h[2:4], h+".torrent")
}

// InfoHash returns the torrent info hash.
func (d *Download) InfoHash() metainfo.Hash {
	return d.info.Hash
}

// BasePath returns the base filesystem path where data is stored.
func (d *Download) BasePath() string {
	d.s.mu.RLock()
	defer d.s.mu.RUnlock()
	return d.s.basePath
}

// DataFiles returns file paths relative to BasePath for cleanup operations.
func (d *Download) DataFiles() []string {
	result := make([]string, len(d.info.Files))
	for i, f := range d.info.Files {
		result[i] = f.Path
	}
	return result
}

// SetPiecePickStrategy updates the per-download piece pick strategy
// and persists the change to the resume file.
func (d *Download) SetPiecePickStrategy(s PiecePickStrategy) {
	d.piecePickStrategy.Store(uint32(s))
	d.saveResume()
}

// GetPiecePickStrategy returns the current per-download piece pick strategy.
func (d *Download) GetPiecePickStrategy() PiecePickStrategy {
	return PiecePickStrategy(d.piecePickStrategy.Load())
}
