// Copyright 2024 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package download

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"neptune/internal/piece_store"
)

type moveJob struct {
	ctx           context.Context
	cancel        context.CancelFunc
	target        string
	originalState State
	id            uint64
}

func (d *Download) startMove(target string) (moveJob, error) {
	if strings.TrimSpace(target) == "" {
		return moveJob{}, errors.New("move target must not be empty")
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return moveJob{}, err
	}

	transition, err := d.transition(Moving)
	if err != nil {
		return moveJob{}, err
	}
	originalState := transition.from
	d.stateCond.Broadcast()

	ctx, cancel := context.WithCancel(d.ctx)
	d.moveCancelMu.Lock()
	d.moveSeq++
	id := d.moveSeq
	d.moveCancel = cancel
	d.pieceDownloadRate.Reset()
	d.moveCancelMu.Unlock()
	if d.GetState() != Moving {
		cancel()
	}

	return moveJob{target: targetAbs, originalState: originalState, ctx: ctx, cancel: cancel, id: id}, nil
}

func (d *Download) runMove(job moveJob) error {
	finished := false
	defer func() {
		job.cancel()
		d.pieceDownloadRate.Reset()
		d.moveCancelMu.Lock()
		if d.moveSeq == job.id {
			d.moveCancel = nil
		}
		d.moveCancelMu.Unlock()
		if !finished {
			d.finishMove(job.originalState)
		}
	}()

	var copiedBytes int64
	report := func(progress piece_store.MoveProgress) {
		delta := progress.BytesCopied - copiedBytes
		copiedBytes = progress.BytesCopied
		if delta > 0 {
			d.pieceDownloadRate.Update(int(delta))
		}
	}
	if err := d.store.Move(job.ctx, job.target, report); err != nil {
		return err
	}

	d.s.mu.Lock()
	d.s.basePath = job.target
	d.s.downloadDir = job.target
	d.s.mu.Unlock()
	d.finishMove(job.originalState)
	finished = true
	d.saveResume()

	return nil
}

func (d *Download) RequestMove(target string) error {
	job, err := d.startMove(target)
	if err != nil {
		return err
	}
	return d.runMove(job)
}

func (d *Download) AsyncMove(target string) error {
	job, err := d.startMove(target)
	if err != nil {
		return err
	}

	d.goBackground(func() {
		if err := d.runMove(job); err != nil {
			if errors.Is(err, context.Canceled) {
				d.log.Debug().Err(err).Msg("move canceled")
			} else {
				d.log.Error().Err(err).Msg("move failed")
			}
		}
	})
	return nil
}

func (d *Download) CancelMove() {
	d.moveCancelMu.RLock()
	cancel := d.moveCancel
	d.moveCancelMu.RUnlock()
	if cancel != nil {
		cancel()
	}
}

func (d *Download) finishMove(originalState State) {
	d.transitionMu.Lock()
	if State(d.state.Load()) == Moving {
		d.commitStateTransition(Moving, originalState)
	}
	d.transitionMu.Unlock()
	d.stateCond.Broadcast()
}

// PruneEmptyDirectories removes empty parent directories after the given path.
func PruneEmptyDirectories(osDirname string) error {
	return pruneEmptyDir(osDirname)
}

func pruneEmptyDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}

	for _, e := range entries {
		if e.IsDir() {
			sub := filepath.Join(dir, e.Name())
			subErr := pruneEmptyDir(sub)
			if subErr != nil {
				if errors.Is(subErr, fs.ErrNotExist) {
					continue
				}
				return subErr
			}
		}
	}

	entries, err = os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}

	if len(entries) > 0 {
		return nil
	}

	return os.Remove(dir)
}
