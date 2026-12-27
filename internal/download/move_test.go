// Copyright 2024 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

//go:build !release

package download

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"neptune/internal/meta"
	"neptune/internal/piece_store"
	"neptune/internal/pkg/bm"
	"neptune/internal/session/store"
)

var errMoveTest = errors.New("move failed")

type moveTestStore struct {
	piece_store.Store
	move func(context.Context, string, piece_store.MoveProgressFunc) error
}

func (s *moveTestStore) Move(ctx context.Context, target string, report piece_store.MoveProgressFunc) error {
	return s.move(ctx, target, report)
}

func TestMoveFailureRestoresStateAndReturnsError(t *testing.T) {
	d := newTestDownload(t, 1, 1, func(info meta.Info) piece_store.PieceStore {
		return &moveTestStore{
			Store: piece_store.NewMemStore(info),
			move: func(context.Context, string, piece_store.MoveProgressFunc) error {
				return errMoveTest
			},
		}
	})

	err := d.RequestMove(t.TempDir())
	require.ErrorIs(t, err, errMoveTest)
	require.Equal(t, Downloading, d.GetState())
	require.Empty(t, d.ErrorMsg())
}

func TestStopCancelsMoveAndKeepsStoppedState(t *testing.T) {
	started := make(chan struct{})
	d := newTestDownload(t, 1, 1, func(info meta.Info) piece_store.PieceStore {
		return &moveTestStore{
			Store: piece_store.NewMemStore(info),
			move: func(ctx context.Context, _ string, report piece_store.MoveProgressFunc) error {
				report(piece_store.MoveProgress{Phase: piece_store.MoveCopying})
				close(started)
				<-ctx.Done()
				return ctx.Err()
			},
		}
	})

	done := make(chan error, 1)
	go func() {
		done <- d.RequestMove(t.TempDir())
	}()
	<-started
	require.NoError(t, d.Stop())
	require.ErrorIs(t, <-done, context.Canceled)
	require.Equal(t, Stopped, d.GetState())
}

func TestAsyncMoveNonBlocking(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	target := t.TempDir()

	d := newTestDownload(t, 1, 1, func(info meta.Info) piece_store.PieceStore {
		return &moveTestStore{
			Store: piece_store.NewMemStore(info),
			move: func(ctx context.Context, _ string, _ piece_store.MoveProgressFunc) error {
				close(started)
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		}
	})

	originalState := d.GetState()
	require.NoError(t, d.AsyncMove(target))
	require.Equal(t, Moving, d.GetState())

	require.Error(t, d.AsyncMove(target))
	require.Equal(t, Moving, d.GetState())

	<-started
	close(release)
	d.BackgroundWgWait()

	require.Equal(t, originalState, d.GetState())
	require.Equal(t, target, d.BasePath())
}

func TestAsyncMoveCancelSurvivesPreviousMoveCleanup(t *testing.T) {
	sessionDir := t.TempDir()
	sessionStore, err := store.Open(sessionDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sessionStore.Close() })

	lockDB, err := sql.Open("sqlite", filepath.Join(sessionDir, "session.db"))
	require.NoError(t, err)
	lockDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = lockDB.Close() })
	lockConn, err := lockDB.Conn(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { _ = lockConn.Close() })
	_, err = lockConn.ExecContext(context.Background(), "BEGIN IMMEDIATE")
	require.NoError(t, err)
	lockHeld := true
	releaseLock := func() {
		if !lockHeld {
			return
		}
		_, err := lockConn.ExecContext(context.Background(), "ROLLBACK")
		require.NoError(t, err)
		lockHeld = false
	}
	t.Cleanup(releaseLock)

	firstMoveReturning := make(chan struct{})
	secondMoveStarted := make(chan struct{})
	secondMoveCanceled := make(chan struct{})
	allowSecondMoveExit := make(chan struct{})
	var allowSecondMoveExitOnce sync.Once
	unblockSecondMove := func() {
		allowSecondMoveExitOnce.Do(func() { close(allowSecondMoveExit) })
	}
	t.Cleanup(unblockSecondMove)

	var moveCalls atomic.Int32
	d := newTestDownload(t, 1, 1, func(info meta.Info) piece_store.PieceStore {
		return &moveTestStore{
			Store: piece_store.NewMemStore(info),
			move: func(ctx context.Context, _ string, _ piece_store.MoveProgressFunc) error {
				switch moveCalls.Add(1) {
				case 1:
					close(firstMoveReturning)
					return nil
				case 2:
					close(secondMoveStarted)
					select {
					case <-ctx.Done():
						close(secondMoveCanceled)
						return ctx.Err()
					case <-allowSecondMoveExit:
						return errMoveTest
					}
				default:
					return errMoveTest
				}
			},
		}
	})
	d.selectedFilesSet = bm.New(uint32(len(d.info.Files)))
	d.selectedFilesSet.Fill()
	d.session.Store = sessionStore

	originalState := d.GetState()
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- d.RequestMove(t.TempDir())
	}()

	<-firstMoveReturning
	require.Eventually(t, func() bool {
		return d.GetState() == originalState
	}, time.Second, time.Millisecond)

	require.NoError(t, d.AsyncMove(t.TempDir()))
	<-secondMoveStarted

	releaseLock()
	require.NoError(t, <-firstDone)
	require.Equal(t, Moving, d.GetState())

	d.CancelMove()
	select {
	case <-secondMoveCanceled:
	case <-time.After(2 * time.Second):
		unblockSecondMove()
		d.BackgroundWgWait()
		t.Fatal("second move was not canceled")
	}

	d.BackgroundWgWait()
	require.Equal(t, originalState, d.GetState())
}

func TestAsyncMoveFailureRestoresState(t *testing.T) {
	d := newTestDownload(t, 1, 1, func(info meta.Info) piece_store.PieceStore {
		return &moveTestStore{
			Store: piece_store.NewMemStore(info),
			move: func(context.Context, string, piece_store.MoveProgressFunc) error {
				return errMoveTest
			},
		}
	})

	originalState := d.GetState()
	originalBasePath := d.BasePath()

	require.NoError(t, d.AsyncMove(t.TempDir()))
	d.BackgroundWgWait()

	require.Equal(t, originalState, d.GetState())
	require.Equal(t, originalBasePath, d.BasePath())
	require.Empty(t, d.ErrorMsg())
}

func TestAsyncMoveInvalidTarget(t *testing.T) {
	d := newTestDownload(t, 1, 1, func(info meta.Info) piece_store.PieceStore {
		return piece_store.NewMemStore(info)
	})

	originalState := d.GetState()
	for _, target := range []string{"", "   ", "\t\n"} {
		require.Error(t, d.AsyncMove(target))
		require.Equal(t, originalState, d.GetState())
	}
}

func TestPruneEmptyDirectories_EmptyDir(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "empty-dir")
	require.NoError(t, os.MkdirAll(dir, 0755))

	err := pruneEmptyDir(dir)
	require.NoError(t, err)

	_, err = os.Stat(dir)
	require.True(t, os.IsNotExist(err), "empty directory should be removed")
}

func TestPruneEmptyDirectories_NonEmptyDir_WithFile(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "non-empty")
	require.NoError(t, os.MkdirAll(dir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "test.txt"), []byte("hello"), 0644))

	err := pruneEmptyDir(dir)
	require.NoError(t, err)

	_, err = os.Stat(dir)
	require.NoError(t, err, "non-empty directory should remain")
	_, err = os.Stat(filepath.Join(dir, "test.txt"))
	require.NoError(t, err, "file in non-empty dir should remain")
}

func TestPruneEmptyDirectories_NestedEmptyDirs(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "a", "b", "c")
	require.NoError(t, os.MkdirAll(dir, 0755))

	err := pruneEmptyDir(dir)
	require.NoError(t, err)

	_, err = os.Stat(dir)
	require.True(t, os.IsNotExist(err), "deepest empty dir should be removed")
}

func TestPruneEmptyDirectories_NonExistentDir(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "does-not-exist")

	err := pruneEmptyDir(dir)
	require.Error(t, err)
}

func TestPruneEmptyDirectories_RemoveFileThenPrune(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "resume", "ab")
	require.NoError(t, os.MkdirAll(dir, 0755))
	f := filepath.Join(dir, "hash.resume")
	require.NoError(t, os.WriteFile(f, []byte("data"), 0644))

	require.NoError(t, os.Remove(f))
	err := pruneEmptyDir(dir)
	require.NoError(t, err)

	_, err = os.Stat(dir)
	require.True(t, os.IsNotExist(err), "directory should be removed after file deleted")
}
