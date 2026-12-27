// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package tracker

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/stretchr/testify/require"
	atom "go.uber.org/atomic"
)

func startUDPTestServer(t *testing.T, handle func(req []byte, reply func([]byte))) string {
	t.Helper()

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 65535)
		for {
			n, raddr, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			pkt := bytes.Clone(buf[:n])
			handle(pkt, func(resp []byte) {
				_, _ = conn.WriteToUDP(resp, raddr)
			})
		}
	}()

	t.Cleanup(func() {
		_ = conn.Close()
		<-done
	})
	return conn.LocalAddr().String()
}

func udpReqTxn(req []byte) uint32 {
	return binary.BigEndian.Uint32(req[12:16])
}

func udpTestHeader(action, txn uint32, size int) []byte {
	b := make([]byte, size)
	binary.BigEndian.PutUint32(b[0:4], action)
	binary.BigEndian.PutUint32(b[4:8], txn)
	return b
}

func udpConnectReply(req []byte, connID uint64) []byte {
	b := udpTestHeader(udpActionConnect, udpReqTxn(req), 16)
	binary.BigEndian.PutUint64(b[8:16], connID)
	return b
}

func udpAnnounceReply(req []byte, interval, leechers, seeders uint32, peers []byte) []byte {
	b := udpTestHeader(udpActionAnnounce, udpReqTxn(req), 20+len(peers))
	binary.BigEndian.PutUint32(b[8:12], interval)
	binary.BigEndian.PutUint32(b[12:16], leechers)
	binary.BigEndian.PutUint32(b[16:20], seeders)
	copy(b[20:], peers)
	return b
}

func newUDPTestTrackers(ctx context.Context, infoHash, peerID string) *Trackers {
	return New(ctx, Config{
		HTTP:       resty.New(),
		Uploaded:   atom.NewInt64(12345),
		Downloaded: atom.NewInt64(67890),
		TotalSize:  100000,
		InfoHash:   infoHash,
		PeerID:     peerID,
		Key:        "non-numeric-key",
		Port:       51413,
		NumWant:    0,
	})
}

func TestUDPAnnounceConnectAndReuse(t *testing.T) {
	const infoHash = "0123456789abcdefghij"
	const peerID = "-NP0001-1234567890ab"

	peers := []byte{
		10, 0, 0, 1, 0x1A, 0xE1,
		192, 168, 0, 2, 0x1F, 0x90,
	}
	var connectCount atomic.Int32
	var announceCount atomic.Int32

	addr := startUDPTestServer(t, func(req []byte, reply func([]byte)) {
		action := binary.BigEndian.Uint32(req[8:12])
		switch action {
		case udpActionConnect:
			connectCount.Add(1)
			binary.BigEndian.PutUint64(req[0:8], udpProtocolID)
			reply(udpConnectReply(req, 0x1122334455667788))
		case udpActionAnnounce:
			announceCount.Add(1)
			reply(udpAnnounceReply(req, 1800, 7, 42, peers))
		}
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	trackers := newUDPTestTrackers(ctx, infoHash, peerID)
	udpURL := "udp://" + addr + "/announce"

	for range 2 {
		res := trackers.announceWithContext(ctx, udpURL, "", EventStarted, 2*time.Second)
		require.NoError(t, res.Err)
		require.Equal(t, 1800*time.Second, res.Interval)
		require.Equal(t, 42, res.Seeders)
		require.Equal(t, 7, res.Leechers)
		require.True(t, res.LeechersKnown)
		require.Len(t, res.Peers, 2)
		require.Equal(t, uint16(6881), res.Peers[0].Port())
		require.Equal(t, uint16(8080), res.Peers[1].Port())
	}

	require.Equal(t, int32(1), connectCount.Load(), "connection_id and socket must be reused")
	require.Equal(t, int32(2), announceCount.Load())
}

func TestUDPAnnounceBinaryFieldsEncoding(t *testing.T) {
	infoHashBytes := []byte{0x00, 0xff, 0xde, 0xad, 0xbe, 0xef, 0x80, 0x7f, 0x01, 0x09, 0x1a, 0x2b, 0x3c, 0x4d, 0x5e, 0x6f, 0x70, 0x81, 0x92, 0xa3}
	peerIDBytes := []byte("-qB0001-ABCDEFGHIJKL")
	require.Len(t, infoHashBytes, 20)
	require.Len(t, peerIDBytes, 20)

	announcePkts := make(chan []byte, 8)
	addr := startUDPTestServer(t, func(req []byte, reply func([]byte)) {
		switch binary.BigEndian.Uint32(req[8:12]) {
		case udpActionConnect:
			if len(req) < 16 || binary.BigEndian.Uint64(req[0:8]) != udpProtocolID {
				reply(udpTestHeader(udpActionError, udpReqTxn(req), 8))
				return
			}
			reply(udpConnectReply(req, 987654321))
		case udpActionAnnounce:
			announcePkts <- req
			reply(udpAnnounceReply(req, 60, 0, 0, nil))
		}
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	trackers := newUDPTestTrackers(ctx, string(infoHashBytes), string(peerIDBytes))
	trackers.numWant = 0
	udpURL := "udp://" + addr + "/announce"

	events := []struct {
		event AnnounceEvent
		want  uint32
	}{
		{"", 0},
		{EventCompleted, 1},
		{EventStarted, 2},
		{EventStopped, 3},
	}
	for _, tc := range events {
		res := trackers.announceWithContext(ctx, udpURL, "", tc.event, 2*time.Second)
		require.NoError(t, res.Err)
	}

	for i := range events {
		var pkt []byte
		select {
		case pkt = <-announcePkts:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for announce packet")
		}
		require.Len(t, pkt, 98)
		require.Equal(t, udpActionAnnounce, binary.BigEndian.Uint32(pkt[8:12]))
		require.Equal(t, infoHashBytes, pkt[16:36])
		require.Equal(t, peerIDBytes, pkt[36:56])
		require.Equal(t, uint64(67890), binary.BigEndian.Uint64(pkt[56:64]))
		require.Equal(t, uint64(100000), binary.BigEndian.Uint64(pkt[64:72]))
		require.Equal(t, uint64(12345), binary.BigEndian.Uint64(pkt[72:80]))
		require.Equal(t, events[i].want, binary.BigEndian.Uint32(pkt[80:84]))
		require.Equal(t, uint32(0), binary.BigEndian.Uint32(pkt[84:88]))
		require.Equal(t, crc32.ChecksumIEEE([]byte("non-numeric-key")), binary.BigEndian.Uint32(pkt[88:92]))
		require.Equal(t, uint32(0xffffffff), binary.BigEndian.Uint32(pkt[92:96]))
		require.Equal(t, uint16(51413), binary.BigEndian.Uint16(pkt[96:98]))
	}

	require.Equal(t, uint32(424242), udpTrackerKey("424242"))
}

func TestUDPAnnounceIgnoresWrongTransactionID(t *testing.T) {
	addr := startUDPTestServer(t, func(req []byte, reply func([]byte)) {
		switch binary.BigEndian.Uint32(req[8:12]) {
		case udpActionConnect:
			reply(udpConnectReply(req, 555))
		case udpActionAnnounce:
			wrong := udpAnnounceReply(req, 999, 99, 99, nil)
			binary.BigEndian.PutUint32(wrong[4:8], udpReqTxn(req)^0x7fffffff)
			reply(wrong)
			reply(udpAnnounceReply(req, 777, 1, 2, nil))
		}
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	trackers := newUDPTestTrackers(ctx, strings.Repeat("h", 20), strings.Repeat("p", 20))

	res := trackers.announceWithContext(ctx, "udp://"+addr, "", "", 2*time.Second)
	require.NoError(t, res.Err)
	require.Equal(t, 777*time.Second, res.Interval)
}

func TestUDPAnnounceAction3ErrorBackoff(t *testing.T) {
	const serverMsg = "torrent not registered"
	addr := startUDPTestServer(t, func(req []byte, reply func([]byte)) {
		switch binary.BigEndian.Uint32(req[8:12]) {
		case udpActionConnect:
			reply(udpConnectReply(req, 4242))
		case udpActionAnnounce:
			b := udpTestHeader(udpActionError, udpReqTxn(req), 8+len(serverMsg))
			copy(b[8:], serverMsg)
			reply(b)
		}
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	trackers := newUDPTestTrackers(ctx, strings.Repeat("h", 20), strings.Repeat("p", 20))
	udpURL := "udp://" + addr + "/announce"

	res := trackers.announceWithContext(ctx, udpURL, "", "", 2*time.Second)
	require.Error(t, res.Err)
	require.Contains(t, res.Err.Error(), serverMsg)

	tr := &Tracker{URL: udpURL}
	trackers.SetTiers([]TrackerTier{{Trackers: []*Tracker{tr}}})
	trackers.attemptTiers("", false)

	trackers.mu.RLock()
	defer trackers.mu.RUnlock()
	require.Equal(t, int32(1), tr.failedCount)
	require.Error(t, tr.Err)
	require.Contains(t, tr.Err.Error(), serverMsg)
	require.True(t, tr.NextAnnounce.After(time.Now().Add(50*time.Minute)), "failure backoff must apply")
	errMsg, ok := trackers.Errors.Load(udpURL)
	require.True(t, ok)
	require.Contains(t, errMsg, serverMsg)
}

func TestUDPAnnounceMalformedResponses(t *testing.T) {
	infoHash := strings.Repeat("i", 20)
	peerID := strings.Repeat("p", 20)

	t.Run("short connect response", func(t *testing.T) {
		addr := startUDPTestServer(t, func(req []byte, reply func([]byte)) {
			reply(udpTestHeader(udpActionConnect, udpReqTxn(req), 12))
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		trackers := newUDPTestTrackers(ctx, infoHash, peerID)
		res := trackers.announceWithContext(ctx, "udp://"+addr, "", "", 2*time.Second)
		require.Error(t, res.Err)
	})

	t.Run("announce wrong action drops cached connection", func(t *testing.T) {
		var connects atomic.Int32
		var badOnce atomic.Bool
		addr := startUDPTestServer(t, func(req []byte, reply func([]byte)) {
			switch binary.BigEndian.Uint32(req[8:12]) {
			case udpActionConnect:
				connects.Add(1)
				reply(udpConnectReply(req, 777))
			case udpActionAnnounce:
				if badOnce.CompareAndSwap(false, true) {
					reply(udpTestHeader(udpActionScrape, udpReqTxn(req), 20))
					return
				}
				reply(udpAnnounceReply(req, 300, 0, 1, nil))
			}
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		trackers := newUDPTestTrackers(ctx, infoHash, peerID)

		res := trackers.announceWithContext(ctx, "udp://"+addr, "", "", 2*time.Second)
		require.Error(t, res.Err)

		res = trackers.announceWithContext(ctx, "udp://"+addr, "", "", 2*time.Second)
		require.NoError(t, res.Err)
		require.Equal(t, int32(2), connects.Load(), "connection_id must be re-established after protocol failure")
	})

	t.Run("short announce body", func(t *testing.T) {
		addr := startUDPTestServer(t, func(req []byte, reply func([]byte)) {
			if binary.BigEndian.Uint32(req[8:12]) == udpActionConnect {
				reply(udpConnectReply(req, 88))
				return
			}
			reply(udpTestHeader(udpActionAnnounce, udpReqTxn(req), 14))
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		trackers := newUDPTestTrackers(ctx, infoHash, peerID)
		res := trackers.announceWithContext(ctx, "udp://"+addr, "", "", 2*time.Second)
		require.Error(t, res.Err)
	})

	t.Run("partial peer tail ignored safely", func(t *testing.T) {
		addr := startUDPTestServer(t, func(req []byte, reply func([]byte)) {
			if binary.BigEndian.Uint32(req[8:12]) == udpActionConnect {
				reply(udpConnectReply(req, 99))
				return
			}
			reply(udpAnnounceReply(req, 120, 0, 1, []byte{1, 2, 3, 4, 0x1a, 0xe1, 0xaa, 0xbb}))
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		trackers := newUDPTestTrackers(ctx, infoHash, peerID)
		res := trackers.announceWithContext(ctx, "udp://"+addr, "", "", 2*time.Second)
		require.NoError(t, res.Err)
		require.Len(t, res.Peers, 1)
	})
}

func TestUDPAnnounceContextCancelAndTimeout(t *testing.T) {
	addr := startUDPTestServer(t, func(req []byte, reply func([]byte)) {
		if binary.BigEndian.Uint32(req[8:12]) == udpActionConnect {
			reply(udpConnectReply(req, 1234))
		}
		// Never answer announce.
	})
	udpURL := "udp://" + addr + "/announce"

	t.Run("context cancel unblocks read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		trackers := newUDPTestTrackers(ctx, strings.Repeat("h", 20), strings.Repeat("p", 20))
		defer cancel()

		done := make(chan AnnounceResponse, 1)
		go func() {
			done <- trackers.announceWithContext(ctx, udpURL, "", "", 15*time.Second)
		}()

		time.Sleep(50 * time.Millisecond)
		cancel()

		select {
		case res := <-done:
			require.Error(t, res.Err)
			require.ErrorIs(t, res.Err, context.Canceled)
		case <-time.After(2 * time.Second):
			t.Fatal("announce did not return after ctx cancel")
		}
	})

	t.Run("caller timeout bounds retransmission wait", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		trackers := newUDPTestTrackers(ctx, strings.Repeat("h", 20), strings.Repeat("p", 20))

		start := time.Now()
		res := trackers.announceWithContext(ctx, udpURL, "", "", 15*time.Second)
		require.Error(t, res.Err)
		require.ErrorIs(t, res.Err, context.DeadlineExceeded)
		require.Less(t, time.Since(start), 2*time.Second)
	})
}

func TestUDPScrape(t *testing.T) {
	infoHash := []byte{0x00, 0xff, 0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80, 0x90, 0xa0, 0xb0, 0xc0, 0xd0, 0xe0, 0x11, 0x22, 0x33, 0x44}

	t.Run("normal 12-byte record", func(t *testing.T) {
		scrapeReqs := make(chan []byte, 1)
		addr := startUDPTestServer(t, func(req []byte, reply func([]byte)) {
			switch binary.BigEndian.Uint32(req[8:12]) {
			case udpActionConnect:
				reply(udpConnectReply(req, 7777))
			case udpActionScrape:
				scrapeReqs <- req
				b := udpTestHeader(udpActionScrape, udpReqTxn(req), 20)
				binary.BigEndian.PutUint32(b[8:12], 10)
				binary.BigEndian.PutUint32(b[12:16], 55)
				binary.BigEndian.PutUint32(b[16:20], 3)
				reply(b)
			}
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		trackers := newUDPTestTrackers(ctx, string(infoHash), strings.Repeat("p", 20))

		res := trackers.scrapeOne(ctx, "udp://"+addr+"/announce")
		require.Empty(t, res.Error)
		require.Equal(t, int64(10), res.Complete)
		require.Equal(t, int64(3), res.Incomplete)
		require.NotNil(t, res.Downloaded)
		require.Equal(t, int64(55), *res.Downloaded)
		gotReq := <-scrapeReqs
		require.Len(t, gotReq, 36)
		require.Equal(t, infoHash, gotReq[16:36])
	})

	t.Run("truncated record length fails", func(t *testing.T) {
		addr := startUDPTestServer(t, func(req []byte, reply func([]byte)) {
			if binary.BigEndian.Uint32(req[8:12]) == udpActionConnect {
				reply(udpConnectReply(req, 1))
				return
			}
			reply(udpTestHeader(udpActionScrape, udpReqTxn(req), 18))
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		trackers := newUDPTestTrackers(ctx, string(infoHash), strings.Repeat("p", 20))

		res := trackers.scrapeOne(ctx, "udp://"+addr+"/announce")
		require.NotEmpty(t, res.Error)
	})

	t.Run("non-multiple of 12 record length fails", func(t *testing.T) {
		addr := startUDPTestServer(t, func(req []byte, reply func([]byte)) {
			if binary.BigEndian.Uint32(req[8:12]) == udpActionConnect {
				reply(udpConnectReply(req, 1))
				return
			}
			reply(udpTestHeader(udpActionScrape, udpReqTxn(req), 23))
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		trackers := newUDPTestTrackers(ctx, string(infoHash), strings.Repeat("p", 20))

		res := trackers.scrapeOne(ctx, "udp://"+addr+"/announce")
		require.NotEmpty(t, res.Error)
	})

	t.Run("wrong action fails", func(t *testing.T) {
		addr := startUDPTestServer(t, func(req []byte, reply func([]byte)) {
			if binary.BigEndian.Uint32(req[8:12]) == udpActionConnect {
				reply(udpConnectReply(req, 1))
				return
			}
			reply(udpTestHeader(udpActionAnnounce, udpReqTxn(req), 20))
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		trackers := newUDPTestTrackers(ctx, string(infoHash), strings.Repeat("p", 20))

		res := trackers.scrapeOne(ctx, "udp://"+addr+"/announce")
		require.NotEmpty(t, res.Error)
	})
}
