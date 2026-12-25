// Copyright 2025 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package download

import (
	"fmt"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/samber/lo"

	"neptune/internal/pkg/bm"
	"neptune/internal/proto"
)

// ── Identity ─────────────────────────────────────────────────────────────

func (p *peerImpl) ID() uint64           { return p.id }
func (p *peerImpl) Addr() netip.AddrPort { return p.Address }
func (p *peerImpl) Incoming() bool       { return p.incoming }

// ── Lifecycle ────────────────────────────────────────────────────────────

func (p *peerImpl) Closed() bool          { return p.closed.Load() }
func (p *peerImpl) IsDisconnecting() bool { return p.disconnecting.Load() }
func (p *peerImpl) CloseError() error {
	if err := p.closeErr.Load(); err != nil {
		return *err
	}
	return nil
}

// ── Piece availability ───────────────────────────────────────────────────

func (p *peerImpl) PeerBitmap() *bm.LockFreeBitmap { return p.Bitmap }
func (p *peerImpl) FastBitmap() *bm.LockFreeBitmap { return p.allowFast }
func (p *peerImpl) IsSeed() bool                   { return p.isSeed.Load() }
func (p *peerImpl) PieceCount() uint32             { return uint32(p.Bitmap.Count()) }

// ── Choke / interest state ───────────────────────────────────────────────

func (p *peerImpl) IsChoking() bool               { return p.peerChoking.Load() }
func (p *peerImpl) IsOurChoking() bool            { return p.ourChoking.Load() }
func (p *peerImpl) IsPeerInterested() bool        { return p.peerInterested.Load() }
func (p *peerImpl) IsOurInterested() bool         { return p.ourInterested.Load() }
func (p *peerImpl) IsSnubbed() bool               { return p.snubbed.Load() }
func (p *peerImpl) IsPreferred() bool             { return p.preferred.Load() }
func (p *peerImpl) AllowedFast(index uint32) bool { return p.allowFast.Contains(index) }

func (p *peerImpl) SetOurChoking(v bool) { p.ourChoking.Store(v) }
func (p *peerImpl) SwapOurChoking(oldVal, newVal bool) bool {
	return p.ourChoking.CompareAndSwap(oldVal, newVal)
}
func (p *peerImpl) SetOurInterested(v bool) { p.ourInterested.Store(v) }
func (p *peerImpl) SwapOurInterested(oldVal, newVal bool) bool {
	return p.ourInterested.CompareAndSwap(oldVal, newVal)
}

// ── Timing ───────────────────────────────────────────────────────────────

func (p *peerImpl) ConnectedAt() time.Time   { return p.connectedAt }
func (p *peerImpl) LastUnchokeAt() int64     { return p.lastUnchokeAt.Load() }
func (p *peerImpl) SetLastUnchokeAt(t int64) { p.lastUnchokeAt.Store(t) }

// ── Rates ────────────────────────────────────────────────────────────────

func (p *peerImpl) DownloadRate() int64          { return p.pieceDownloadRate.Status().CurRate }
func (p *peerImpl) UploadRate() int64            { return p.pieceUploadRate.Status().CurRate }
func (p *peerImpl) DownloadTotal() int64         { return p.pieceDownloadRate.Status().Total }
func (p *peerImpl) UpdateDownloadRate(bytes int) { p.pieceDownloadRate.Update(bytes) }
func (p *peerImpl) UpdateUploadRate(bytes int)   { p.pieceUploadRate.Update(bytes) }

// ── Request queue (download side) ────────────────────────────────────────

func (p *peerImpl) OutstandingRequests() int { return p.myRequests.Size() }
func (p *peerImpl) QueueLen() int            { return p.requestQueueLen() }

func (p *peerImpl) SendBlockRequests()    { p.sendBlockRequests() }
func (p *peerImpl) DesiredQueueSize() int { return p.updateDesiredQueueSize() }

// ── Picker integration ───────────────────────────────────────────────────

// pickDebugSnapshot is the outcome of a peer's last pick attempt. The
// scheduling path records it as plain counters, so it never formats a string
// for the debug page.
type pickDebugSnapshot struct {
	Skip        bool
	NumRequests int
	Desired     int
	Outstanding int
	Queued      int
	Claimed     int
	Enqueued    int
}

// pickDebug holds the last snapshot in per-field atomics so recording one costs
// no allocation. The fields race with each other, which is fine for a debug view
// of the last attempt.
type pickDebug struct {
	skip        atomic.Bool
	numRequests atomic.Int64
	desired     atomic.Int64
	outstanding atomic.Int64
	queued      atomic.Int64
	claimed     atomic.Int64
	enqueued    atomic.Int64
}

func (d *pickDebug) store(s pickDebugSnapshot) {
	d.skip.Store(s.Skip)
	d.numRequests.Store(int64(s.NumRequests))
	d.desired.Store(int64(s.Desired))
	d.outstanding.Store(int64(s.Outstanding))
	d.queued.Store(int64(s.Queued))
	d.claimed.Store(int64(s.Claimed))
	d.enqueued.Store(int64(s.Enqueued))
}

func (d *pickDebug) String() string {
	return d.load().String()
}

func (d *pickDebug) load() pickDebugSnapshot {
	return pickDebugSnapshot{
		Skip:        d.skip.Load(),
		NumRequests: int(d.numRequests.Load()),
		Desired:     int(d.desired.Load()),
		Outstanding: int(d.outstanding.Load()),
		Queued:      int(d.queued.Load()),
		Claimed:     int(d.claimed.Load()),
		Enqueued:    int(d.enqueued.Load()),
	}
}

func (s pickDebugSnapshot) String() string {
	if s.Skip {
		return fmt.Sprintf("skip: numReq=%d (desired=%d, myReq=%d, reqQ=%d)",
			s.NumRequests, s.Desired, s.Outstanding, s.Queued)
	}
	return fmt.Sprintf("claimed=%d enqueued=%d", s.Claimed, s.Enqueued)
}

func (p *peerImpl) LastPickDebug() string {
	if p.lastPickAt.Load() == 0 {
		return "-"
	}
	return p.lastPickDebug.String()
}

// LastPickAt returns the unix timestamp of the last SetLastPickDebug call.
func (p *peerImpl) LastPickAt() int64 { return p.lastPickAt.Load() }

func (p *peerImpl) SetLastPickDebug(s pickDebugSnapshot) {
	p.lastPickDebug.store(s)
	p.lastPickAt.Store(time.Now().Unix())
}

// ── Peer requests (upload side) ──────────────────────────────────────────

// peerRequestQueue tracks the upload requests a peer has sent. states and
// pending are guarded by mu; pending is a FIFO so claiming is O(1) instead of
// scanning a map. Canceled requests may remain in pending as tombstones and
// are skipped on claim.
type peerRequestQueue struct {
	states  map[proto.ChunkRequest]uploadRequestState
	pending []proto.ChunkRequest
	head    int
	mu      sync.Mutex
}

func (p *peerImpl) PeerRequestCount() int { return p.peerRequests.count() }

func (p *peerImpl) AddPeerRequest(req proto.ChunkRequest) bool { return p.peerRequests.add(req) }

func (p *peerImpl) ClaimPeerRequest() (proto.ChunkRequest, bool) { return p.peerRequests.claim() }

func (p *peerImpl) ClaimPeerRequests(limit int) []proto.ChunkRequest {
	return p.peerRequests.claimN(limit)
}

func (p *peerImpl) RestorePeerRequest(req proto.ChunkRequest) bool {
	return p.peerRequests.restore(req)
}

func (p *peerImpl) CancelPeerRequest(req proto.ChunkRequest) { p.peerRequests.cancel(req) }

func (q *peerRequestQueue) count() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.states)
}

func (q *peerRequestQueue) clear() {
	q.mu.Lock()
	defer q.mu.Unlock()
	clear(q.states)
	q.pending = nil
	q.head = 0
}

func (q *peerRequestQueue) add(req proto.ChunkRequest) bool {
	q.mu.Lock()
	defer q.mu.Unlock()

	if len(q.states) >= maxRequestQueue {
		return false
	}
	if _, ok := q.states[req]; ok {
		return false
	}
	if q.states == nil {
		q.states = make(map[proto.ChunkRequest]uploadRequestState)
	}
	q.states[req] = uploadRequestPending
	q.pending = append(q.pending, req)
	return true
}

func (q *peerRequestQueue) claim() (proto.ChunkRequest, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.claimLocked()
}

func (q *peerRequestQueue) claimN(limit int) []proto.ChunkRequest {
	if limit <= 0 {
		return nil
	}

	q.mu.Lock()
	defer q.mu.Unlock()

	requests := make([]proto.ChunkRequest, 0, min(limit, len(q.pending)-q.head))
	for len(requests) < limit {
		req, ok := q.claimLocked()
		if !ok {
			break
		}
		requests = append(requests, req)
	}
	return requests
}

func (q *peerRequestQueue) claimLocked() (proto.ChunkRequest, bool) {
	for q.head < len(q.pending) {
		req := q.pending[q.head]
		q.head++
		state, ok := q.states[req]
		if !ok || state != uploadRequestPending {
			continue
		}
		q.states[req] = uploadRequestClaimed
		return req, true
	}
	q.pending = q.pending[:0]
	q.head = 0
	return proto.ChunkRequest{}, false
}

func (q *peerRequestQueue) restore(req proto.ChunkRequest) bool {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.states[req] != uploadRequestClaimed {
		return false
	}
	q.states[req] = uploadRequestPending
	q.pending = append(q.pending, req)
	return true
}

func (q *peerRequestQueue) cancel(req proto.ChunkRequest) {
	q.mu.Lock()
	delete(q.states, req)
	q.mu.Unlock()
}

// complete consumes a claimed request. It reports false when the request was
// canceled or never claimed.
func (q *peerRequestQueue) complete(req proto.ChunkRequest) bool {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.states[req] != uploadRequestClaimed {
		return false
	}
	delete(q.states, req)
	return true
}

// ── Message sending ──────────────────────────────────────────────────────

func (p *peerImpl) SendChoke()   { p.sendEventX(Event{Event: proto.Choke}) }
func (p *peerImpl) SendUnchoke() { p.sendEventX(Event{Event: proto.Unchoke}) }

// ── Transfer tracking ────────────────────────────────────────────────────

func (p *peerImpl) HadTransfer() bool { return p.hadTransfer.Load() }

// ── Read-only metadata ───────────────────────────────────────────────────

func (p *peerImpl) Encrypted() bool     { return p.encrypted }
func (p *peerImpl) DhtEnabled() bool    { return p.dhtEnabled }
func (p *peerImpl) FastExtension() bool { return p.fastExtension }
func (p *peerImpl) SubExtensions() bool { return p.subExtensions }

// ── Debug / info ─────────────────────────────────────────────────────────

func (p *peerImpl) PeerIDString() string { return p.peerID.Load().AsString() }
func (p *peerImpl) UserAgent() string    { return lo.FromPtrOr(p.userAgent.Load(), "") }
func (p *peerImpl) QueueLimit() uint32   { return p.queueLimit.Load() }

// ── Hash-fail punishment ────────────────────────────────────────────────

// OnHashFailed adds pieceIndex to blockedPieces so the picker won't
// select blocks from this piece for this peer again.
func (p *peerImpl) OnHashFailed(pieceIndex uint32) {
	if !p.contributedPieces.Contains(pieceIndex) {
		return
	}
	p.blockedPieces.Set(pieceIndex)
	p.blockedPieceTimestamps.Store(pieceIndex, time.Now())
}

// OnHashPassed removes pieceIndex from blockedPieces.
func (p *peerImpl) OnHashPassed(pieceIndex uint32) {
	if !p.contributedPieces.Contains(pieceIndex) {
		return
	}
	p.blockedPieces.Unset(pieceIndex)
	p.suspectPieces.Unset(pieceIndex)
	p.blockedPieceTimestamps.Delete(pieceIndex)
}

func (p *peerImpl) IsBlocked(pieceIndex uint32) bool {
	return p.blockedPieces.Contains(pieceIndex)
}
func (p *peerImpl) IsBadPiece(pieceIndex uint32) bool {
	return p.suspectPieces.Contains(pieceIndex)
}
func (p *peerImpl) SetBadPiece(pieceIndex uint32) {
	p.suspectPieces.Set(pieceIndex)
}
func (p *peerImpl) BlockedPieceTime(pieceIndex uint32) (time.Time, bool) {
	return p.blockedPieceTimestamps.Load(pieceIndex)
}

// ── Parole mode ──────────────────────────────────────────────────────────

func (p *peerImpl) SetOnParole(v bool) { p.onParole.Store(v) }
func (p *peerImpl) OnParole() bool     { return p.onParole.Load() }
func (p *peerImpl) BlockedCount() int  { return p.blockedPieces.Count() }
func (p *peerImpl) TrustPoints() int32 { return p.trustPoints.Load() }
func (p *peerImpl) AddTrustPoints(delta int32) int32 {
	for {
		old := p.trustPoints.Load()
		newVal := min(max(old+delta, -7), 8)
		if p.trustPoints.CompareAndSwap(old, newVal) {
			return newVal
		}
	}
}
func (p *peerImpl) IncHashFails() int32 { return p.hashFails.Add(1) }
