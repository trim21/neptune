// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

//go:build !release

package download

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/trim21/go-bencode"

	"neptune/internal/client/tracker"
	"neptune/internal/dht"
	"neptune/internal/metainfo"
	"neptune/internal/piece_store"
	"neptune/internal/proto"
)

func startDownloadTestDHT(t *testing.T, opts ...dht.Option) *dht.DHT {
	t.Helper()

	conn, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
	require.NoError(t, err)

	all := make([]dht.Option, 0, 2+len(opts))
	all = append(all, dht.WithoutBootstrap(), dht.WithQueryTimeout(2*time.Second))
	all = append(all, opts...)
	node := dht.Start(conn, uint16(conn.LocalAddr().(*net.UDPAddr).Port), all...)
	t.Cleanup(node.Close)
	require.True(t, node.Running())
	return node
}

func fakePongPacket(tid string, id [20]byte) []byte {
	b := []byte{'d'}
	b = bencode.AppendStr(b, "r")
	b = append(b, 'd')
	b = bencode.AppendStr(b, "id")
	b = bencode.AppendBytes(b, id[:])
	b = append(b, 'e')
	b = bencode.AppendStr(b, "t")
	b = bencode.AppendStr(b, tid)
	b = bencode.AppendStr(b, "y")
	b = bencode.AppendStr(b, "r")
	return append(b, 'e')
}

// runFakeDHTListener answers incoming ping queries with pongs carrying nodeID
// and reports received packets on pkts.
func runFakeDHTListener(t *testing.T, conn net.PacketConn, nodeID [20]byte, pkts chan<- []byte) {
	t.Helper()
	go func() {
		buf := make([]byte, 65536)
		for {
			n, raddr, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			cp := bytes.Clone(buf[:n])
			select {
			case pkts <- cp:
			default:
			}
			if !bytes.Contains(cp, []byte("1:q4:ping")) {
				continue
			}
			var hdr struct {
				T string `bencode:"t"`
			}
			if err := bencode.UnmarshalRelaxed(cp, &hdr); err != nil || hdr.T == "" {
				continue
			}
			_, _ = conn.WriteTo(fakePongPacket(hdr.T, nodeID), raddr)
		}
	}()
}

func TestPortMessageTriggersDHTPingAndLoopSurvives(t *testing.T) {
	fakeUDP, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = fakeUDP.Close() })

	fakeNodeID := [20]byte{9, 8, 7, 6, 5}
	pkts := make(chan []byte, 32)
	runFakeDHTListener(t, fakeUDP, fakeNodeID, pkts)

	fakePort := uint16(fakeUDP.LocalAddr().(*net.UDPAddr).Port)
	peerIP := netip.AddrFrom4([4]byte{127, 0, 0, 1})

	t.Run("public running dht forwards and stays connected", func(t *testing.T) {
		sessionDHT := startDownloadTestDHT(t)
		d := newTestDownload(t, 4, 1, piece_store.NewMemStore)
		d.private = false
		d.session.DHT = sessionDHT

		local, remote := net.Pipe()
		t.Cleanup(func() { _ = remote.Close() })
		require.True(t, d.session.ConnSem.TryAcquire(1))
		d.session.ConnCount.Add(1)

		h := proto.Handshake{InfoHash: d.info.Hash, DhtEnabled: true}
		p := NewIncomingPeer(local, d, netip.AddrPortFrom(peerIP, fakePort), h, false)
		t.Cleanup(p.Close)

		require.NoError(t, remote.SetDeadline(time.Now().Add(5*time.Second)))
		ourH, err := proto.ReadHandshake(remote)
		require.NoError(t, err)
		assert.True(t, ourH.DhtEnabled, "public handshake must advertise DHT when local DHT is running")

		// sendInitPayload also sends us Port with our own UDP listening port.
		portBuf := make([]byte, 7)
		_, err = io.ReadFull(remote, portBuf)
		require.NoError(t, err, "expected outgoing Port message after handshake")
		assert.Equal(t, uint32(3), binary.BigEndian.Uint32(portBuf[:4]))
		assert.Equal(t, proto.Port, proto.Message(portBuf[4]))
		assert.Equal(t, sessionDHT.Port, binary.BigEndian.Uint16(portBuf[5:7]), "Port must advertise actual bound UDP port")

		// Peer sends Port then Have; loop must stay alive and DHT must ping it.
		require.NoError(t, proto.SendPort(remote, fakePort))
		require.NoError(t, proto.SendHave(remote, 2))

		require.Eventually(t, func() bool {
			return p.PeerBitmap().Contains(2)
		}, 2*time.Second, 5*time.Millisecond, "peer loop must keep processing messages after Port")

		require.Eventually(t, func() bool {
			return sessionDHT.RoutingTableSize() >= 1
		}, 3*time.Second, 10*time.Millisecond, "remote node ID from pong must be added to routing table")

		var sawPing bool
		for len(pkts) > 0 {
			p := <-pkts
			if bytes.Contains(p, []byte("1:q4:ping")) {
				sawPing = true
			}
		}
		assert.True(t, sawPing, "fake remote DHT endpoint must have received a UDP ping")
	})

	t.Run("public zero port ignored and loop survives", func(t *testing.T) {
		sessionDHT := startDownloadTestDHT(t)
		d := newTestDownload(t, 4, 1, piece_store.NewMemStore)
		d.private = false
		d.session.DHT = sessionDHT

		local, remote := net.Pipe()
		t.Cleanup(func() { _ = remote.Close() })
		require.True(t, d.session.ConnSem.TryAcquire(1))
		d.session.ConnCount.Add(1)

		h := proto.Handshake{InfoHash: d.info.Hash, DhtEnabled: false}
		p := NewIncomingPeer(local, d, netip.AddrPortFrom(peerIP, fakePort), h, false)
		t.Cleanup(p.Close)

		require.NoError(t, remote.SetDeadline(time.Now().Add(5*time.Second)))
		_, err := proto.ReadHandshake(remote)
		require.NoError(t, err)

		require.NoError(t, proto.SendPort(remote, 0))
		require.NoError(t, proto.SendHave(remote, 1))
		require.Eventually(t, func() bool { return p.PeerBitmap().Contains(1) }, 2*time.Second, 5*time.Millisecond)
		assert.Equal(t, 0, sessionDHT.RoutingTableSize(), "port 0 must not trigger node addition")
	})

	t.Run("private ignores port and never sets dht bit", func(t *testing.T) {
		sessionDHT := startDownloadTestDHT(t)
		d := newTestDownload(t, 4, 1, piece_store.NewMemStore)
		d.private = true
		d.info.Private = true
		d.session.DHT = sessionDHT

		local, remote := net.Pipe()
		t.Cleanup(func() { _ = remote.Close() })
		require.True(t, d.session.ConnSem.TryAcquire(1))
		d.session.ConnCount.Add(1)

		h := proto.Handshake{InfoHash: d.info.Hash, DhtEnabled: true}
		p := NewIncomingPeer(local, d, netip.AddrPortFrom(peerIP, fakePort), h, false)
		t.Cleanup(p.Close)

		require.NoError(t, remote.SetDeadline(time.Now().Add(5*time.Second)))
		ourH, err := proto.ReadHandshake(remote)
		require.NoError(t, err)
		assert.False(t, ourH.DhtEnabled, "private handshake must never set DHT bit")

		// No outgoing Port should be sent on a private torrent.
		one := make([]byte, 1)
		require.NoError(t, remote.SetReadDeadline(time.Now().Add(150*time.Millisecond)))
		_, rerr := remote.Read(one)
		require.Error(t, rerr, "no outgoing Port message expected on private torrent")
		var ne net.Error
		require.ErrorAs(t, rerr, &ne)
		require.True(t, ne.Timeout(), "expected read timeout, got %v", rerr)
		require.NoError(t, remote.SetReadDeadline(time.Now().Add(5*time.Second)))

		// Drain any stale packets from earlier subtests before testing private Port.
		for len(pkts) > 0 {
			<-pkts
		}
		require.NoError(t, proto.SendPort(remote, fakePort))
		require.NoError(t, proto.SendHave(remote, 3))
		require.Eventually(t, func() bool { return p.PeerBitmap().Contains(3) }, 2*time.Second, 5*time.Millisecond)

		select {
		case pkt := <-pkts:
			t.Fatalf("private torrent must not emit DHT traffic for Port, got %q", pkt)
		case <-time.After(200 * time.Millisecond):
		}
	})

	t.Run("public nil dht clears handshake bit and survives Port", func(t *testing.T) {
		d := newTestDownload(t, 4, 1, piece_store.NewMemStore)
		d.private = false
		d.session.DHT = nil

		local, remote := net.Pipe()
		t.Cleanup(func() { _ = remote.Close() })
		require.True(t, d.session.ConnSem.TryAcquire(1))
		d.session.ConnCount.Add(1)

		h := proto.Handshake{InfoHash: d.info.Hash, DhtEnabled: true}
		p := NewIncomingPeer(local, d, netip.AddrPortFrom(peerIP, fakePort), h, false)
		t.Cleanup(p.Close)

		require.NoError(t, remote.SetDeadline(time.Now().Add(5*time.Second)))
		ourH, err := proto.ReadHandshake(remote)
		require.NoError(t, err)
		assert.False(t, ourH.DhtEnabled, "nil DHT must not advertise DHT in handshake")

		require.NoError(t, proto.SendPort(remote, fakePort))
		require.NoError(t, proto.SendHave(remote, 2))
		require.Eventually(t, func() bool { return p.PeerBitmap().Contains(2) }, 2*time.Second, 5*time.Millisecond)
	})
}

func TestDownloadDHTPeerInjectionAndPrivateGuard(t *testing.T) {
	seedNode := startDownloadTestDHT(t)
	seedAddr := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), seedNode.Port)

	var infoHash [20]byte
	copy(infoHash[:], "dht-inject-infohash-")

	// Three local DHT announcers announce themselves to seedNode via GetPeers.
	announcers := make([]*dht.DHT, 3)
	wantAddrs := make(map[netip.AddrPort]bool)
	for i := range 3 {
		ann := startDownloadTestDHT(t, dht.WithBootstrapNodes(seedAddr))
		announcers[i] = ann
		wantAddrs[netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), ann.Port)] = true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	for _, ann := range announcers {
		require.Eventually(t, func() bool {
			return ann.RoutingTableSize() >= 1
		}, 5*time.Second, 10*time.Millisecond, "announcer must bootstrap from seed node before announcing")
		_, err := ann.GetPeers(ctx, infoHash)
		require.NoError(t, err)
	}

	d := newTestDownload(t, 4, 1, piece_store.NewMemStore)
	d.info.Hash = metainfo.Hash(infoHash)
	d.private = false
	d.session.DHT = startDownloadTestDHT(t, dht.WithBootstrapNodes(seedAddr))
	d.peersCh = make(chan []tracker.DiscoveredPeer, 8)
	d.startPeerIntake()
	t.Cleanup(func() {
		d.cancel()
		d.BackgroundWgWait()
	})

	require.Eventually(t, func() bool {
		return d.session.DHT.RoutingTableSize() >= 1
	}, 5*time.Second, 20*time.Millisecond, "downloader DHT node must bootstrap from local seed node")

	d.dht.lookupOnce(ctx)

	hasAllDHTPeers := func(dd *Download) bool {
		dd.peerList.mu.Lock()
		defer dd.peerList.mu.Unlock()

		found := 0
		for want := range wantAddrs {
			for _, pp := range dd.peerList.peers {
				if pp.addrPort == want && pp.source&tracker.PeerSourceDHT != 0 {
					found++
					break
				}
			}
		}
		return found == len(wantAddrs)
	}

	require.Eventually(t, func() bool { return hasAllDHTPeers(d) }, 5*time.Second, 20*time.Millisecond, "DHT peers must appear in peerList with PeerSourceDHT")

	// Private download: no DHT lookup and no peer injection even with running DHT.
	privD := newTestDownload(t, 4, 1, piece_store.NewMemStore)
	privD.info.Hash = metainfo.Hash(infoHash)
	privD.private = true
	privD.session.DHT = d.session.DHT
	privD.peersCh = make(chan []tracker.DiscoveredPeer, 8)
	privD.dht.lookupOnce(ctx)
	privD.dht.runLoop() // must return immediately without querying
	assert.Equal(t, 0, privD.peerList.Size())
	assert.Empty(t, privD.peersCh)

	// Stopped download: not in active state -> no query.
	stoppedD := newTestDownload(t, 4, 1, piece_store.NewMemStore)
	stoppedD.info.Hash = metainfo.Hash(infoHash)
	stoppedD.private = false
	stoppedD.session.DHT = d.session.DHT
	stoppedD.peersCh = make(chan []tracker.DiscoveredPeer, 8)
	stoppedD.state.Store(uint32(Stopped))
	stoppedD.dht.lookupOnce(ctx)
	assert.Equal(t, 0, stoppedD.peerList.Size())
	assert.Empty(t, stoppedD.peersCh)
}

func TestDHTPeerLoopWakesOnSignalInsteadOfTimer(t *testing.T) {
	seedNode := startDownloadTestDHT(t)
	seedAddr := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), seedNode.Port)

	var infoHash [20]byte
	copy(infoHash[:], "dht-wake-signal-test")

	announcer := startDownloadTestDHT(t, dht.WithBootstrapNodes(seedAddr))
	require.Eventually(t, func() bool { return announcer.RoutingTableSize() >= 1 }, 5*time.Second, 20*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := announcer.GetPeers(ctx, infoHash)
	require.NoError(t, err)
	wantAddr := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), announcer.Port)

	// DHT node with bootstrap enabled (overrides WithoutBootstrap default).
	d := newTestDownload(t, 4, 1, piece_store.NewMemStore)
	d.info.Hash = metainfo.Hash(infoHash)
	d.private = false
	d.session.DHT = startDownloadTestDHT(t, dht.WithBootstrapNodes(seedAddr), dht.WithQueryTimeout(time.Second))
	d.dht = newDHTSource(d)
	d.peersCh = make(chan []tracker.DiscoveredPeer, 8)
	d.state.Store(uint32(Stopped))
	d.startPeerIntake()
	d.goBackground(d.dht.runLoop)
	t.Cleanup(func() {
		d.cancel()
		d.BackgroundWgWait()
	})

	// Simulate Start's transition publishing Downloading and signaling DHT via
	// syncPeerSourceState. Initial stagger is 3..30s and periodic interval is
	// 15..30m, so receiving peers within 2s proves wake channel triggered lookup.
	d.state.Store(uint32(Downloading))
	d.dht.signal()

	require.Eventually(t, func() bool {
		d.peerList.mu.Lock()
		defer d.peerList.mu.Unlock()
		for _, pp := range d.peerList.peers {
			if pp.addrPort == wantAddr && pp.source&tracker.PeerSourceDHT != 0 {
				return true
			}
		}
		return false
	}, 2*time.Second, 20*time.Millisecond, "woken DHT loop must find peers within 2s, not wait for stagger/timer")
}

func TestSignalDHTCancelsInFlightLookupOnStop(t *testing.T) {
	blackholeConn, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = blackholeConn.Close() })

	pkts := make(chan []byte, 64)
	// Answers ping so bootstrap succeeds, but never answers get_peers/find_node.
	runFakeDHTListener(t, blackholeConn, [20]byte{1, 2, 3, 4}, pkts)
	bhAddr := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(blackholeConn.LocalAddr().(*net.UDPAddr).Port))

	d := newTestDownload(t, 4, 1, piece_store.NewMemStore)
	d.info.Hash = metainfo.Hash{9, 9, 9}
	d.private = false
	// 5s per-query timeout: without stop-cancellation the lookup would stay busy for seconds.
	d.session.DHT = startDownloadTestDHT(t, dht.WithBootstrapNodes(bhAddr), dht.WithQueryTimeout(5*time.Second))
	d.dht = newDHTSource(d)
	d.state.Store(uint32(Downloading))
	d.goBackground(d.dht.runLoop)
	t.Cleanup(func() {
		d.cancel()
		d.BackgroundWgWait()
	})

	d.dht.signal()

	deadline := time.After(3 * time.Second)
waitGetPeers:
	for {
		select {
		case pkt := <-pkts:
			if bytes.Contains(pkt, []byte("get_peers")) {
				break waitGetPeers
			}
		case <-deadline:
			t.Fatal("timed out waiting for in-flight get_peers to reach blackhole")
		}
	}

	start := time.Now()
	d.state.Store(uint32(Stopped))
	d.dht.signal()

	require.Eventually(t, func() bool {
		d.dht.lookupMu.Lock()
		defer d.dht.lookupMu.Unlock()
		return d.dht.lookupCancel == nil
	}, time.Second, 10*time.Millisecond, "in-flight DHT lookup must be canceled on Stop, not run until queryTimeout")
	assert.Less(t, time.Since(start), time.Second, "lookup cancellation latency must be far below 5s queryTimeout")
}

func runFakeGetPeersListener(t *testing.T, values []string) netip.AddrPort {
	t.Helper()
	conn, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	nodeID := [20]byte{7, 7, 7, 7}
	go func() {
		buf := make([]byte, 65536)
		for {
			n, raddr, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			var hdr struct {
				T string `bencode:"t"`
				Q string `bencode:"q"`
			}
			if err := bencode.UnmarshalRelaxed(buf[:n], &hdr); err != nil || hdr.T == "" {
				continue
			}
			if hdr.Q == "ping" {
				_, _ = conn.WriteTo(fakePongPacket(hdr.T, nodeID), raddr)
				continue
			}
			if hdr.Q != "get_peers" {
				continue
			}
			b := []byte{'d'}
			b = bencode.AppendStr(b, "r")
			b = append(b, 'd')
			b = bencode.AppendStr(b, "id")
			b = bencode.AppendBytes(b, nodeID[:])
			b = bencode.AppendStr(b, "values")
			b = append(b, 'l')
			for _, v := range values {
				b = bencode.AppendStr(b, v)
			}
			b = append(b, 'e')
			b = append(b, 'e')
			b = bencode.AppendStr(b, "t")
			b = bencode.AppendStr(b, hdr.T)
			b = bencode.AppendStr(b, "y")
			b = bencode.AppendStr(b, "r")
			b = append(b, 'e')
			_, _ = conn.WriteTo(b, raddr)
		}
	}()

	return netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(conn.LocalAddr().(*net.UDPAddr).Port))
}

func TestDHTLookupOnceEmptyResultAndFullPeersCh(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	bootstrapWith := func(t *testing.T, fakeAddr netip.AddrPort) *Download {
		d := newTestDownload(t, 4, 1, piece_store.NewMemStore)
		d.private = false
		d.info.Hash = metainfo.Hash{5, 5, 5}
		d.session.DHT = startDownloadTestDHT(t, dht.WithBootstrapNodes(fakeAddr))
		require.Eventually(t, func() bool { return d.session.DHT.RoutingTableSize() >= 1 },
			3*time.Second, 10*time.Millisecond, "must bootstrap from fake DHT node")
		d.peersCh = make(chan []tracker.DiscoveredPeer, 1)
		d.dht = newDHTSource(d)
		return d
	}

	t.Run("empty lookup result emits nothing to peersCh", func(t *testing.T) {
		fakeAddr := runFakeGetPeersListener(t, []string{})
		d := bootstrapWith(t, fakeAddr)

		d.dht.lookupOnce(ctx)
		assert.Empty(t, d.peersCh)
	})

	t.Run("full peersCh does not block lookup past ctx deadline", func(t *testing.T) {
		want := string([]byte{10, 4, 5, 6, 0x1a, 0xe1})
		fakeAddr := runFakeGetPeersListener(t, []string{want})
		d := bootstrapWith(t, fakeAddr)
		d.dht = newDHTSource(d)

		existing := tracker.DiscoveredPeer{AddrPort: netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 0, 2, 9}), 1)}
		d.peersCh <- []tracker.DiscoveredPeer{existing}

		lookupCtx, lookupCancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer lookupCancel()
		start := time.Now()
		d.dht.lookupOnce(lookupCtx)
		assert.Less(t, time.Since(start), 2*time.Second, "lookupOnce must unblock when ctx expires even with full peersCh")

		select {
		case got := <-d.peersCh:
			assert.Equal(t, []tracker.DiscoveredPeer{existing}, got, "peersCh contents must be untouched when blocked")
		default:
			t.Fatal("peersCh should still hold the pre-existing entry")
		}
	})
}

func TestDHTSourceRunLoopExitsOnContextCancel(t *testing.T) {
	d := newTestDownload(t, 4, 1, piece_store.NewMemStore)
	d.private = false
	d.session.DHT = startDownloadTestDHT(t)
	d.state.Store(uint32(Downloading))
	d.dht = newDHTSource(d)

	d.goBackground(d.dht.runLoop)
	d.cancel()

	done := make(chan struct{})
	go func() {
		d.BackgroundWgWait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("dhtSource.runLoop must exit promptly when download ctx is canceled")
	}
}

func TestDownloadReannounceAlsoSignalsDHT(t *testing.T) {
	d := newTestDownload(t, 4, 1, piece_store.NewMemStore)
	d.state.Store(uint32(Downloading))

	assert.False(t, d.Reannounce(), "inactive tracker chain returns false")
	select {
	case <-d.dht.wakeCh:
	default:
		t.Fatal("Reannounce must still wake DHT source even when tracker returns false")
	}
}
