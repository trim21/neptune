// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package dht

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/trim21/go-bencode"
)

func startLocalDHT(t *testing.T, opts ...Option) *DHT {
	t.Helper()

	conn, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
	require.NoError(t, err)

	all := make([]Option, 0, 2+len(opts))
	all = append(all, WithoutBootstrap(), WithQueryTimeout(500*time.Millisecond))
	all = append(all, opts...)
	d := Start(conn, uint16(conn.LocalAddr().(*net.UDPAddr).Port), all...)
	t.Cleanup(d.Close)
	require.True(t, d.Running())
	return d
}

func loopbackPortOf(d *DHT) netip.AddrPort {
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), d.Port)
}

func ctxWithTimeout(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func TestDHTLocalNetworkBootstrapAnnounceAndClose(t *testing.T) {
	bootstrap := startLocalDHT(t)
	bootstrapAddr := loopbackPortOf(bootstrap)

	const numNodes = 6
	nodes := make([]*DHT, numNodes)
	for i := range numNodes {
		nodes[i] = startLocalDHT(t, WithBootstrapNodes(bootstrapAddr))
	}
	allNodes := append([]*DHT{bootstrap}, nodes...)

	// All local nodes share source IP 127.0.0.1 and must still bootstrap offline.
	require.Eventually(t, func() bool {
		for _, n := range nodes {
			if n.RoutingTableSize() < 3 {
				return false
			}
		}
		return bootstrap.RoutingTableSize() >= numNodes-1
	}, 5*time.Second, 20*time.Millisecond, "bootstrap fills local routing tables")

	// Periodic bucket refresh discovers every peer in this small network.
	for _, n := range allNodes {
		n.refreshBuckets()
	}
	require.Eventually(t, func() bool {
		for _, n := range allNodes {
			if n.RoutingTableSize() < len(allNodes)-1 {
				return false
			}
		}
		return true
	}, 5*time.Second, 50*time.Millisecond, "after refresh nodes discover each other")

	var infoHash [20]byte
	copy(infoHash[:], "01234567890123456789")

	a, b, c := nodes[0], nodes[1], nodes[2]
	ctx := ctxWithTimeout(t, 20*time.Second)

	// Wire-level get_peers on an empty hash returns nodes + token (no values).
	gpMsg, err := a.transact(ctx, loopbackPortOf(b), func(tid string) []byte {
		return encodeGetPeersQuery(tid, a.id, infoHash)
	})
	require.NoError(t, err)
	assert.False(t, gpMsg.hasValues)
	assert.NotEmpty(t, gpMsg.token)
	assert.NotNil(t, gpMsg.nodes)

	// Bad token announce from C to B must be rejected with error and not stored.
	badResp, badErr := c.transact(ctx, loopbackPortOf(b), func(tid string) []byte {
		return encodeAnnounceQuery(tid, c.id, infoHash, 44444, []byte("forged-token-123"), false)
	})
	_ = badResp
	require.Error(t, badErr)

	// Invalid ports (0 and 70000) with a valid token must also be rejected.
	tokenResp, err := c.transact(ctx, loopbackPortOf(b), func(tid string) []byte {
		return encodeGetPeersQuery(tid, c.id, infoHash)
	})
	require.NoError(t, err)
	cToken := tokenResp.token
	for _, badPort := range []int64{0, -1, 70000} {
		_, portErr := c.transact(ctx, loopbackPortOf(b), func(tid string) []byte {
			return rawAnnouncePacket(tid, c.id, infoHash, badPort, cToken)
		})
		require.Error(t, portErr, "port %d must be rejected", badPort)
	}

	// Valid announce from A to every node stores A's source IP + port A.Port.
	for _, n := range allNodes {
		gp, gpErr := a.transact(ctx, loopbackPortOf(n), func(tid string) []byte {
			return encodeGetPeersQuery(tid, a.id, infoHash)
		})
		require.NoError(t, gpErr)
		r, anErr := a.transact(ctx, loopbackPortOf(n), func(tid string) []byte {
			return encodeAnnounceQuery(tid, a.id, infoHash, a.Port, gp.token, false)
		})
		require.NoError(t, anErr)
		assert.Equal(t, string(n.id[:]), r.rID)
	}

	storedB := b.storage.get(string(infoHash[:]), time.Now())
	assert.Contains(t, storedB, compactValueString(netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), a.Port)))
	assert.NotContains(t, storedB, compactValueString(netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), 44444)), "bad token announce not stored")
	assert.NotContains(t, storedB, compactValueString(netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), c.Port)), "C did not validly announce port yet")

	// implied_port=1 uses the datagram source port of a fresh socket on same IP.
	extraConn, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer extraConn.Close()
	extraPort := uint16(extraConn.LocalAddr().(*net.UDPAddr).Port)
	extraTid := "imp1"
	require.NoError(t, extraConn.SetDeadline(time.Now().Add(2*time.Second)))
	_, err = extraConn.WriteTo(encodeAnnounceQuery(extraTid, c.id, infoHash, 0, cToken, true), udpAddrOf(loopbackPortOf(b)))
	require.NoError(t, err)
	buf := make([]byte, 4096)
	n, _, err := extraConn.ReadFrom(buf)
	require.NoError(t, err)
	impReply, err := decodeKRPC(buf[:n])
	require.NoError(t, err)
	require.Equal(t, "r", impReply.y, "implied_port announce must succeed")
	assert.Contains(t, b.storage.get(string(infoHash[:]), time.Now()), compactValueString(netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), extraPort)))

	// Iterative GetPeers from B finds A's announced peer and announces B itself.
	bPeers, err := b.GetPeers(ctx, infoHash)
	require.NoError(t, err)
	aExpected := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), a.Port)
	assert.True(t, slices.Contains(bPeers, aExpected), "B get_peers must find A peer, got %v", bPeers)

	// Values replies are returned once cache is populated.
	vMsg, err := a.transact(ctx, loopbackPortOf(b), func(tid string) []byte {
		return encodeGetPeersQuery(tid, a.id, infoHash)
	})
	require.NoError(t, err)
	assert.True(t, vMsg.hasValues, "cached peers must be encoded in values list")
	assert.Contains(t, vMsg.values, compactValueString(aExpected))

	// C's iterative GetPeers also finds A (A announced to every node, so any
	// queried node returns A in its values list).
	cPeers, err := c.GetPeers(ctx, infoHash)
	require.NoError(t, err)
	assert.True(t, slices.Contains(cPeers, aExpected), "C get_peers must find A")

	// Close one node: socket released immediately for rebind, others unaffected,
	// and Close is idempotent.
	closedNode := nodes[5]
	closedAddr := loopbackPortOf(closedNode)
	closedNode.Close()
	closedNode.Close()
	assert.False(t, closedNode.Running())

	rebind, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp4", closedAddr.String())
	require.NoError(t, err, "UDP port must be immediately rebindable after DHT.Close")
	require.NoError(t, rebind.Close())

	againPeers, err := b.GetPeers(ctx, infoHash)
	require.NoError(t, err)
	assert.True(t, slices.Contains(againPeers, aExpected), "remaining nodes unaffected by peer close")

	// Malformed UDP datagrams do not crash or wedge a live node.
	rawSender, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer rawSender.Close()
	for _, junk := range [][]byte{[]byte("garbage"), {0xd, 0xff, 'i'}, make([]byte, 2048)} {
		_, err = rawSender.WriteTo(junk, udpAddrOf(loopbackPortOf(b)))
		require.NoError(t, err)
	}
	_, err = b.ping(ctx, loopbackPortOf(a))
	require.NoError(t, err)
}

func rawAnnouncePacket(tid string, id NodeID, infoHash [20]byte, port int64, token []byte) []byte {
	b := []byte{'d'}
	b = appendKey(b, "a")
	b = append(b, 'd')
	b = appendKey(b, "id")
	b = append(b, bencodeStr(string(id[:]))...)
	b = appendKey(b, "info_hash")
	b = append(b, bencodeStr(string(infoHash[:]))...)
	b = appendKey(b, "port")
	b = append(b, "i"...)
	b = append(b, strconv.FormatInt(port, 10)...)
	b = append(b, 'e')
	b = appendKey(b, "token")
	b = bencode.AppendBytes(b, token)
	b = append(b, 'e')
	b = appendKey(b, "q")
	b = append(b, bencodeStr("announce_peer")...)
	b = appendKey(b, "t")
	b = append(b, bencodeStr(tid)...)
	b = appendKey(b, "y")
	b = append(b, bencodeStr("q")...)
	return append(b, 'e')
}

func TestDHTTransactionTimeoutAndInflightCap(t *testing.T) {
	d := startLocalDHT(t, WithQueryTimeout(100*time.Millisecond))

	// A local UDP listener that swallows packets without replying forces timeout.
	sink, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer sink.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			if _, _, rErr := sink.ReadFrom(buf); rErr != nil {
				return
			}
		}
	}()

	sinkAddr := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(sink.LocalAddr().(*net.UDPAddr).Port))
	_, err = d.ping(context.Background(), sinkAddr)
	require.Error(t, err)

	d.txMu.Lock()
	assert.Empty(t, d.txs, "timed-out transactions are removed from map")
	for i := range maxTransactions {
		key := strconv.Itoa(i)
		d.txs[key] = &pendingTx{ch: make(chan krpcMsg, 1)}
	}
	d.txMu.Unlock()

	_, err = d.transact(context.Background(), sinkAddr, func(tid string) []byte {
		return encodePingQuery(tid, d.id)
	})
	require.ErrorIs(t, err, errTooManyTransactions)

	d.txMu.Lock()
	assert.Len(t, d.txs, maxTransactions, "rejected transactions must not be inserted")
	d.txMu.Unlock()
}

func TestDHTNilAndClosedSafety(t *testing.T) {
	var nilDHT *DHT
	assert.False(t, nilDHT.Running())
	nilDHT.Close()
	nilDHT.ConsiderNode(netip.MustParseAddrPort("127.0.0.1:6881"))
	_, err := nilDHT.GetPeers(context.Background(), [20]byte{})
	require.Error(t, err)

	noConn := Start(nil, 0)
	assert.False(t, noConn.Running())
	noConn.ConsiderNode(netip.MustParseAddrPort("127.0.0.1:6881"))
	noConn.Close()
}

func TestLookupRebootstrapsWhenRoutingEmpty(t *testing.T) {
	seed := startLocalDHT(t)
	seedAddr := loopbackPortOf(seed)

	announcer := startLocalDHT(t, WithBootstrapNodes(seedAddr), WithQueryTimeout(time.Second))
	require.Eventually(t, func() bool { return announcer.RoutingTableSize() >= 1 }, 5*time.Second, 20*time.Millisecond)

	var infoHash [20]byte
	copy(infoHash[:], "rebootstrap-test")

	ctx := ctxWithTimeout(t, 20*time.Second)
	_, err := announcer.GetPeers(ctx, infoHash)
	require.NoError(t, err)

	// Node bootstraps once; afterwards bootstrapLoop exits and routing gets wiped
	// (simulating losing all known nodes). GetPeers must recover by itself.
	node := startLocalDHT(t, WithBootstrapNodes(seedAddr), WithQueryTimeout(time.Second))
	require.Eventually(t, func() bool { return node.RoutingTableSize() >= 1 }, 5*time.Second, 20*time.Millisecond)

	node.routing.mu.Lock()
	for i := range node.routing.buckets {
		node.routing.buckets[i] = kBucket{}
	}
	node.routing.mu.Unlock()
	require.Equal(t, 0, node.RoutingTableSize(), "routing table wiped before recovery")

	peers, err := node.GetPeers(ctx, infoHash)
	require.NoError(t, err)
	wantPeer := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), announcer.Port)
	assert.Contains(t, peers, wantPeer, "lookup must re-bootstrap from cached seeds and find announced peer")
	assert.Positive(t, node.RoutingTableSize(), "routing table refilled after re-bootstrap")
}

func TestAnnounceImpliedPortNonZeroUsesSourcePort(t *testing.T) {
	b := startLocalDHT(t)
	infoHash := [20]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	senderID := NodeID{7, 7, 7}

	extraConn, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer extraConn.Close()
	extraPort := uint16(extraConn.LocalAddr().(*net.UDPAddr).Port)
	bAddr := udpAddrOf(loopbackPortOf(b))

	sendAndRead := func(pkt []byte) krpcMsg {
		t.Helper()
		require.NoError(t, extraConn.SetDeadline(time.Now().Add(3*time.Second)))
		_, err := extraConn.WriteTo(pkt, bAddr)
		require.NoError(t, err)
		buf := make([]byte, 2048)
		n, _, err := extraConn.ReadFrom(buf)
		require.NoError(t, err)
		msg, err := decodeKRPC(buf[:n])
		require.NoError(t, err)
		return msg
	}

	tokReply := sendAndRead(encodeGetPeersQuery("gp-t1", senderID, infoHash))
	require.Equal(t, "r", tokReply.y)
	token := tokReply.token
	require.NotEmpty(t, token)

	// Build raw announce_peer with implied_port=7 (non-zero, non-one) and port=65000.
	var a []byte
	a = append(a, 'd')
	a = appendKey(a, "id")
	a = bencode.AppendStr(a, string(senderID[:]))
	a = appendKey(a, "implied_port")
	a = bencode.AppendInt(a, 7)
	a = appendKey(a, "info_hash")
	a = bencode.AppendStr(a, string(infoHash[:]))
	a = appendKey(a, "port")
	a = bencode.AppendInt(a, 65000)
	a = appendKey(a, "token")
	a = bencode.AppendBytes(a, token)
	a = append(a, 'e')

	var q []byte
	q = append(q, 'd')
	q = appendKey(q, "a")
	q = append(q, a...)
	q = appendKey(q, "q")
	q = bencode.AppendStr(q, "announce_peer")
	q = appendKey(q, "t")
	q = bencode.AppendStr(q, "ap-t1")
	q = appendKey(q, "y")
	q = bencode.AppendStr(q, "q")
	q = append(q, 'e')

	reply := sendAndRead(q)
	require.Equal(t, "r", reply.y, "announce_peer with implied_port=7 must succeed: %+v", reply)

	want := compactValueString(netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), extraPort))
	assert.Contains(t, b.storage.get(string(infoHash[:]), time.Now()), want,
		"non-zero implied_port must store UDP source port, not explicit port field")
}

func TestGetPeersDropsInvalidAndDuplicateCompactValues(t *testing.T) {
	conn, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	nodeID := NodeID{9, 8, 7, 6, 5}
	wantPeer := netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, 1, 2, 3}), 6881)
	zeroPort := string([]byte{10, 1, 2, 3, 0, 0})
	unspecified := string([]byte{0, 0, 0, 0, 0x1a, 0xe1})
	values := []string{compactValueString(wantPeer), compactValueString(wantPeer), zeroPort, unspecified}

	go func() {
		buf := make([]byte, 65536)
		for {
			n, raddr, readErr := conn.ReadFrom(buf)
			if readErr != nil {
				return
			}
			pkt := buf[:n]
			var hdr struct {
				T string `bencode:"t"`
				Q string `bencode:"q"`
			}
			if decErr := bencode.UnmarshalRelaxed(pkt, &hdr); decErr != nil || hdr.T == "" {
				continue
			}

			b := []byte{'d'}
			b = bencode.AppendStr(b, "r")
			b = append(b, 'd')
			b = bencode.AppendStr(b, "id")
			b = bencode.AppendBytes(b, nodeID[:])
			if hdr.Q == "get_peers" {
				b = bencode.AppendStr(b, "values")
				b = append(b, 'l')
				for _, v := range values {
					b = bencode.AppendStr(b, v)
				}
				b = append(b, 'e')
			}
			b = append(b, 'e')
			b = bencode.AppendStr(b, "t")
			b = bencode.AppendStr(b, hdr.T)
			b = bencode.AppendStr(b, "y")
			b = bencode.AppendStr(b, "r")
			b = append(b, 'e')
			_, _ = conn.WriteTo(b, raddr)
		}
	}()

	fakeAddr := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(conn.LocalAddr().(*net.UDPAddr).Port))
	d := startLocalDHT(t, WithBootstrapNodes(fakeAddr), WithQueryTimeout(time.Second))
	require.Eventually(t, func() bool { return d.RoutingTableSize() >= 1 }, 3*time.Second, 10*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	peers, err := d.GetPeers(ctx, [20]byte{1, 2, 3})
	require.NoError(t, err)
	assert.Equal(t, []netip.AddrPort{wantPeer}, peers)
}
