// Copyright 2024 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

//go:build (windows && (amd64 || arm64)) || (darwin && (amd64 || arm64)) || (linux && (amd64 || arm64))

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/KimMachineGun/automemlimit/memlimit"
	"github.com/gofrs/flock"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/samber/lo"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"github.com/trim21/conntrack"
	"github.com/trim21/errgo"
	"go.uber.org/automaxprocs/maxprocs"
	"gopkg.in/natefinch/lumberjack.v2"

	"neptune/internal/client"
	"neptune/internal/config"
	"neptune/internal/pkg/empty"
	"neptune/internal/pkg/null"
	"neptune/internal/pkg/random"
	"neptune/internal/pkg/sys"
	"neptune/internal/version"
	"neptune/internal/web"
)

func main() {
	setupFlagsAndEnvParser()
	setupMetrics()

	if args := pflag.Args(); len(args) > 0 && args[0] == "seed" {
		if err := runSeed(args[1:]); err != nil {
			errExit(err)
		}
		return
	}

	debug := viper.GetBool("debug")

	sessionPath := mustGetSessionPath()

	createSessionDirectory(sessionPath)

	fileLock := mustLockSessionDirectory(filepath.Join(sessionPath, ".lock"))
	// We do not actually need to unlock it, when process dead, OS will unlock it automatically.
	// But we need to keep a reference to lock object GC won't close underlying file.
	// If fd is closed, OS will unlock this lock.
	defer fileLock.Unlock()

	setupLogger(sessionPath)

	if debug {
		// runtime.SetBlockProfileRate(10000)
		// runtime.SetMutexProfileFraction(10000)
		log.Info().Msg("enable debug mode")
	}

	cfg := mustParseConfig(sessionPath)

	address := viper.GetString("web")
	webToken := viper.GetString("web-secret-token")

	if webToken == "" {
		webToken = random.URLSafeStr(32)
		log.Warn().Str("token", webToken).Msg("web secret token is empty, generating new token")
	}

	initResourceLimit()

	var network string
	if strings.HasPrefix(address, "/") {
		network = "unix"
	} else {
		network = "tcp"
	}

	if network == "unix" {
		_ = os.Remove(address) // clean up stale socket file, ignore error
	}

	var lc net.ListenConfig
	listener, err := lc.Listen(context.Background(), network, address)
	if err != nil {
		log.Error().Err(err).Str("address", address).Msg("failed to start http server")
		os.Exit(1)
	}

	app := client.New(cfg, sessionPath, debug)

	if e := app.Start(); e != nil {
		errExit("failed to listen on p2p port", e)
	}

	server := web.New(app, webToken, debug)
	if network == "unix" {
		log.Info().Str("address", "unix://"+address).Msg("start http server")
	} else {
		log.Info().Str("address", "http://"+address).Msg("start http server")
	}

	listener = conntrack.NewListener(listener, conntrack.TrackWithTracing(), conntrack.TrackWithName("rpc"))

	httpServer := &http.Server{Handler: server}

	var done = make(chan empty.Empty, 2)

	go func() {
		err := httpServer.Serve(listener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error().Err(err).Msg("http server stopped with error")
		}
		done <- empty.Empty{}
	}()

	signalChan := make(chan os.Signal, 1)

	signal.Notify(
		signalChan,
		syscall.SIGHUP,
		syscall.SIGINT,
		syscall.SIGQUIT,
		syscall.SIGTERM,
	)

	go func() {
		sig := <-signalChan
		log.Info().Str("signal", sig.String()).Msg("received signal, shutting down")
		done <- empty.Empty{}
	}()

	<-done
	log.Info().Msg("shutting down http server")
	_ = httpServer.Shutdown(context.Background())
	log.Info().Msg("shutting down")
	app.Shutdown()
}

func setupMetrics() {
	// Make sure all outbound connections use the wrapped dialer.
	http.DefaultTransport = &http.Transport{DialContext: conntrack.NewDialContextFunc(
		conntrack.DialWithTracing(),
		conntrack.DialWithDialer(&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 10 * time.Second,
		}),
	)}

	if prometheus.Unregister(collectors.NewGoCollector()) {
		// https://pkg.go.dev/runtime/metrics
		prometheus.MustRegister(collectors.NewGoCollector(
			collectors.WithGoCollectorRuntimeMetrics(
				// collectors.MetricsAll,
				// collectors.GoRuntimeMetricsRule{},

				collectors.MetricsGC,
				collectors.MetricsMemory,
				collectors.MetricsScheduler,
				collectors.GoRuntimeMetricsRule{Matcher: regexp.MustCompile("^/cgo/.*")},
			),
			// collectors.WithoutGoCollectorRuntimeMetrics(
			//	regexp.MustCompile("^/godebug/.*"),
			//	regexp.MustCompile("^/cpu/.*"),
			// ),
		))
	}
}

func setupFlagsAndEnvParser() {
	if slices.Contains(os.Args[1:], "-v") {
		_, _ = fmt.Fprintln(os.Stderr, version.Version)
		os.Exit(0)
		return
	}

	if slices.Contains(os.Args[1:], "--version") {
		_, _ = fmt.Fprintln(os.Stderr, version.Print())
		os.Exit(0)
		return
	}

	pflag.String("session-path", "", "client session path (default ~/.neptune/)")
	pflag.String("config", "", "path to config file (.toml or .lua, default {session-path}/config.lua, then config.toml)")

	pflag.String("web", "127.0.0.1:8002", "web interface address")
	pflag.String("web-secret-token", "", "web interface address secret token")
	pflag.Uint16("p2p-port", config.DefaultConfig().App.P2PPort, "p2p listen port")

	pflag.Bool("log-json", false, "log as json format")
	pflag.String("log-level", "info", "log level")
	pflag.Bool("log-save-to-file", true, "also write log to {session-path/logs/app.log")

	pflag.Bool("debug", false, "enable debug mode")

	pflag.Bool("version", false, "show version")
	pflag.Bool("v", false, "show version, short")

	pflag.Bool("skip-hash-check", false, "seed: skip piece hash check and only verify file sizes match torrent metadata")

	defaultUsage := pflag.Usage
	pflag.Usage = func() {
		defaultUsage()
		_, _ = fmt.Fprintln(os.Stderr, "\nSubcommands:")
		_, _ = fmt.Fprintln(os.Stderr, "  seed <torrent-file> <data-path>    seed one torrent in the foreground using a temporary session")
		_, _ = fmt.Fprintln(os.Stderr, "                                     data-path is tried as base dir first, then with torrent name appended")
	}

	// this avoids 'pflag: help requested' error when calling for help message.
	if slices.Contains(os.Args[1:], "--help") || slices.Contains(os.Args[1:], "-h") {
		pflag.Usage()
		_, _ = fmt.Fprintln(os.Stderr, "\nNote: command arguments will override config file, but won't change config file.")
		os.Exit(0)
		return
	}

	pflag.Parse()

	viper.SetEnvPrefix("NEPTUNE")
	viper.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	viper.AutomaticEnv()

	lo.Must0(viper.BindPFlags(pflag.CommandLine), "failed to parse combine argument with env")
}

func defaultSessionPath() string {
	h, err := os.UserHomeDir()
	if err != nil {
		errExit("failed to get home directory, please set session path with --session-path manually", err)
	}

	return filepath.Join(h, ".neptune")
}

func errExit(msg ...any) {
	_, _ = fmt.Fprintln(os.Stderr, msg...)
	os.Exit(1)
}

func createSessionDirectory(sessionPath string) {
	for _, dir := range []string{
		filepath.Join(sessionPath, "torrents"),
		filepath.Join(sessionPath, "logs"),
	} {
		err := os.MkdirAll(dir, os.ModePerm)
		if err != nil {
			errExit("fail to create directory for session", err)
		}
	}
}

func mustGetSessionPath() string {
	sessionPath := viper.GetString("session-path")

	if sessionPath == "" {
		sessionPath = defaultSessionPath()
	} else {
		if strings.HasPrefix(sessionPath, "~/") || strings.HasPrefix(sessionPath, `~\`) {
			h, err := os.UserHomeDir()
			if err != nil {
				errExit("failed to get home directory, please set session path with --session-path manually", err)
			}

			sessionPath = strings.Replace(sessionPath, "~", h, 1)
		}
	}

	return sessionPath
}

func mustLockSessionDirectory(lockPath string) *flock.Flock {
	fileLock := flock.New(lockPath)
	locked, err := fileLock.TryLock()
	if err != nil {
		errExit("can't acquire lock:", err)
		return nil
	}
	if !locked {
		// logger is initialized after the lock, to avoid two instances writing the same log file
		_, _ = fmt.Fprintln(os.Stderr, "can't acquire lock, maybe another process is running")
		_, _ = fmt.Fprintf(os.Stderr, "try remove %q if no other neptune instance is running\n", lockPath)
		os.Exit(1)
		return nil
	}

	return fileLock
}

func parseLogLevel(s string) zerolog.Level {
	switch strings.ToLower(s) {
	case "trace":
		return zerolog.TraceLevel
	case "debug":
		return zerolog.DebugLevel
	case "info":
		return zerolog.InfoLevel
	case "warn":
		return zerolog.WarnLevel
	case "error":
		return zerolog.ErrorLevel
	}

	errExit(fmt.Sprintf("unknown log level %q, only trace/debug/info/warn/error is allowed", s))

	return zerolog.NoLevel
}

func setupLogger(sessionPath string) {
	jsonLog := viper.GetBool("log-json")
	saveLogFile := viper.GetBool("log-save-to-file")
	logLevel := parseLogLevel(viper.GetString("log-level"))

	var w io.Writer = os.Stdout

	if !jsonLog {
		w = zerolog.ConsoleWriter{Out: os.Stdout}
	}

	if saveLogFile {
		rotation := &lumberjack.Logger{
			Filename:   filepath.Join(sessionPath, "logs", "app.log"),
			MaxSize:    10, // megabytes
			MaxBackups: 3,
			MaxAge:     28, // days
		}
		w = zerolog.MultiLevelWriter(rotation, w)
	}

	// zerolog defaults to time.RFC3339, which drops sub-second precision.
	zerolog.TimeFieldFormat = time.RFC3339Nano

	zerolog.ErrorStackMarshaler = func(err error) any {
		s, ok := err.(errgo.Stack)
		if ok {
			return s.Stack()
		}

		return err
	}

	log.Logger = log.Output(w).Level(logLevel).With().Stack().Logger()

	switch {
	case log.Trace().Enabled():
		log.Trace().Msg("enable trace level logging")
	case log.Debug().Enabled():
		log.Debug().Msg("enable debug level logging")
	case log.Info().Enabled():
		log.Info().Msg("enable info level logging")
	}
}

func mustParseConfig(sessionPath string) config.Config {
	cfg, err := loadConfig(sessionPath)
	if err != nil {
		errExit("failed to load config", err)
	}

	return cfg
}

func loadConfig(sessionPath string) (config.Config, error) {
	configPath := viper.GetString("config")

	if configPath == "" {
		configPath = detectConfigPath(sessionPath)
	}

	if configPath != "" {
		log.Info().Str("path", configPath).Msg("trying to load config")
	}

	var overrides config.Overrides
	if viper.IsSet("p2p-port") {
		overrides.App.P2PPort = null.New(viper.GetUint16("p2p-port"))
	}

	cfg, err := config.Load(configPath, overrides)
	if err != nil {
		return config.Config{}, err
	}

	log.Info().Str("path", configPath).Msg("config loaded")

	return cfg, nil
}

// detectConfigPath picks the config file to use when --config was not given:
// config.lua wins over config.toml, and having no config file at all is a
// valid answer that leaves the built-in defaults in place.
func detectConfigPath(sessionPath string) string {
	luaPath := filepath.Join(sessionPath, "config.lua")
	if _, err := os.Stat(luaPath); err == nil {
		return luaPath
	}

	tomlPath := filepath.Join(sessionPath, "config.toml")
	if _, err := os.Stat(tomlPath); err == nil {
		return tomlPath
	}

	return ""
}

func initResourceLimit() {
	if sys.IsLinux {
		if _, err := maxprocs.Set(); err != nil {
			log.Warn().Err(err).Msg("failed to set GOMAXPROCS automatically, consider to set env manually if you are running process with cgroup")
		}

		if _, err := memlimit.Set(); err != nil {
			log.Warn().Err(err).Msg("failed to set GOMEMLIMIT automatically, consider to set env manually if you are running process with cgroup")
		}
	}
}
