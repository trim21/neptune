// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

//go:build (windows && (amd64 || arm64)) || (darwin && (amd64 || arm64)) || (linux && (amd64 || arm64))

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/trim21/errgo"

	"neptune/internal/client"
	"neptune/internal/meta"
	"neptune/internal/metainfo"
)

func newSeedCmd() *cobra.Command {
	var skipHashCheck bool
	cmd := &cobra.Command{
		Use:   "seed <torrent-file> <data-path>",
		Short: "Seed one torrent in the foreground using a temporary session",
		Args:  cobra.ExactArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			return runSeed(args, skipHashCheck)
		},
	}
	cmd.Flags().BoolVar(&skipHashCheck, "skip-hash-check", false, "skip piece hash check and only verify file sizes match torrent metadata")
	return cmd
}

func runSeed(args []string, skipHashCheck bool) error {
	torrentPath := args[0]
	dataPath := args[1]
	debug := viper.GetBool("debug")

	// Read config from the normal config location, but keep all session state in a fresh temp dir.
	configSessionPath := mustGetSessionPath()

	tempSessionPath, err := os.MkdirTemp("", "neptune-seed-*")
	if err != nil {
		return errgo.Wrap(err, "failed to create temporary session directory")
	}
	defer func() {
		if rmErr := os.RemoveAll(tempSessionPath); rmErr != nil {
			log.Warn().Err(rmErr).Str("path", tempSessionPath).Msg("failed to remove temporary session directory")
		}
	}()

	createSessionDirectory(tempSessionPath)
	setupLogger(tempSessionPath)

	origLogger := log.Logger
	interactive := isInteractiveStdout()
	var logBuf *seedLogBuffer
	if interactive {
		logBuf = &seedLogBuffer{}
		log.Logger = origLogger.Output(logBuf)
		defer func() { log.Logger = origLogger }()
	}

	cfg, err := loadConfig(configSessionPath)
	if err != nil {
		return errgo.Wrap(err, "failed to load config")
	}

	initResourceLimit()

	signalChan := make(chan os.Signal, 1)
	signal.Notify(signalChan, syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM)
	defer signal.Stop(signalChan)

	raw, err := os.ReadFile(torrentPath)
	if err != nil {
		return errgo.Wrap(err, "failed to read torrent file")
	}
	m, err := metainfo.Load(raw)
	if err != nil {
		return errgo.Wrap(err, "failed to parse torrent file")
	}
	info, err := meta.FromTorrent(*m)
	if err != nil {
		return errgo.Wrap(err, "failed to parse torrent info")
	}

	basePath, err := resolveSeedBasePath(info, dataPath)
	if err != nil {
		return err
	}

	app := client.New(cfg, tempSessionPath, debug)
	if startErr := app.Start(); startErr != nil {
		app.Shutdown()
		return errgo.Wrap(startErr, "failed to start client")
	}
	defer app.Shutdown()

	if addErr := app.AddTorrent(raw, m, info, basePath, nil, nil, nil, skipHashCheck); addErr != nil {
		return errgo.Wrap(addErr, "failed to add torrent")
	}

	err = runSeedLoop(app, info, basePath, logBuf, interactive, signalChan)
	if interactive {
		log.Logger = origLogger
	}
	if err != nil {
		return err
	}

	log.Info().Str("info_hash", info.Hash.Hex()).Msg("seed stopped")
	return nil
}

// seedBasePathCandidates returns candidate base directories in priority order.
// A base directory B resolves every torrent file as filepath.Join(B, f.Path).
func seedBasePathCandidates(info meta.Info, dataPath string) []string {
	base := filepath.Clean(dataPath)
	candidates := []string{
		base,
		filepath.Join(base, meta.SafePathComponent(info.Name)),
	}

	// Also allow passing the full file path directly for a single-file torrent.
	if len(info.Files) == 1 && filepath.Base(base) == info.Files[0].Path {
		candidates = append(candidates, filepath.Dir(base))
	}

	out := make([]string, 0, len(candidates))
	for _, dir := range candidates {
		if !slices.Contains(out, dir) {
			out = append(out, dir)
		}
	}

	return out
}

func checkBasePathFiles(basePath string, info meta.Info) error {
	for _, f := range info.Files {
		p := filepath.Join(basePath, f.Path)
		st, err := os.Stat(p)
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("%q is not a regular file", p)
		}
		if st.Size() != f.Length {
			return fmt.Errorf("%q size mismatch: expected %d, got %d", p, f.Length, st.Size())
		}
	}

	return nil
}

// resolveSeedBasePath picks the first candidate base directory whose files all exist
// with matching sizes. Probing with os.Stat only avoids initCheck preallocating empty
// files into a wrong candidate directory before falling back to the next candidate.
func resolveSeedBasePath(info meta.Info, dataPath string) (string, error) {
	candidates := seedBasePathCandidates(info, dataPath)
	tried := make([]string, 0, len(candidates))

	for _, dir := range candidates {
		if err := checkBasePathFiles(dir, info); err != nil {
			tried = append(tried, fmt.Sprintf("%s (%s)", dir, err))
			continue
		}
		return dir, nil
	}

	return "", fmt.Errorf("no matching data path found, tried: %s", strings.Join(tried, "; "))
}

func isInteractiveStdout() bool {
	if viper.GetBool("log-json") || os.Getenv("TERM") == "dumb" {
		return false
	}
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

type seedLogBuffer struct {
	lines   []string
	pending []byte
	mu      sync.Mutex
}

func (b *seedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.pending = append(b.pending, p...)
	for {
		i := bytes.IndexByte(b.pending, '\n')
		if i < 0 {
			break
		}
		b.addLineLocked(b.pending[:i])
		b.pending = b.pending[i+1:]
	}

	if len(b.pending) == 0 {
		b.pending = b.pending[:0]
	} else if cap(b.pending) > 64*1024 && len(b.pending) < cap(b.pending)/2 {
		b.pending = bytes.Clone(b.pending)
	}

	return len(p), nil
}

func (b *seedLogBuffer) addLineLocked(raw []byte) {
	var entry struct {
		Level   string `json:"level"`
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(raw, &entry) != nil {
		return
	}

	msg := entry.Message
	if entry.Error != "" {
		msg += ": " + entry.Error
	}

	b.lines = append(b.lines, fmt.Sprintf("%s %-4s %s", time.Now().Format("15:04:05"), strings.ToUpper(entry.Level), msg))
	if len(b.lines) > 4 {
		b.lines = b.lines[len(b.lines)-4:]
	}
}

func (b *seedLogBuffer) snapshot() []string {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.lines)
}

func findSeedTorrent(app *client.Client, infoHash string) (client.MainDataTorrent, bool) {
	for _, t := range app.GetTorrentList(nil).Torrents {
		if t.InfoHash == infoHash {
			return t, true
		}
	}
	return client.MainDataTorrent{}, false
}

func runSeedLoop(
	app *client.Client,
	info meta.Info,
	basePath string,
	logBuf *seedLogBuffer,
	interactive bool,
	signalChan <-chan os.Signal,
) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	start := time.Now()
	checked := false
	lastPlainLog := time.Time{}

	for {
		t, found := findSeedTorrent(app, info.Hash.Hex())
		if !found {
			return errors.New("added torrent not found in client")
		}

		state := client.State(t.State)
		if !checked {
			switch state {
			case client.Seeding:
				checked = true
				lastPlainLog = time.Time{}
			case client.Checking:
			case client.StateError:
				return fmt.Errorf("initial check failed: %s", t.Message)
			default:
				return fmt.Errorf("torrent data incomplete after initial check (state=%s, completed=%d/%d bytes); refusing to seed incomplete data", state.String(), t.Completed, t.TotalLength)
			}
		}

		if interactive {
			renderSeedPanel(os.Stdout, info, basePath, t, state, checked, start, logBuf)
		} else if time.Since(lastPlainLog) >= 10*time.Second {
			lastPlainLog = time.Now()
			if !checked {
				log.Info().Str("state", state.String()).Dur("check_elapsed", time.Since(start).Round(time.Second)).Msg("checking torrent data")
			} else {
				log.Info().
					Str("state", state.String()).
					Str("upload_rate", humanize.IBytes(uint64(t.UploadRate))+"/s").
					Str("upload_total", humanize.IBytes(uint64(t.UploadTotal))).
					Int("peers", t.ConnectionCount).
					Int("leechers", t.ConnectedDownloading).
					Int("tracker_leechers", t.TotalDownloading).
					Msg("seeding")
			}
		}

		select {
		case sig := <-signalChan:
			log.Info().Str("signal", sig.String()).Msg("received signal, shutting down")
			return nil
		case <-ticker.C:
		}
	}
}

func truncateSeedLine(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes-3]) + "..."
}

func renderSeedPanel(
	w io.Writer,
	info meta.Info,
	basePath string,
	t client.MainDataTorrent,
	state client.State,
	checked bool,
	start time.Time,
	logBuf *seedLogBuffer,
) {
	percent := 100.0
	if t.TotalLength > 0 {
		percent = float64(t.Completed) * 100 / float64(t.TotalLength)
	}

	stateText := state.String()
	if !checked {
		stateText = fmt.Sprintf("Checking (%s elapsed)", time.Since(start).Round(time.Second))
	}

	trackerText := "ok"
	if urls := slices.Sorted(maps.Keys(t.TrackerErrors)); len(urls) > 0 {
		trackerText = truncateSeedLine(fmt.Sprintf("%s: %s (%d tracker error(s) total)", urls[0], t.TrackerErrors[urls[0]], len(urls)), 110)
	}

	var b strings.Builder
	b.WriteString("\033[H\033[J")
	fmt.Fprintf(&b, "neptune seed: %s (%s)\n", info.Name, info.Hash.Hex()[:12])
	fmt.Fprintf(&b, "base path:    %s\n", truncateSeedLine(basePath, 110))
	fmt.Fprintf(&b, "state:        %s\n", stateText)
	fmt.Fprintf(&b, "completed:    %.1f%% (%s / %s)\n", percent, humanize.IBytes(uint64(t.Completed)), humanize.IBytes(uint64(t.TotalLength)))
	fmt.Fprintf(&b, "upload:       %s/s   total uploaded: %s\n", humanize.IBytes(uint64(t.UploadRate)), humanize.IBytes(uint64(t.UploadTotal)))
	fmt.Fprintf(&b, "peers:        connected=%d  leechers=%d  tracker_leechers=%d\n", t.ConnectionCount, t.ConnectedDownloading, t.TotalDownloading)
	fmt.Fprintf(&b, "tracker:      %s\n", trackerText)
	b.WriteString("recent logs:\n")
	logs := logBuf.snapshot()
	if len(logs) == 0 {
		b.WriteString("  -\n")
	}
	for _, line := range logs {
		fmt.Fprintf(&b, "  %s\n", truncateSeedLine(line, 110))
	}
	b.WriteString("press Ctrl+C to stop\n")

	_, _ = io.WriteString(w, b.String())
}
