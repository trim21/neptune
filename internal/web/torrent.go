// Copyright 2024 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package web

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/docker/go-units"
	"github.com/dustin/go-humanize"
	"github.com/swaggest/usecase"
	"github.com/trim21/errgo"

	"neptune/internal/client"
	"neptune/internal/meta"
	"neptune/internal/metainfo"
	"neptune/internal/web/jsonrpc"
)

type AddTorrentRequest struct {
	TorrentFile   []byte            `description:"base64 encoded torrent file content"                                              json:"torrent_file"    required:"true" validate:"required"`
	DownloadDir   string            `description:"base download dir"                                                                json:"download_dir"`
	Tags          []string          `json:"tags"`
	Custom        map[string]string `json:"custom"`
	SelectedFiles []int             `description:"indices of files to download, empty means all"                                    json:"selected_files"` // if nil, all files are selected.
	IsBaseDir     bool              `description:"if true, will not append torrent name to download_dir"                            json:"is_base_dir"`
	SkipHashCheck bool              `description:"if true, skip piece hash check and only verify file sizes match torrent metadata" json:"skip_hash_check"`
}

type AddTorrentResponse struct {
	InfoHash string `description:"torrent file hash" json:"info_hash" required:"true"`
}

func addTorrent(h *jsonrpc.Handler, c *client.Client) {
	u := usecase.NewInteractor(
		func(ctx context.Context, req *AddTorrentRequest, res *AddTorrentResponse) error {
			m, err := metainfo.Load(req.TorrentFile)
			if err != nil {
				return CodeError(2, errgo.Wrap(err, "failed to parse torrent file"))
			}

			info, err := meta.FromTorrent(*m)
			if err != nil {
				return CodeError(2, errgo.Wrap(err, "failed to parse torrent info"))
			}

			if info.PieceLength > 256*units.MiB {
				return CodeError(4,
					fmt.Errorf("piece length %s too big, only allow <= 256 MiB",
						humanize.IBytes(uint64(info.PieceLength))))
			}

			var downloadDir = req.DownloadDir

			if downloadDir == "" {
				downloadDir = c.Config().App.DownloadDir
			} else {
				if !req.IsBaseDir {
					downloadDir = filepath.Join(req.DownloadDir, meta.SafePathComponent(info.Name))
				}
			}

			if req.Tags == nil {
				req.Tags = []string{}
			}

			if req.SelectedFiles == nil {
				req.SelectedFiles = make([]int, len(info.Files))
				for i := range info.Files {
					req.SelectedFiles[i] = i
				}
			}

			err = c.AddTorrent(req.TorrentFile, m, info, downloadDir, req.Tags, req.Custom, req.SelectedFiles, req.SkipHashCheck)
			if err != nil {
				return CodeError(5, errgo.Wrap(err, "failed to add torrent to download"))
			}

			res.InfoHash = info.Hash.Hex()

			return nil
		},
	)
	u.SetName("torrent.add")
	h.Add(u)
}

type GetTorrentRequest struct {
	InfoHash string `description:"torrent file hash" json:"info_hash" required:"true"`
}

type GetTorrentResponse struct {
	Name    string            `json:"name"    required:"true"`
	Comment string            `json:"comment"`
	Custom  map[string]string `json:"custom"`
	Tags    []string          `json:"tags"`
}

func getTorrent(h *jsonrpc.Handler, c *client.Client) {
	u := usecase.NewInteractor(
		func(ctx context.Context, req *GetTorrentRequest, res *GetTorrentResponse) error {
			r, err := hex.DecodeString(req.InfoHash)
			if err != nil || len(r) != 20 {
				return CodeError(1, errgo.Wrap(err, "invalid info_hash"))
			}

			info, err := c.GetTorrent(metainfo.Hash(r))

			if err != nil {
				return CodeError(2, errgo.Wrap(err, "failed to get download"))
			}

			res.Name = info.Name
			res.Comment = info.Comment

			if info.Tags == nil {
				res.Tags = []string{}
			} else {
				res.Tags = info.Tags
			}

			if info.Custom == nil {
				res.Custom = make(map[string]string)
			} else {
				res.Custom = info.Custom
			}

			return nil
		},
	)

	u.SetName("torrent.get")
	h.Add(u)
}

type MoveTorrentRequest struct {
	InfoHash       string `description:"torrent file hash" json:"info_hash"        required:"true" validate:"required"`
	TargetBasePath string `description:"target base path"  json:"target_base_path" required:"true" validate:"required"`
}

type MoveTorrentResponse struct {
}

func MoveTorrent(h *jsonrpc.Handler, c *client.Client) {
	u := usecase.NewInteractor(
		func(ctx context.Context, req *MoveTorrentRequest, res *MoveTorrentResponse) error {
			if len(req.InfoHash) != sha1.Size*2 {
				return errInvalidInfoHash
			}

			raw, err := hex.DecodeString(req.InfoHash)
			if err != nil {
				return errInvalidInfoHash
			}

			if err := c.ScheduleMove(metainfo.Hash(raw), req.TargetBasePath); err != nil {
				return CodeError(2, errgo.Wrap(err, "failed to schedule move"))
			}

			return nil
		},
	)

	u.SetName("torrent.move")
	h.Add(u)
}

type listTorrentRequest struct {
	Keys []string `description:"custom keys to return, empty means all" json:"keys"`
}

type listTorrentResponse struct {
	client.TorrentList
}

func listTorrent(h *jsonrpc.Handler, c *client.Client) {
	u := usecase.NewInteractor(
		func(ctx context.Context, req *listTorrentRequest, res *listTorrentResponse) error {
			res.TorrentList = c.GetTorrentList(req.Keys)
			return nil
		},
	)
	u.SetName("torrent.list")
	h.Add(u)
}

type getTransferSummaryRequest struct {
}

type getTransferSummaryResponse struct {
	client.TransferSummary
}

func getTransferSummary(h *jsonrpc.Handler, c *client.Client) {
	u := usecase.NewInteractor(
		func(ctx context.Context, req *getTransferSummaryRequest, res *getTransferSummaryResponse) error {
			res.TransferSummary = c.GetTransferSummary()
			return nil
		},
	)
	u.SetName("transfer_summary")
	h.Add(u)
}

var errInvalidInfoHash = errors.New("invalid info hash")

type listTorrentFilesRequest struct {
	InfoHash string `description:"torrent file hash" json:"info_hash" required:"true"`
}

type listTorrentFilesResponse struct {
	Files []client.TorrentFile `json:"files"`
}

func listTorrentFiles(h *jsonrpc.Handler, c *client.Client) {
	u := usecase.NewInteractor(
		func(ctx context.Context, req *listTorrentFilesRequest, res *listTorrentFilesResponse) error {
			if len(req.InfoHash) != sha1.Size*2 {
				return errInvalidInfoHash
			}

			h, err := hex.DecodeString(req.InfoHash)
			if err != nil {
				return errInvalidInfoHash
			}

			res.Files = c.GetTorrentFiles(metainfo.Hash(h))

			return nil
		},
	)
	u.SetName("torrent.files")
	h.Add(u)
}

type listTorrentPeersRequest struct {
	InfoHash string `description:"torrent file hash" json:"info_hash" required:"true"`
}

type listTorrentPeersResponse struct {
	Peers []client.APIPeers `json:"peers"`
}

func listTorrentPeers(h *jsonrpc.Handler, c *client.Client) {
	u := usecase.NewInteractor(
		func(ctx context.Context, req *listTorrentPeersRequest, res *listTorrentPeersResponse) error {
			if len(req.InfoHash) != sha1.Size*2 {
				return errInvalidInfoHash
			}

			h, err := hex.DecodeString(req.InfoHash)
			if err != nil {
				return errInvalidInfoHash
			}

			res.Peers = c.GetTorrentPeers(metainfo.Hash(h))

			return nil
		},
	)
	u.SetName("torrent.peers")
	h.Add(u)
}

type listTorrentTrackersRequest struct {
	InfoHash string `description:"torrent file hash" json:"info_hash" required:"true"`
}

type listTorrentTrackersResponse struct {
	Trackers []client.APITrackers `json:"trackers"`
}

func listTorrentTrackers(h *jsonrpc.Handler, c *client.Client) {
	u := usecase.NewInteractor(
		func(ctx context.Context, req *listTorrentTrackersRequest, res *listTorrentTrackersResponse) error {
			if len(req.InfoHash) != sha1.Size*2 {
				return errInvalidInfoHash
			}

			h, err := hex.DecodeString(req.InfoHash)
			if err != nil {
				return errInvalidInfoHash
			}

			res.Trackers = c.GetTorrentTrackers(metainfo.Hash(h))

			return nil
		},
	)
	u.SetName("torrent.trackers")
	h.Add(u)
}
