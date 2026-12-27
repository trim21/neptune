// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package tracker

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/trim21/errgo"
	"github.com/trim21/go-bencode"
)

// ScrapeResult holds one tracker's scrape result for a single torrent.
// A per-tracker failure is reported in Error instead of failing the whole call.
type ScrapeResult struct {
	Downloaded *int64 `json:"downloaded,omitempty"`
	URL        string `json:"url"`
	Error      string `json:"error,omitempty"`
	Complete   int64  `json:"complete"`
	Incomplete int64  `json:"incomplete"`
}

// Scrape queries all configured trackers (in tier order) in parallel. Results
// follow the same tracker order as List.
func (t *Trackers) Scrape(ctx context.Context) []ScrapeResult {
	infos := t.List()
	results := make([]ScrapeResult, len(infos))

	var wg sync.WaitGroup
	for i, info := range infos {
		wg.Add(1)
		go func(i int, rawURL string) {
			defer wg.Done()
			results[i] = t.scrapeOne(ctx, rawURL)
		}(i, info.URL)
	}
	wg.Wait()
	return results
}

func (t *Trackers) scrapeOne(ctx context.Context, rawURL string) ScrapeResult {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ScrapeResult{URL: rawURL, Error: fmt.Sprintf("invalid tracker url: %v", err)}
	}

	switch u.Scheme {
	case "http", "https":
		return t.scrapeHTTP(ctx, rawURL, u)
	case "udp":
		return t.scrapeUDP(ctx, rawURL, u)
	default:
		return ScrapeResult{URL: rawURL, Error: fmt.Sprintf("tracker scheme %q does not support scrape", u.Scheme)}
	}
}

type scrapeFileStats struct {
	Complete   *int64 `bencode:"complete"`
	Incomplete *int64 `bencode:"incomplete"`
	Downloaded *int64 `bencode:"downloaded"`
}

type scrapeBencodeResponse struct {
	Files         map[string]scrapeFileStats `bencode:"files"`
	FailureReason string                     `bencode:"failure reason"`
}

func (t *Trackers) scrapeHTTP(ctx context.Context, rawURL string, u *url.URL) ScrapeResult {
	res := ScrapeResult{URL: rawURL}
	if !strings.HasSuffix(u.Path, "/announce") {
		res.Error = "tracker URL does not end with /announce, scrape not supported"
		return res
	}

	u.Path = strings.TrimSuffix(u.Path, "/announce") + "/scrape"
	u.RawPath = ""

	if t.trackerSem != nil {
		if err := t.trackerSem.Acquire(ctx, 1); err != nil {
			res.Error = err.Error()
			return res
		}
		defer t.trackerSem.Release(1)
	}

	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	resp, err := t.http.R().
		SetContext(reqCtx).
		SetQueryParam("info_hash", t.infoHash).
		Get(u.String())
	if err != nil {
		res.Error = errgo.Wrap(err, "http scrape request failed").Error()
		return res
	}

	var sr scrapeBencodeResponse
	if err := bencode.UnmarshalRelaxed(resp.Body(), &sr); err != nil {
		res.Error = errgo.Wrap(err, "failed to parse tracker scrape response").Error()
		return res
	}
	if sr.FailureReason != "" {
		res.Error = sr.FailureReason
		return res
	}

	entry, ok := sr.Files[t.infoHash]
	if !ok {
		res.Error = "tracker scrape response missing info_hash"
		return res
	}
	if entry.Complete != nil {
		res.Complete = *entry.Complete
	}
	if entry.Incomplete != nil {
		res.Incomplete = *entry.Incomplete
	}
	res.Downloaded = entry.Downloaded
	return res
}

func (t *Trackers) scrapeUDP(ctx context.Context, rawURL string, u *url.URL) ScrapeResult {
	res := ScrapeResult{URL: rawURL}
	infoHash := []byte(t.infoHash)
	if len(infoHash) != 20 {
		res.Error = fmt.Sprintf("udp scrape requires 20-byte info_hash, got %d", len(infoHash))
		return res
	}

	if t.trackerSem != nil {
		if err := t.trackerSem.Acquire(ctx, 1); err != nil {
			res.Error = err.Error()
			return res
		}
		defer t.trackerSem.Release(1)
	}

	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	data, err := t.udp.do(reqCtx, u.Host, udpActionScrape, 20, func(b []byte) {
		copy(b[0:20], infoHash)
	}, udpActionScrape, 20)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	if (len(data)-8)%12 != 0 {
		res.Error = fmt.Errorf("invalid udp scrape response length %d", len(data)).Error()
		return res
	}

	// BEP 15 scrape record: seeders, completed, leechers.
	res.Complete = int64(binary.BigEndian.Uint32(data[8:12]))
	downloaded := int64(binary.BigEndian.Uint32(data[12:16]))
	res.Downloaded = &downloaded
	res.Incomplete = int64(binary.BigEndian.Uint32(data[16:20]))
	return res
}
