// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package web

import (
	"context"

	"github.com/swaggest/usecase"
	"github.com/trim21/errgo"

	"neptune/internal/client"
	"neptune/internal/client/tracker"
	"neptune/internal/web/jsonrpc"
)

// torrent.scrape

type scrapeTorrentRequest struct {
	InfoHash string `description:"torrent file hash" json:"info_hash" required:"true"`
}

type scrapeTorrentResponse struct {
	Trackers []tracker.ScrapeResult `json:"trackers"`
}

func scrapeTorrent(h *jsonrpc.Handler, c *client.Client) {
	u := usecase.NewInteractor(
		func(ctx context.Context, req *scrapeTorrentRequest, res *scrapeTorrentResponse) error {
			ih, err := checkInfoHash(req.InfoHash)
			if err != nil {
				return err
			}

			results, err := c.ScrapeTrackers(ctx, ih)
			if err != nil {
				return CodeError(2, errgo.Wrap(err, "failed to scrape trackers"))
			}

			res.Trackers = results
			return nil
		},
	)
	u.SetName("torrent.scrape")
	h.Add(u)
}
