// Copyright 2024 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package download

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.uber.org/atomic"

	"neptune/internal/client/tracker"
	"neptune/internal/meta"
	"neptune/internal/piece_store"
	"neptune/internal/pkg/bm"
	"neptune/internal/pkg/empty"
	"neptune/internal/pkg/flowrate"
	"neptune/internal/pkg/gsync"
	"neptune/internal/pkg/ratelimit"
	"neptune/internal/proto"
	"neptune/internal/session"
)

const defaultBlockSize = meta.DefaultBlockSize

type State uint8

const (
	Downloading        State = 1
	PendingDownloading State = 2
	Seeding            State = 3
	Checking           State = 4
	Stopped            State = 5
	Moving             State = 6
	Error              State = 7
)

func (i State) String() string {
	switch i {
	case Stopped:
		return "Stopped"
	case Downloading:
		return "Downloading"
	case PendingDownloading:
		return "PendingDownloading"
	case Seeding:
		return "Seeding"
	case Checking:
		return "Checking"
	case Moving:
		return "Moving"
	case Error:
		return "Error"
	default:
		return "State(" + strconv.FormatUint(uint64(i), 10) + ")"
	}
}

type TransitionError struct {
	From State
	To   State
}

type stateTransition struct {
	from    State
	to      State
	changed bool
}

func (e *TransitionError) Error() string {
	if msg := e.userMessage(); msg != "" {
		return msg
	}
	return fmt.Sprintf("invalid state transition from %s to %s", e.From, e.To)
}

func (e *TransitionError) userMessage() string {
	switch {
	case e.From == Moving && e.To == Moving:
		return "torrent is already being moved"
	case e.From == Moving && e.To == Checking:
		return "torrent is being moved, cannot recheck"
	case e.From == Checking && e.To == Moving:
		return "torrent is being rechecked, cannot move"
	case e.From == Checking && e.To == Checking:
		return "torrent is already being rechecked"
	}
	return ""
}

func (d *Download) transition(to State) (stateTransition, error) {
	d.transitionMu.Lock()
	defer d.transitionMu.Unlock()

	old := State(d.state.Load())
	result := stateTransition{from: old, to: to}
	if old == to {
		// Checking and Moving are exclusive operations, not idempotent states.
		if old == Moving || old == Checking {
			return result, &TransitionError{From: old, To: to}
		}
		return result, nil
	}
	if !validTransition(old, to) {
		return result, &TransitionError{From: old, To: to}
	}

	d.commitStateTransition(old, to)
	result.changed = true
	return result, nil
}

func stateWantsPicker(s State) bool {
	return s == Downloading || s == PendingDownloading
}

// commitStateTransition publishes the new state and starts terminal cleanup.
// Caller must hold transitionMu.
func (d *Download) commitStateTransition(from, to State) {
	// Picker lifetime tracks response-accepting download states. Create before
	// publishing the state so the request gate never opens with a nil picker.
	if stateWantsPicker(to) && !d.isComplete() && d.picker.Load() == nil {
		d.picker.Store(d.newPiecePicker())
	}

	d.state.Store(uint32(to))

	if (from != Downloading && from != Seeding) && (to == Downloading || to == Seeding) {
		// Wake the connect loop so a resumed download does not have to wait
		// for the next peer-intake event or periodic tick. Peers disconnect
		// themselves via the keepalive check once the download turns inactive.
		d.signalConnect()
	}

	fromAcceptsResponses := from == Downloading || from == PendingDownloading
	toAcceptsResponses := to == Downloading || to == PendingDownloading
	if fromAcceptsResponses && !toAcceptsResponses {
		d.picker.Load().ReleaseAllClaims()
		d.clearPeerDownloadRequests()
	}

	if !stateWantsPicker(to) {
		// Detach the picker in non-downloading states so its block arrays and
		// claim map buckets can be GC'd. Late releases or responses remain safe
		// because PiecePicker methods tolerate nil receivers.
		d.picker.Load().ReleaseAllClaims()
		d.picker.Store(nil)
	}

	d.syncTrackerState(to)
}

// syncTrackerState keeps the tracker announce chain in sync with the
// download's lifecycle. It is the single place that translates state
// transitions into tracker events, so every transition path (Start/Stop,
// recheck, file-priority changes, errors, moves) is covered without each
// caller having to remember to notify the tracker.
//
// PendingDownloading, Checking and Moving are transient or queueing states
// that deliberately leave the chain untouched.
//
// completed is NOT derived here: it is only sent explicitly by
// finalizeDownloadCompletion, because "data verified complete" (resume,
// manual recheck, file-priority changes) must not emit completed.
func (d *Download) syncTrackerState(to State) {
	switch to {
	case Stopped, Error:
		if d.tracker.IsActive() {
			d.tracker.Announce(tracker.EventStopped)
		}
	case Downloading, Seeding:
		if !d.tracker.IsActive() {
			d.tracker.Start(0)
		}
	}
}

func (d *Download) clearPeerDownloadRequests() {
	if d.peerList == nil {
		return
	}
	d.peerList.Range(func(_ uint64, p Peer) bool {
		p.ClearDownloadRequests()
		return true
	})
}

func validTransition(from, to State) bool {
	switch from {
	case Stopped:
		return to == Downloading || to == Seeding || to == Checking || to == Moving
	case Downloading:
		return to == Stopped || to == Seeding || to == Error || to == Checking || to == Moving || to == PendingDownloading
	case PendingDownloading:
		return to == Downloading || to == Seeding || to == Stopped || to == Checking || to == Error
	case Seeding:
		return to == Downloading || to == Stopped || to == Error || to == Checking || to == Moving
	case Checking:
		return to == Downloading || to == Seeding || to == Error
	case Moving:
		return to == Downloading || to == Seeding || to == Stopped || to == Error
	case Error:
		return to == Checking
	}
	return false
}

// Download manage a download task
// ctx should be canceled when torrent is removed, not stopped.
type Download struct {
	log                    zerolog.Logger
	AddAt                  time.Time
	ctx                    context.Context
	store                  piece_store.PieceStore        // Never nil.
	comment                atomic.String                 // local override; empty means use metainfo
	picker                 atomic.Pointer[PiecePicker]   // non-nil only while Downloading or PendingDownloading with missing pieces
	session                *session.Session              // Never nil.
	pieceDownloadRate      *flowrate.Monitor             // Never nil.
	ioDownloadRate         *flowrate.Monitor             // Never nil.
	pieceUploadRate        *flowrate.Monitor             // Never nil.
	resChan                chan chunkSubmit              // Never nil.
	uploadLimiter          *ratelimit.Limiter            // Never nil.
	peersCh                chan []tracker.DiscoveredPeer // Never nil.
	peerList               *peerList                     // Never nil.
	stateCond              *gsync.Cond                   // Never nil.
	connectSignal          chan struct{}                 // Never nil in real downloads.
	downloadLimiter        *ratelimit.Limiter            // Never nil.
	err                    atomic.Pointer[error]         // nil unless download enters Error state
	cancel                 context.CancelFunc            // Never nil after New().
	scheduleResponseSignal chan empty.Empty              // Never nil.
	tracker                *tracker.Trackers             // Never nil.
	completedBm            *bm.Bitmap                    // Never nil.
	missingBm              *bm.LockFreeBitmap            // Never nil.
	wantedBm               *bm.Bitmap                    // Never nil.
	selectedFilesSet       *bm.Bitmap                    // Never nil.
	corruptedPieces        map[uint32]int                // Never nil.
	moveCancel             context.CancelFunc            // nil unless a move operation is in progress
	s                      downloadState
	info                   meta.Info
	backgroundWg           sync.WaitGroup
	unchokeSlotIdx         int
	wastedDupe             atomic.Int64
	completedAt            atomic.Int64
	state                  atomic.Uint32
	downloaded             atomic.Int64
	pendingBytes           atomic.Int64
	corrupted              atomic.Int64
	uploaded               atomic.Int64
	wastedStale            atomic.Int64
	peerSeeds              atomic.Int64
	uploadAtStart          int64
	// completed is the amount of data for wanted pieces that have passed
	// hash verification. Used for UI progress display and tracker 'left'
	// calculation. Since unselected pieces are never downloaded,
	// totalSize - completed gives the correct bytes-left value for
	// partial downloads (rtorrent-aligned behavior, BEP 0003/0021).
	completed          atomic.Int64
	peerLeechers       atomic.Int64
	piecePickStrategy  atomic.Uint32
	downloadAtStart    int64
	selectedSize       atomic.Int64
	unchokeCycleOffset int
	queueWeight        atomic.Int64
	completedOnce      atomic.Bool
	uploadBacklog      atomic.Bool // upload requests restored after a full pool queue, waiting for a retry sweep
	moveCancelMu       sync.RWMutex
	transitionMu       sync.Mutex
	corruptedPiecesMu  sync.Mutex
	normalChunkLen     uint32
	bitfieldSize       uint32
	peerID             proto.PeerID
	private            bool
}

// chunkSubmit wraps a chunk response with the peer that sent it, allowing
// handleRes to record contributions at reception time instead of in the peer.
type chunkSubmit struct {
	res    *proto.ChunkResponse
	peerID uint64
	claim  BlockClaim
}

// downloadState groups mutable fields that must be accessed under s.mu.
type downloadState struct {
	custom      map[string]string
	basePath    string
	downloadDir string
	tags        []string
	mu          sync.RWMutex
}

func (d *Download) GetState() State {
	return State(d.state.Load())
}

// HasState returns true when the download is in exactly the given state.
func (d *Download) HasState(state State) bool {
	return d.GetState() == state
}

// IsDownloading returns true when the download is Downloading or PendingDownloading.
func (d *Download) IsDownloading() bool {
	s := d.GetState()
	return s == Downloading || s == PendingDownloading
}

// IsActive returns true when the download is Downloading or Seeding (actively transferring data).
func (d *Download) IsActive() bool {
	s := d.GetState()
	return s == Downloading || s == Seeding
}

// IsAlive returns true when the download is in a running state (Downloading/Seeding/PendingDownloading).
func (d *Download) IsAlive() bool {
	s := d.GetState()
	return s == Downloading || s == Seeding || s == PendingDownloading
}

// IsActiveDownloading returns true when the download is in Downloading state (not PendingDownloading, not Seeding).
func (d *Download) IsActiveDownloading() bool {
	return d.GetState() == Downloading
}

// signalConnect wakes the per-download connection loop so it dispatches
// another candidate. Any event that may free up a connection opportunity
// (new peers, a closed connection, a state change) calls this. No-op for
// downloads constructed without a connectSignal (unit tests).
func (d *Download) signalConnect() {
	if d.connectSignal == nil {
		return
	}
	select {
	case d.connectSignal <- struct{}{}:
	default:
	}
}

// occupiedConnectionCount includes incoming connections and every outbound
// connection from candidate selection through peer shutdown.
func (d *Download) occupiedConnectionCount() int {
	return d.peerList.connectionCount()
}

// QueueWeight returns the queue priority weight (higher = higher priority).
func (d *Download) QueueWeight() int {
	return int(d.queueWeight.Load())
}

// SetQueueWeight sets the queue priority weight.
func (d *Download) SetQueueWeight(w int) {
	d.queueWeight.Store(int64(w))
}

// DownloadRate returns the current EMA download rate in bytes/sec.
func (d *Download) DownloadRate() int64 {
	return d.pieceDownloadRate.Status().CurRate
}

var ErrTorrentNotFound = errors.New("torrent not found")

func (d *Download) ErrorMsg() string {
	if e := d.err.Load(); e != nil {
		return (*e).Error()
	}
	return ""
}

// if download encounter an error must stop downloading/uploading.
func (d *Download) setError(err error) {
	d.log.Error().Err(err).Msg("setError")

	// Never panic on the error value itself. PieceStore normalizes truncated
	// reads to io.ErrUnexpectedEOF, but defensive handling here keeps any
	// stray io.EOF from a future code path from crashing the whole process.

	d.err.Store(&err)
	if _, err := d.transition(Error); err != nil {
		d.log.Warn().Err(err).Msg("failed to transition state in setError")
	}
}

func (d *Download) isFileSelected(fileIndex int) bool {
	return d.selectedFilesSet.Contains(uint32(fileIndex))
}

// hasSelectedFiles returns true if the piece touches at least one selected file.
func (d *Download) hasSelectedFiles(pieceIndex uint32) bool {
	for chunk := range d.info.PieceFileChunks(pieceIndex) {
		if d.selectedFilesSet.Contains(uint32(chunk.FileIndex)) {
			return true
		}
	}
	return false
}

func (d *Download) SelectedSize() int64 {
	return d.selectedSize.Load()
}

// rebuildWantedState rebuilds wantedBm, selectedSize, and syncs missingBm
// after selectedFilesSet changes. Must be called under d.s.mu.
func (d *Download) rebuildWantedState() {
	d.buildWantedBmUnsafe()
	d.selectedSize.Store(d.computeSelectedSizeUnsafe())
	d.setMissingFromWantedSync()
	d.completed.Store(d.computeCompletedUnsafe())
}

// buildWantedBmUnsafe rebuilds d.wantedBm from selectedFilesSet.
// Must be called under d.s.mu.
func (d *Download) buildWantedBmUnsafe() {
	if d.selectedFilesSet.Count() == uint32(len(d.info.Files)) {
		d.wantedBm.Fill()
		return
	}
	d.wantedBm.Clear()
	for i := range d.info.NumPieces {
		if d.hasSelectedFiles(i) {
			d.wantedBm.Set(i)
		}
	}
}

func (d *Download) computeSelectedSizeUnsafe() int64 {
	done := int64(d.wantedBm.Count()) * d.info.PieceLength
	if d.wantedBm.Contains(d.info.NumPieces - 1) {
		done = done - d.info.PieceLength + d.info.LastPieceSize
	}
	return done
}

// computeCompletedUnsafe returns completed bytes for wanted pieces only.
// Must be called under d.s.mu.
func (d *Download) computeCompletedUnsafe() int64 {
	if d.selectedFilesSet.Count() == uint32(len(d.info.Files)) {
		done := int64(d.completedBm.Count()) * d.info.PieceLength
		if d.completedBm.Contains(d.info.NumPieces - 1) {
			done = done - d.info.PieceLength + d.info.LastPieceSize
		}
		return done
	}
	done := int64(d.completedBm.WithAnd(d.wantedBm).Count()) * d.info.PieceLength
	if d.completedBm.Contains(d.info.NumPieces-1) && d.wantedBm.Contains(d.info.NumPieces-1) {
		done = done - d.info.PieceLength + d.info.LastPieceSize
	}
	return done
}

// isComplete reports whether all wanted pieces are downloaded and verified.
func (d *Download) isComplete() bool {
	return d.missingBm.Count() == 0
}

// setMissingFromWantedSync syncs missingBm to wantedBm & ~completedBm.
// Must be called after any bulk change to completedBm or wantedBm that isn't
// covered by individual Set/Unset calls (e.g. OR, Fill, Clear, or wantedBm changes).
func (d *Download) setMissingFromWantedSync() {
	d.missingBm.Clear()
	d.wantedBm.Range(func(i uint32) {
		if !d.completedBm.Contains(i) {
			d.missingBm.Set(i)
		}
	})
}

func (d *Download) peerSeedLeecherCounts() (seeds, leechers int) {
	return int(d.peerSeeds.Load()), int(d.peerLeechers.Load())
}

// recalcPeerCounts iterates all connected peers and refreshes the cached seed/leecher counters.
func (d *Download) recalcPeerCounts() {
	var seeds, leechers int64
	d.peerList.Range(func(_ uint64, p Peer) bool {
		if p.IsSeed() {
			seeds++
		} else {
			leechers++
		}
		return true
	})
	d.peerSeeds.Store(seeds)
	d.peerLeechers.Store(leechers)
}
