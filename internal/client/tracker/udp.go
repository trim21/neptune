// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package tracker

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math/rand/v2"
	"net"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/trim21/errgo"
)

const (
	udpProtocolID     uint64 = 0x41727101980
	udpActionConnect  uint32 = 0
	udpActionAnnounce uint32 = 1
	udpActionScrape   uint32 = 2
	udpActionError    uint32 = 3

	udpConnectionTTL = 60 * time.Second
	udpInitialWait   = 15 * time.Second
)

type udpClient struct {
	entries map[string]*udpEntry
	mu      sync.Mutex
}

// udpEntry caches one UDP socket and its BEP 15 connection_id for a remote
// host:port. mu serializes requests on the socket so one request never consumes
// and discards another request's response.
type udpEntry struct {
	expiresAt time.Time
	conn      net.Conn
	mu        sync.Mutex
	connID    uint64
}

// newUDPClient creates a connection cache that closes all cached sockets once
// ctx is cancelled. Sockets are also closed lazily when their TTL expires or a
// request fails, so no background reaper goroutine is needed.
func newUDPClient(ctx context.Context) *udpClient {
	c := &udpClient{entries: make(map[string]*udpEntry)}
	context.AfterFunc(ctx, c.closeAll)
	return c
}

func (c *udpClient) closeAll() {
	c.mu.Lock()
	entries := make([]*udpEntry, 0, len(c.entries))
	for _, e := range c.entries {
		entries = append(entries, e)
	}
	c.entries = make(map[string]*udpEntry)
	c.mu.Unlock()

	for _, e := range entries {
		e.mu.Lock()
		e.reset()
		e.mu.Unlock()
	}
}

func (e *udpEntry) reset() {
	if e.conn != nil {
		_ = e.conn.Close()
		e.conn = nil
	}
	e.connID = 0
	e.expiresAt = time.Time{}
}

func (c *udpClient) entryFor(remote string) *udpEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[remote]; ok {
		return e
	}
	e := &udpEntry{}
	c.entries[remote] = e
	return e
}

// do runs one BEP 15 exchange with a fresh transaction_id. The socket and
// connection_id are reused across calls to the same remote until the 60s TTL
// expires. Network/protocol failures invalidate the cached connection_id and
// socket and return the error without silently retrying the whole exchange.
func (c *udpClient) do(
	ctx context.Context,
	remote string,
	action uint32,
	payloadLen int,
	fillPayload func(pkt []byte),
	expectedAction uint32,
	minRespLen int,
) ([]byte, error) {
	entry := c.entryFor(remote)
	entry.mu.Lock()
	defer entry.mu.Unlock()

	if entry.conn == nil || !time.Now().Before(entry.expiresAt) {
		entry.reset()
		conn, err := (&net.Dialer{}).DialContext(ctx, "udp", remote)
		if err != nil {
			return nil, errgo.Wrap(err, "udp dial tracker")
		}
		connID, err := udpConnect(ctx, conn)
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		entry.conn = conn
		entry.connID = connID
		entry.expiresAt = time.Now().Add(udpConnectionTTL)
	}

	txnID := rand.Uint32()
	pkt := make([]byte, 16+payloadLen)
	binary.BigEndian.PutUint64(pkt[0:8], entry.connID)
	binary.BigEndian.PutUint32(pkt[8:12], action)
	binary.BigEndian.PutUint32(pkt[12:16], txnID)
	fillPayload(pkt[16:])

	data, err := udpRoundTrip(ctx, entry.conn, pkt, txnID, expectedAction, minRespLen)
	if err != nil {
		if _, ok := errors.AsType[*udpTrackerError](err); !ok {
			entry.reset()
		}
		return nil, err
	}
	return data, nil
}

func udpConnect(ctx context.Context, conn net.Conn) (uint64, error) {
	txnID := rand.Uint32()
	pkt := make([]byte, 16)
	binary.BigEndian.PutUint64(pkt[0:8], udpProtocolID)
	binary.BigEndian.PutUint32(pkt[8:12], udpActionConnect)
	binary.BigEndian.PutUint32(pkt[12:16], txnID)

	data, err := udpRoundTrip(ctx, conn, pkt, txnID, udpActionConnect, 16)
	if err != nil {
		return 0, errgo.Wrap(err, "udp connect")
	}
	return binary.BigEndian.Uint64(data[8:16]), nil
}

type udpTrackerError struct {
	msg string
}

func (e *udpTrackerError) Error() string {
	return "udp tracker error: " + e.msg
}

// udpRoundTrip writes req and reads until a matching transaction_id response
// arrives, retransmitting on read timeout with 15s -> 30s -> 60s backoff. Every
// socket deadline is bounded by ctx's deadline and ctx cancellation closes conn
// via context.AfterFunc so Read unblocks immediately without goroutine leaks.
func udpRoundTrip(ctx context.Context, conn net.Conn, req []byte, txnID uint32, expectedAction uint32, minLen int) ([]byte, error) {
	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()

	buf := make([]byte, 65535)
	wait := udpInitialWait

	for {
		if err := ctx.Err(); err != nil {
			return nil, errgo.Wrap(err, "udp request cancelled")
		}
		if ctxDeadline, ok := ctx.Deadline(); ok && time.Now().After(ctxDeadline) {
			return nil, errgo.Wrap(context.DeadlineExceeded, "udp request timeout")
		}

		deadline := time.Now().Add(wait)
		if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
			deadline = ctxDeadline
		}
		if err := conn.SetDeadline(deadline); err != nil {
			return nil, errgo.Wrap(err, "udp set deadline")
		}
		if _, err := conn.Write(req); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, errgo.Wrap(ctxErr, "udp request cancelled")
			}
			return nil, errgo.Wrap(err, "udp write")
		}

		timedOut := false
		for !timedOut {
			n, err := conn.Read(buf)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, errgo.Wrap(ctxErr, "udp request cancelled")
				}
				if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
					timedOut = true
					continue
				}
				return nil, errgo.Wrap(err, "udp read")
			}

			if n < 8 {
				return nil, errors.New("udp response header too short")
			}
			action := binary.BigEndian.Uint32(buf[0:4])
			respTxn := binary.BigEndian.Uint32(buf[4:8])
			if respTxn != txnID {
				// Stray or mismatched transaction: keep waiting for ours.
				continue
			}
			if action == udpActionError {
				return nil, &udpTrackerError{msg: string(buf[8:n])}
			}
			if action != expectedAction {
				return nil, fmt.Errorf("unexpected udp response action %d (want %d)", action, expectedAction)
			}
			if n < minLen {
				return nil, fmt.Errorf("udp response too short for action %d: got %d bytes, want >= %d", action, n, minLen)
			}
			return buf[:n], nil
		}

		wait *= 2
	}
}

func udpAnnounceEvent(event AnnounceEvent) uint32 {
	switch event {
	case EventCompleted:
		return 1
	case EventStarted:
		return 2
	case EventStopped:
		return 3
	default:
		return 0
	}
}

func udpTrackerKey(key string) uint32 {
	digits := key != ""
	for _, r := range key {
		if r < '0' || r > '9' {
			digits = false
			break
		}
	}
	if digits {
		if v, err := strconv.ParseUint(key, 10, 32); err == nil {
			return uint32(v)
		}
	}
	return crc32.ChecksumIEEE([]byte(key))
}

func (t *Trackers) announceUDP(acquireCtx context.Context, u *url.URL, event AnnounceEvent, timeout time.Duration) AnnounceResponse {
	if t.trackerSem != nil {
		if err := t.trackerSem.Acquire(acquireCtx, 1); err != nil {
			return AnnounceResponse{Err: err}
		}
		defer t.trackerSem.Release(1)
	}

	infoHash := []byte(t.infoHash)
	peerID := []byte(t.peerID)
	if len(infoHash) != 20 || len(peerID) != 20 {
		return AnnounceResponse{Err: fmt.Errorf("udp announce requires 20-byte info_hash and peer_id, got %d and %d", len(infoHash), len(peerID))}
	}

	ctx, cancel := context.WithTimeout(acquireCtx, timeout)
	defer cancel()

	var uploaded int64
	if t.uploaded != nil {
		uploaded = t.uploaded.Load() - t.uploadedStart.Load()
	}
	downloaded := t.Downloaded()
	left := t.Left()
	numWant := t.numWant
	if numWant <= 0 {
		numWant = -1
	}

	data, err := t.udp.do(ctx, u.Host, udpActionAnnounce, 82, func(b []byte) {
		copy(b[0:20], infoHash)
		copy(b[20:40], peerID)
		binary.BigEndian.PutUint64(b[40:48], uint64(max(downloaded, 0)))
		binary.BigEndian.PutUint64(b[48:56], uint64(max(left, 0)))
		binary.BigEndian.PutUint64(b[56:64], uint64(max(uploaded, 0)))
		binary.BigEndian.PutUint32(b[64:68], udpAnnounceEvent(event))
		// b[68:72] ip = 0
		binary.BigEndian.PutUint32(b[72:76], udpTrackerKey(t.Key))
		binary.BigEndian.PutUint32(b[76:80], uint32(numWant))
		binary.BigEndian.PutUint16(b[80:82], t.port)
	}, udpActionAnnounce, 20)
	if err != nil {
		return AnnounceResponse{Err: err}
	}

	interval := binary.BigEndian.Uint32(data[8:12])
	leechers := binary.BigEndian.Uint32(data[12:16])
	seeders := binary.BigEndian.Uint32(data[16:20])

	result := AnnounceResponse{
		Interval:      time.Duration(interval) * time.Second,
		Seeders:       int(seeders),
		Leechers:      int(leechers),
		LeechersKnown: true,
	}
	// Only parse complete 6-byte compact peers; an odd tail never overruns.
	for i := 20; i+6 <= len(data); i += 6 {
		result.Peers = append(result.Peers, ParseCompact4(data[i:i+6]))
	}
	return result
}
