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

// torrent.set_comment

type setCommentRequest struct {
	InfoHash string `description:"torrent file hash"                        json:"info_hash" required:"true"`
	Comment  string `description:"local comment; empty clears the override" json:"comment"   required:"true"`
}

type setCommentResponse struct{}

func setComment(h *jsonrpc.Handler, c *client.Client) {
	u := usecase.NewInteractor(
		func(ctx context.Context, req *setCommentRequest, res *setCommentResponse) error {
			infoHash, err := checkInfoHash(req.InfoHash)
			if err != nil {
				return err
			}

			err = c.SetComment(infoHash, req.Comment)
			if err != nil {
				return CodeError(1, errgo.Wrap(err, "failed to set comment"))
			}
			return nil
		},
	)
	u.SetName("torrent.set_comment")
	h.Add(u)
}
