// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package dht

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"neptune/internal/pkg/random"
)

const (
	lookupAlpha               = 3
	maxLookupQueries          = 96
	maxLookupRounds           = 40
	maxLookupStallRounds      = 8
	maxCandidatesPerLookup    = 512
	maxPeersPerLookup         = 2048
	maxAnnounceTargets        = 16
	maxTransactions           = 512
	txIDLen                   = 4
	defaultQueryTimeout       = 3 * time.Second
	defaultLookupTimeout      = 45 * time.Second
	minReannounceInterval     = 5 * time.Minute
	maxReannounceInterval     = 30 * time.Minute
	defaultReannounceInterval = 15 * time.Minute
)

var (
	errTimeout             = errors.New("dht query timeout")
	errTooManyTransactions = errors.New("too many in-flight dht transactions")
)

type pendingTx struct {
	ch   chan krpcMsg
	addr netip.AddrPort
}

type lookupCandidate struct {
	addr     netip.AddrPort
	token    []byte
	id       NodeID
	dist     [20]byte
	queried  bool
	done     bool
	bad      bool
	hasToken bool
}

type announceTarget struct {
	addr  netip.AddrPort
	token []byte
	id    NodeID
	dist  [20]byte
}

type lookupResult struct {
	peers         []netip.AddrPort
	announceNodes []announceTarget
}

type batchQueryResult struct {
	err error
	c   *lookupCandidate
	msg krpcMsg
}

func (d *DHT) queryTimeout() time.Duration {
	if d.opts.queryTimeout > 0 {
		return d.opts.queryTimeout
	}
	return defaultQueryTimeout
}

func (d *DHT) lookupTimeout() time.Duration {
	if d.opts.lookupTimeout > 0 {
		return d.opts.lookupTimeout
	}
	return defaultLookupTimeout
}

func udpAddrOf(addr netip.AddrPort) *net.UDPAddr {
	ip := addr.Addr().Unmap()
	if ip.Is4() {
		v4 := ip.As4()
		return &net.UDPAddr{IP: net.IP(v4[:]), Port: int(addr.Port())}
	}
	return &net.UDPAddr{IP: net.IP(ip.AsSlice()), Port: int(addr.Port())}
}

func (d *DHT) transact(ctx context.Context, addr netip.AddrPort, encode func(tid string) []byte) (krpcMsg, error) {
	if d.ctx == nil || d.ctx.Err() != nil || d.conn == nil || d.closed.Load() {
		return krpcMsg{}, errNotDHTRunning
	}
	addr = netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
	if !addr.IsValid() || addr.Port() == 0 {
		return krpcMsg{}, errInvalidPacket
	}

	var tid string
	var tx *pendingTx
	d.txMu.Lock()
	for range 20 {
		candidate := string(random.Bytes(txIDLen))
		if _, exists := d.txs[candidate]; exists {
			continue
		}
		if len(d.txs) >= maxTransactions {
			d.txMu.Unlock()
			return krpcMsg{}, errTooManyTransactions
		}
		tid = candidate
		tx = &pendingTx{ch: make(chan krpcMsg, 1), addr: addr}
		d.txs[tid] = tx
		break
	}
	d.txMu.Unlock()

	if tx == nil {
		return krpcMsg{}, errTooManyTransactions
	}
	defer func() {
		d.txMu.Lock()
		delete(d.txs, tid)
		d.txMu.Unlock()
	}()

	if _, err := d.conn.WriteTo(encode(tid), udpAddrOf(addr)); err != nil {
		return krpcMsg{}, err
	}

	timer := time.NewTimer(d.queryTimeout())
	defer timer.Stop()

	select {
	case msg := <-tx.ch:
		if msg.y == "e" {
			return krpcMsg{}, remoteError(msg.errCode, msg.errMsg)
		}
		return msg, nil
	case <-timer.C:
		return krpcMsg{}, errTimeout
	case <-ctx.Done():
		return krpcMsg{}, ctx.Err()
	case <-d.ctx.Done():
		return krpcMsg{}, d.ctx.Err()
	}
}

func (d *DHT) handleResponse(m krpcMsg, from netip.AddrPort) {
	from = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())

	d.txMu.Lock()
	tx, ok := d.txs[m.t]
	if ok && tx.addr == from {
		delete(d.txs, m.t)
	} else {
		ok = false
	}
	d.txMu.Unlock()

	if ok {
		tx.ch <- m
	}
}

func (d *DHT) ping(ctx context.Context, addr netip.AddrPort) (NodeID, error) {
	msg, err := d.transact(ctx, addr, func(tid string) []byte {
		return encodePingQuery(tid, d.id)
	})
	if err != nil {
		return NodeID{}, err
	}
	id, ok := nodeIDFromString(msg.rID)
	if !ok {
		return NodeID{}, errInvalidPacket
	}
	return id, nil
}

func (d *DHT) announce(ctx context.Context, addr netip.AddrPort, infoHash [20]byte, token []byte) (int64, error) {
	msg, err := d.transact(ctx, addr, func(tid string) []byte {
		return encodeAnnounceQuery(tid, d.id, infoHash, d.Port, token, false)
	})
	if err != nil {
		return 0, err
	}
	return msg.reannounce, nil
}

// lookup runs an iterative find_node (collectPeers=false) or get_peers
// (collectPeers=true) search around target. Only the coordinator goroutine
// touches shortlist state; batch workers only run transact and send one result
// into a buffered channel, so shutdown or timeout never leaks goroutines.
func (d *DHT) lookup(ctx context.Context, target NodeID, collectPeers bool) lookupResult {
	ctx, cancel := context.WithTimeout(ctx, d.lookupTimeout())
	defer cancel()

	byID := make(map[NodeID]*lookupCandidate)
	byAddr := make(map[netip.AddrPort]*lookupCandidate)
	cands := make([]*lookupCandidate, 0, kBucketSize)
	peerSet := make(map[netip.AddrPort]struct{})

	addCandidate := func(n nodeInfo) bool {
		n, ok := normalizeNode(n)
		if !ok || n.id == d.id {
			return false
		}
		if _, exists := byID[n.id]; exists {
			return false
		}
		if _, exists := byAddr[n.addr]; exists {
			return false
		}
		if len(byID) >= maxCandidatesPerLookup {
			return false
		}
		lc := &lookupCandidate{id: n.id, addr: n.addr, dist: xorDistance(target, n.id)}
		byID[n.id] = lc
		byAddr[n.addr] = lc
		cands = append(cands, lc)
		return true
	}

	for _, n := range d.routing.nearest(target, kBucketSize) {
		addCandidate(n)
	}
	if len(cands) == 0 && d.opts.useBootstrap {
		for _, n := range d.bootstrapNodes(ctx) {
			addCandidate(n)
		}
	}

	infoHash := [20]byte(target)
	stallRounds := 0
	totalSent := 0

	for round := 0; round < maxLookupRounds && totalSent < maxLookupQueries && ctx.Err() == nil; round++ {
		slices.SortFunc(cands, func(a, b *lookupCandidate) int {
			if c := bytes.Compare(a.dist[:], b.dist[:]); c != 0 {
				return c
			}
			return bytes.Compare(a.id[:], b.id[:])
		})

		doneDists := make([][20]byte, 0, kBucketSize)
		batch := make([]*lookupCandidate, 0, lookupAlpha)
		for _, c := range cands {
			if c.done && !c.bad {
				doneDists = append(doneDists, c.dist)
			}
			if !c.queried && len(batch) < lookupAlpha {
				batch = append(batch, c)
			}
		}

		if len(doneDists) >= kBucketSize {
			slices.SortFunc(doneDists, func(a, b [20]byte) int { return bytes.Compare(a[:], b[:]) })
			kth := doneDists[kBucketSize-1]
			hasCloserUnqueried := false
			for _, c := range cands {
				if !c.queried && bytes.Compare(c.dist[:], kth[:]) < 0 {
					hasCloserUnqueried = true
					break
				}
			}
			if !hasCloserUnqueried {
				break
			}
		}

		if len(batch) == 0 {
			break
		}

		remaining := maxLookupQueries - totalSent
		if len(batch) > remaining {
			batch = batch[:remaining]
		}
		totalSent += len(batch)

		results := make(chan batchQueryResult, len(batch))
		for _, c := range batch {
			c.queried = true
			go func(c *lookupCandidate) {
				msg, err := d.transact(ctx, c.addr, func(tid string) []byte {
					if collectPeers {
						return encodeGetPeersQuery(tid, d.id, infoHash)
					}
					return encodeFindNodeQuery(tid, d.id, target)
				})
				results <- batchQueryResult{c: c, msg: msg, err: err}
			}(c)
		}

		batchSuccess, batchNew := 0, 0
		for range batch {
			res := <-results
			c := res.c
			if res.err != nil || res.msg.y != "r" {
				c.bad = true
				continue
			}
			respID, ok := nodeIDFromString(res.msg.rID)
			if !ok {
				c.bad = true
				continue
			}
			c.done = true
			c.bad = false
			batchSuccess++

			d.routing.addNode(nodeInfo{id: respID, addr: c.addr}, time.Now())
			d.signalMaintenance()

			for _, n := range res.msg.nodes {
				if addCandidate(n) {
					batchNew++
				}
			}

			if collectPeers {
				for _, v := range res.msg.values {
					if len(peerSet) >= maxPeersPerLookup {
						break
					}
					addr, ok := decodeCompactValue(v)
					if !ok || addr.Addr().IsUnspecified() {
						continue
					}
					peerSet[addr] = struct{}{}
				}
			}
			if len(res.msg.token) > 0 {
				c.token = res.msg.token
				c.hasToken = true
			}
		}

		if batchSuccess == 0 && batchNew == 0 {
			stallRounds++
			if stallRounds >= maxLookupStallRounds {
				break
			}
		} else {
			stallRounds = 0
		}
	}

	out := lookupResult{
		peers: make([]netip.AddrPort, 0, len(peerSet)),
	}
	for p := range peerSet {
		out.peers = append(out.peers, p)
	}
	slices.SortFunc(out.peers, func(a, b netip.AddrPort) int { return a.Compare(b) })

	for _, c := range cands {
		if c.done && !c.bad && c.hasToken {
			out.announceNodes = append(out.announceNodes, announceTarget{
				id:    c.id,
				addr:  c.addr,
				dist:  c.dist,
				token: c.token,
			})
		}
	}
	slices.SortFunc(out.announceNodes, func(a, b announceTarget) int {
		return bytes.Compare(a.dist[:], b.dist[:])
	})
	if len(out.announceNodes) > maxAnnounceTargets {
		out.announceNodes = out.announceNodes[:maxAnnounceTargets]
	}
	return out
}

func (d *DHT) findNode(ctx context.Context, target NodeID) {
	_ = d.lookup(ctx, target, false)
}

func (d *DHT) announceToClosest(ctx context.Context, infoHash [20]byte, targets []announceTarget) {
	const batchSize = 8
	for start := 0; start < len(targets) && ctx.Err() == nil; start += batchSize {
		end := min(start+batchSize, len(targets))
		var wg sync.WaitGroup
		for _, t := range targets[start:end] {
			wg.Add(1)
			go func(t announceTarget) {
				defer wg.Done()
				reannounce, err := d.announce(ctx, t.addr, infoHash, t.token)
				if err == nil && reannounce > 0 {
					sec := reannounce * int64(time.Second)
					clamped := min(max(time.Duration(sec), minReannounceInterval), maxReannounceInterval)
					d.reannounce.Store(int64(clamped))
				}
			}(t)
		}
		wg.Wait()
	}
}

func jitteredReannounce(base time.Duration) time.Duration {
	if base < minReannounceInterval || base > maxReannounceInterval {
		base = defaultReannounceInterval
	}
	spread := int64(base) / 10
	jitter := rand.Int64N(2*spread+1) - spread
	v := base + time.Duration(jitter)
	return min(max(v, minReannounceInterval), maxReannounceInterval)
}
