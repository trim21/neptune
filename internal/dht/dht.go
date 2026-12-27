// Copyright 2024 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package dht

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
)

const (
	defaultRefreshInterval     = 15 * time.Minute
	defaultMaintenanceInterval = 30 * time.Second
	staleNodeMaxIdle           = 10 * time.Minute
	minLivenessGap             = 5 * time.Second
	candidateQueueSize         = 256
	candidateRepingInterval    = 2 * time.Minute
	candidateRecentLimit       = 1024
	maxBootstrapSeeds          = 32
	bucketsPerRefresh          = 4
)

var defaultBootstrapHosts = []string{
	"router.bittorrent.com:6881",
	"dht.transmissionbt.com:6881",
	"router.utorrent.com:6881",
}

type options struct {
	bootstrapAddrs      []netip.AddrPort
	bootstrapHosts      []string
	queryTimeout        time.Duration
	lookupTimeout       time.Duration
	refreshInterval     time.Duration
	maintenanceInterval time.Duration
	nodeID              NodeID
	useBootstrap        bool
}

type Option func(*options)

// WithBootstrapNodes overrides public bootstrap hosts with explicit node
// addresses (useful for tests and private overlays). An empty list disables
// bootstrap.
func WithBootstrapNodes(nodes ...netip.AddrPort) Option {
	return func(o *options) {
		o.bootstrapAddrs = append([]netip.AddrPort(nil), nodes...)
		o.bootstrapHosts = nil
		o.useBootstrap = len(nodes) > 0
	}
}

func WithoutBootstrap() Option {
	return func(o *options) {
		o.useBootstrap = false
	}
}

func WithNodeID(id NodeID) Option {
	return func(o *options) {
		o.nodeID = id
	}
}

func WithQueryTimeout(d time.Duration) Option {
	return func(o *options) {
		o.queryTimeout = d
	}
}

func WithRefreshInterval(d time.Duration) Option {
	return func(o *options) {
		o.refreshInterval = d
	}
}

// DHT is a BEP 5 Kademlia node over a single UDP PacketConn. Start hands
// exclusive ownership of conn (including Close on shutdown) to the DHT.
type DHT struct {
	ctx                context.Context
	conn               net.PacketConn
	txs                map[string]*pendingTx
	maintenanceCh      chan struct{}
	routing            *routingTable
	tokens             *tokenManager
	storage            *peerStorage
	limiter            *ipRateLimiter
	cancel             context.CancelFunc
	candidates         chan netip.AddrPort
	bootstrapSeedCache []netip.AddrPort
	opts               options
	wg                 sync.WaitGroup
	reannounce         atomic.Int64
	closeOnce          sync.Once
	txMu               sync.Mutex
	bootstrapMu        sync.Mutex
	closed             atomic.Bool
	badPackets         atomic.Uint32
	Port               uint16
	id                 NodeID
}

// Start launches a DHT node on conn. A nil conn returns a non-running instance
// whose methods are all safe no-ops.
func Start(conn net.PacketConn, port uint16, opts ...Option) *DHT {
	o := options{
		bootstrapHosts:      append([]string(nil), defaultBootstrapHosts...),
		queryTimeout:        defaultQueryTimeout,
		lookupTimeout:       defaultLookupTimeout,
		refreshInterval:     defaultRefreshInterval,
		maintenanceInterval: defaultMaintenanceInterval,
		useBootstrap:        true,
	}
	for _, apply := range opts {
		apply(&o)
	}

	// Node IDs default to random rather than BEP 42 IP-bound hashes so multiple
	// local instances sharing 127.0.0.1 can interoperate freely.
	id := o.nodeID
	var zero NodeID
	if id == zero {
		id = randomNodeID()
	}

	if ua, ok := connLocalUDPAddr(conn); ok && ua.Port != 0 {
		port = uint16(ua.Port)
	}

	d := &DHT{
		conn:          conn,
		opts:          o,
		id:            id,
		Port:          port,
		txs:           make(map[string]*pendingTx),
		candidates:    make(chan netip.AddrPort, candidateQueueSize),
		maintenanceCh: make(chan struct{}, 1),
	}
	d.reannounce.Store(int64(defaultReannounceInterval))

	if conn == nil {
		return d
	}

	d.ctx, d.cancel = context.WithCancel(context.Background())
	d.routing = newRoutingTable(d.id)
	d.tokens = newTokenManager()
	d.storage = newPeerStorage()
	d.limiter = newIPRateLimiter(defaultRatePerSec, defaultRateBurst)

	d.wg.Go(d.readLoop)
	d.wg.Go(d.candidateLoop)
	d.wg.Go(d.maintenanceLoop)
	if o.useBootstrap {
		d.wg.Go(d.bootstrapLoop)
	}
	return d
}

func connLocalUDPAddr(conn net.PacketConn) (*net.UDPAddr, bool) {
	if conn == nil || conn.LocalAddr() == nil {
		return nil, false
	}
	ua, ok := conn.LocalAddr().(*net.UDPAddr)
	return ua, ok
}

func (d *DHT) Running() bool {
	return d != nil && d.conn != nil && !d.closed.Load()
}

func (d *DHT) ID() NodeID {
	if d == nil {
		return NodeID{}
	}
	return d.id
}

func (d *DHT) RoutingTableSize() int {
	if d == nil || d.routing == nil {
		return 0
	}
	return d.routing.count()
}

func (d *DHT) ReannounceInterval() time.Duration {
	if d == nil {
		return defaultReannounceInterval
	}
	return jitteredReannounce(time.Duration(d.reannounce.Load()))
}

// Close stops all DHT loops and closes the UDP socket. It is idempotent and
// waits for every goroutine spawned by Start to exit.
func (d *DHT) Close() {
	if d == nil {
		return
	}
	d.closeOnce.Do(func() {
		d.closed.Store(true)
		if d.cancel != nil {
			d.cancel()
		}
		if d.conn != nil {
			_ = d.conn.Close()
		}
	})
	d.wg.Wait()
}

// ConsiderNode schedules an asynchronous ping of addr. Nodes only enter the
// routing table after replying with their node ID. Delivery is non-blocking and
// the queue is bounded, so Port message floods cannot stall peer loops.
func (d *DHT) ConsiderNode(addr netip.AddrPort) {
	if !d.Running() || d.candidates == nil {
		return
	}
	n, ok := normalizeNode(nodeInfo{addr: addr})
	if !ok {
		return
	}
	select {
	case d.candidates <- n.addr:
	default:
	}
}

// GetPeers performs an iterative get_peers lookup for infoHash, announces our
// UDP listening port to the closest token-issuing nodes, and returns discovered
// peer addresses. Returned peers are deduplicated IPv4 endpoints with a
// non-unspecified IP and a non-zero port.
func (d *DHT) GetPeers(ctx context.Context, infoHash [20]byte) ([]netip.AddrPort, error) {
	if !d.Running() {
		return nil, errNotDHTRunning
	}
	res := d.lookup(ctx, NodeID(infoHash), true)
	d.announceToClosest(ctx, infoHash, res.announceNodes)
	return res.peers, nil
}

func (d *DHT) readLoop() {
	buf := make([]byte, maxPacketSize+1)
	for {
		n, raddr, err := d.conn.ReadFrom(buf)
		if err != nil {
			if d.closed.Load() || d.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			select {
			case <-d.ctx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		if n <= 0 || n > maxPacketSize {
			continue
		}
		from, ok := packetAddr(raddr)
		if !ok {
			continue
		}
		if !d.limiter.allow(from.Addr(), time.Now()) {
			continue
		}
		m, err := decodeKRPC(buf[:n])
		if err != nil {
			if d.badPackets.Add(1)%128 == 1 {
				log.Debug().Stringer("addr", from).Msg("dropping malformed krpc packet")
			}
			continue
		}
		if m.y == "q" {
			d.handleQuery(m, from)
		} else {
			d.handleResponse(m, from)
		}
	}
}

func packetAddr(raddr net.Addr) (netip.AddrPort, bool) {
	if raddr == nil {
		return netip.AddrPort{}, false
	}
	if ua, ok := raddr.(*net.UDPAddr); ok {
		ap := ua.AddrPort()
		if ap.IsValid() {
			return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), true
		}
	}
	ap, err := netip.ParseAddrPort(raddr.String())
	if err != nil {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), true
}

func (d *DHT) writeTo(addr netip.AddrPort, packet []byte) {
	if d.conn == nil {
		return
	}
	_, _ = d.conn.WriteTo(packet, udpAddrOf(addr))
}

func (d *DHT) learnSender(id NodeID, from netip.AddrPort) {
	if id == d.id || d.routing == nil {
		return
	}
	d.routing.learnSenderNode(nodeInfo{id: id, addr: from}, time.Now())
	d.signalMaintenance()
}

func (d *DHT) handleQuery(m krpcMsg, from netip.AddrPort) {
	now := time.Now()
	senderID, hasSender := nodeIDFromString(m.a.id)

	switch m.q {
	case "ping":
		if !hasSender {
			d.writeTo(from, encodeErrorReply(m.t, protocolErrorCode, "invalid node id"))
			return
		}
		d.learnSender(senderID, from)
		d.writeTo(from, encodePingReply(m.t, d.id))
	case "find_node":
		target, ok := nodeIDFromString(m.a.target)
		if !hasSender || !ok {
			d.writeTo(from, encodeErrorReply(m.t, protocolErrorCode, "invalid target"))
			return
		}
		d.learnSender(senderID, from)
		d.writeTo(from, encodeFindNodeReply(m.t, d.id, d.routing.nearest(target, kBucketSize)))
	case "get_peers":
		infoHash, ok := nodeIDFromString(m.a.infoHash)
		if !hasSender || !ok {
			d.writeTo(from, encodeErrorReply(m.t, protocolErrorCode, "invalid info hash"))
			return
		}
		d.learnSender(senderID, from)
		token := d.tokens.make(from.Addr(), now)
		if values := d.storage.get(m.a.infoHash, now); len(values) > 0 {
			d.writeTo(from, encodeGetPeersReply(m.t, d.id, token, values, nil))
		} else {
			d.writeTo(from, encodeGetPeersReply(m.t, d.id, token, nil, d.routing.nearest(infoHash, kBucketSize)))
		}
	case "announce_peer":
		if !hasSender {
			d.writeTo(from, encodeErrorReply(m.t, protocolErrorCode, "invalid node id"))
			return
		}
		if _, ok := nodeIDFromString(m.a.infoHash); !ok {
			d.writeTo(from, encodeErrorReply(m.t, protocolErrorCode, "invalid info hash"))
			return
		}
		if !d.tokens.valid([]byte(m.a.token), from.Addr(), now) {
			d.writeTo(from, encodeErrorReply(m.t, protocolErrorCode, "invalid token"))
			return
		}

		var port uint16
		if m.a.hasImplied && m.a.impliedPort != 0 {
			port = from.Port()
		} else {
			if !m.a.hasPort || m.a.port < 1 || m.a.port > 65535 {
				d.writeTo(from, encodeErrorReply(m.t, protocolErrorCode, "invalid port"))
				return
			}
			port = uint16(m.a.port)
		}

		if !d.storage.put(m.a.infoHash, netip.AddrPortFrom(from.Addr().Unmap(), port), now) {
			d.writeTo(from, encodeErrorReply(m.t, protocolErrorCode, "storage full"))
			return
		}
		d.learnSender(senderID, from)
		d.writeTo(from, encodeAnnounceReply(m.t, d.id, int64(defaultReannounceInterval/time.Second)))
	default:
		d.writeTo(from, encodeErrorReply(m.t, methodUnknownCode, "Method Unknown"))
	}
}

func (d *DHT) signalMaintenance() {
	if d.maintenanceCh == nil || d.closed.Load() {
		return
	}
	select {
	case d.maintenanceCh <- struct{}{}:
	default:
	}
}

func (d *DHT) candidateLoop() {
	recent := make(map[netip.AddrPort]time.Time)
	gcTicker := time.NewTicker(time.Minute)
	defer gcTicker.Stop()

	const maxConcurrentPings = 4
	sem := make(chan struct{}, maxConcurrentPings)

	for {
		select {
		case <-d.ctx.Done():
			return
		case now := <-gcTicker.C:
			for addr, ts := range recent {
				if now.Sub(ts) > 10*time.Minute {
					delete(recent, addr)
				}
			}
		case addr := <-d.candidates:
			now := time.Now()
			if last, ok := recent[addr]; ok && now.Sub(last) < candidateRepingInterval {
				continue
			}
			select {
			case sem <- struct{}{}:
			default:
				continue
			}
			if len(recent) >= candidateRecentLimit {
				clear(recent)
			}
			recent[addr] = now

			d.wg.Go(func() {
				defer func() { <-sem }()
				ctx, cancel := context.WithTimeout(d.ctx, d.queryTimeout())
				id, err := d.ping(ctx, addr)
				cancel()
				if err == nil {
					d.routing.addNode(nodeInfo{id: id, addr: addr}, time.Now())
					d.signalMaintenance()
				}
			})
		}
	}
}

func (d *DHT) maintenanceLoop() {
	interval := d.opts.maintenanceInterval
	if interval <= 0 {
		interval = defaultMaintenanceInterval
	}
	if d.opts.refreshInterval > 0 && d.opts.refreshInterval < interval {
		interval = max(d.opts.refreshInterval/2, 100*time.Millisecond)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var lastRefresh, lastLiveness time.Time
	for {
		select {
		case <-d.ctx.Done():
			return
		case now := <-ticker.C:
			d.tokens.rotateIfDue(now)
			d.storage.cleanup(now)
			d.limiter.cleanup(now)
			if now.Sub(lastLiveness) >= minLivenessGap {
				lastLiveness = now
				d.checkLiveness(now)
			}
			if d.opts.refreshInterval > 0 && now.Sub(lastRefresh) >= d.opts.refreshInterval {
				lastRefresh = now
				d.refreshBuckets()
			}
		case <-d.maintenanceCh:
			now := time.Now()
			if now.Sub(lastLiveness) >= minLivenessGap {
				lastLiveness = now
				d.checkLiveness(now)
			}
		}
	}
}

func (d *DHT) checkLiveness(now time.Time) {
	targets := d.routing.markForPing(now, staleNodeMaxIdle, 32)
	type pingResultItem struct {
		err error
		id  NodeID
	}
	for start := 0; start < len(targets) && d.ctx.Err() == nil; start += 8 {
		end := min(start+8, len(targets))
		batch := targets[start:end]
		results := make([]pingResultItem, len(batch))
		var wg sync.WaitGroup
		for i, t := range batch {
			wg.Add(1)
			go func(i int, t nodeInfo) {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(d.ctx, d.queryTimeout())
				id, err := d.ping(ctx, t.addr)
				cancel()
				results[i] = pingResultItem{id: id, err: err}
			}(i, t)
		}
		wg.Wait()
		for i, t := range batch {
			confirmed := results[i].err == nil && results[i].id == t.id
			d.routing.pingResult(t, confirmed, time.Now())
		}
	}
}

func (d *DHT) refreshBuckets() {
	indices := shuffledInts(nonEmptyBucketIndices(d.routing))
	if len(indices) > bucketsPerRefresh {
		indices = indices[:bucketsPerRefresh]
	}
	seen := make(map[int]bool, bucketsPerRefresh)
	for _, idx := range indices {
		seen[idx] = true
	}
	for b := 0; len(indices) < bucketsPerRefresh && b < numRoutingBuckets; b++ {
		if !seen[b] {
			seen[b] = true
			indices = append(indices, b)
		}
	}

	for _, b := range indices {
		if d.ctx.Err() != nil {
			return
		}
		target := randomTargetForBucket(d.id, b)
		ctx, cancel := context.WithTimeout(d.ctx, min(d.lookupTimeout(), 20*time.Second))
		d.findNode(ctx, target)
		cancel()
	}
}

func (d *DHT) bootstrapLoop() {
	backoff := 2 * time.Second
	for {
		if d.ctx.Err() != nil {
			return
		}
		ctx, cancel := context.WithTimeout(d.ctx, d.lookupTimeout())
		ok := d.bootstrapOnce(ctx)
		cancel()
		if ok {
			return
		}

		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
		case <-d.ctx.Done():
			timer.Stop()
			return
		}
		backoff = min(backoff*2, time.Minute)
	}
}

func (d *DHT) bootstrapOnce(ctx context.Context) bool {
	if len(d.bootstrapNodes(ctx)) == 0 {
		return false
	}

	d.findNode(ctx, d.id)
	return true
}

// bootstrapSeedAddrs resolves bootstrap node addresses and caches them so later
// re-bootstraps after routing loss do not need DNS again.
func (d *DHT) bootstrapSeedAddrs(ctx context.Context) []netip.AddrPort {
	d.bootstrapMu.Lock()
	cached := append([]netip.AddrPort(nil), d.bootstrapSeedCache...)
	d.bootstrapMu.Unlock()
	if len(cached) > 0 {
		return cached
	}

	seedAddrs := make([]netip.AddrPort, 0, maxBootstrapSeeds)
	for _, a := range d.opts.bootstrapAddrs {
		if a.IsValid() && a.Port() != 0 {
			seedAddrs = append(seedAddrs, netip.AddrPortFrom(a.Addr().Unmap(), a.Port()))
			if len(seedAddrs) >= maxBootstrapSeeds {
				break
			}
		}
	}

	if len(seedAddrs) == 0 && len(d.opts.bootstrapHosts) > 0 {
		for _, hp := range d.opts.bootstrapHosts {
			host, portStr, err := net.SplitHostPort(hp)
			if err != nil {
				continue
			}
			port64, err := strconv.Atoi(portStr)
			if err != nil || port64 < 1 || port64 > 65535 {
				continue
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				continue
			}
			for _, ip := range ips {
				ap, ok := netip.AddrFromSlice(ip.IP)
				if !ok || !ap.Is4() {
					continue
				}
				seedAddrs = append(seedAddrs, netip.AddrPortFrom(ap.Unmap(), uint16(port64)))
				if len(seedAddrs) >= maxBootstrapSeeds {
					break
				}
			}
			if len(seedAddrs) >= maxBootstrapSeeds {
				break
			}
		}
	}

	if len(seedAddrs) > 0 {
		d.bootstrapMu.Lock()
		d.bootstrapSeedCache = append([]netip.AddrPort(nil), seedAddrs...)
		d.bootstrapMu.Unlock()
	}
	return seedAddrs
}

// bootstrapNodes pings resolved bootstrap seeds, inserts reachable ones into the
// routing table, and returns the reachable node infos for immediate use.
func (d *DHT) bootstrapNodes(ctx context.Context) []nodeInfo {
	seedAddrs := d.bootstrapSeedAddrs(ctx)
	if len(seedAddrs) == 0 {
		return nil
	}

	type seedPing struct {
		addr netip.AddrPort
		id   NodeID
		ok   bool
	}
	results := make([]seedPing, len(seedAddrs))
	var wg sync.WaitGroup
	for i, addr := range seedAddrs {
		wg.Add(1)
		go func(i int, addr netip.AddrPort) {
			defer wg.Done()
			id, err := d.ping(ctx, addr)
			results[i] = seedPing{addr: addr, id: id, ok: err == nil}
		}(i, addr)
	}
	wg.Wait()

	nodes := make([]nodeInfo, 0, len(results))
	for _, r := range results {
		if r.ok {
			n := nodeInfo{id: r.id, addr: r.addr}
			d.routing.addNode(n, time.Now())
			nodes = append(nodes, n)
		}
	}
	if len(nodes) > 0 {
		d.signalMaintenance()
	}
	return nodes
}
