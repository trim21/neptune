// Copyright 2024 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package client

import (
	"fmt"

	"neptune/internal/metainfo"
)

func (c *Client) SetFilePriority(h metainfo.Hash, fileIDs []int, priority int) error {
	c.m.RLock()
	d, ok := c.downloadMap[h]
	c.m.RUnlock()
	if !ok {
		return fmt.Errorf("torrent %s not exists", h)
	}
	if err := d.SetFilePriority(fileIDs, priority); err != nil {
		return err
	}

	// File priority changes can complete a download or move a seeding torrent
	// back into downloading: rebalance download slots immediately.
	if c.session.DownloadSlots.Load() > 0 {
		c.triggerQueueRebalance()
	}
	return nil
}
