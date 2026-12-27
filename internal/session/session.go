// Copyright 2024 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

// session.go — per-session shared resources passed to all downloads.

package session

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"
	"github.com/trim21/conntrack"
	"go.uber.org/atomic"
	"golang.org/x/sync/semaphore"

	"neptune/internal/bep40"
	"neptune/internal/config"
	"neptune/internal/dht"
	"neptune/internal/mse"
	"neptune/internal/pkg/filepool"
	"neptune/internal/pkg/flowrate"
	"neptune/internal/pkg/gfs"
	"neptune/internal/pkg/global"
	"neptune/internal/pkg/random"
	"neptune/internal/pkg/ratelimit"
	"neptune/internal/pkg/unsafe"
	"neptune/internal/session/store"
	"neptune/internal/util"
)

// Session holds per-process shared resources: connection semaphore, rate
// limiters, file pool, DHT, and configuration constants that do not change
// after startup.
type Session struct {
	Ctx                        context.Context
	MSESelector                mse.CryptoSelector
	DownloadLimiter            *ratelimit.Limiter
	DHT                        *dht.DHT
	FilePool                   *filepool.FilePool
	IOContext                  *gfs.IOContext
	HTTP                       *resty.Client
	ConnSem                    *semaphore.Weighted
	DialSem                    *semaphore.Weighted
	DialLimiter                *DialRateLimiter
	TrackerSem                 *semaphore.Weighted
	IPv6                       atomic.Pointer[netip.Addr]
	PieceUploadRate            *flowrate.Monitor
	UploadLimiter              *ratelimit.Limiter
	Cancel                     context.CancelFunc
	IPv4                       atomic.Pointer[netip.Addr]
	PieceDownloadRate          *flowrate.Monitor
	UploadQ                    chan func()
	Store                      *store.Store
	SessionPath                string
	TorrentPath                string
	randKey                    []byte
	Config                     config.Config
	RecheckOnComplete          atomic.Bool
	DownloadSlots              atomic.Uint32
	TorrentConnLimit           atomic.Uint32
	SlowDownloadSpeedThreshold atomic.Int64
	ConnCount                  atomic.Uint32
	MSEPreferredCrypto         mse.CryptoMethod
	MSEForce                   bool
	MSEEnabled                 bool
	Debug                      bool
}

const trackerResponseBodyLimit = 50 << 20

func newTrackerHTTPClient(maxHTTPParallel int) *resty.Client {
	// No MaxConnsPerHost: global announce concurrency is already capped by
	// TrackerSem (maxHTTPParallel), and a per-host cap would make excess
	// requests queue inside the Transport, burning the request's context
	// deadline instead of waiting on the timeout-free semaphore.
	return resty.NewWithClient(&http.Client{
		Transport: &http.Transport{
			DialContext:           conntrack.NewDialContextFunc(conntrack.DialWithName("announce"), conntrack.DialWithTracing()),
			DisableCompression:    true,
			MaxIdleConns:          maxHTTPParallel,
			MaxIdleConnsPerHost:   2,
			IdleConnTimeout:       time.Minute * 10,
			ResponseHeaderTimeout: time.Second * 30,
		},
		Timeout: time.Minute * 5,
	}).
		SetHeader("User-Agent", global.UserAgent).
		SetRedirectPolicy(resty.NoRedirectPolicy()).
		SetResponseBodyLimit(trackerResponseBodyLimit)
}

// New creates a Session for a neptune process.
func New(cfg config.Config, sessionPath string, debug bool) *Session {
	ctx, cancel := context.WithCancel(context.Background())

	var outgoingMseDisabled bool
	var mseSelector mse.CryptoSelector
	var msePreferredCrypto mse.CryptoMethod

	cryptoMode, err := config.ParseCryptoMode(cfg.App.Crypto)
	if err != nil {
		panic(fmt.Sprintf("invalid `application.crypto` config: %v", err))
	}

	switch cryptoMode {
	case config.CryptoForce:
		mseSelector = mse.ForceCrypto
		msePreferredCrypto = mse.AllSupportedCrypto
	case config.CryptoPrefer:
		mseSelector = mse.PreferCrypto
		msePreferredCrypto = mse.AllSupportedCrypto
	case config.CryptoPreferNoEncryption:
		mseSelector = mse.DefaultCryptoSelector
		msePreferredCrypto = mse.CryptoMethodPlaintext
	case config.CryptoNone:
		outgoingMseDisabled = true
		mseSelector = mse.DefaultCryptoSelector
		msePreferredCrypto = mse.CryptoMethodPlaintext
	}

	// The DHT exclusively owns this UDP socket once started and closes it on
	// Close. Bind on the configured P2P port so Port messages and NAT mappings
	// advertise the exact socket DHT actually listens on.
	var dhtNode *dht.DHT
	if cfg.App.DHT {
		conn, bindErr := (&net.ListenConfig{}).ListenPacket(ctx, "udp", fmt.Sprintf(":%d", cfg.App.P2PPort))
		if bindErr != nil {
			log.Error().Err(bindErr).Msg("failed to bind dht udp socket; continuing without dht")
		} else {
			dhtNode = dht.Start(conn, cfg.App.P2PPort)
			if !dhtNode.Running() {
				dhtNode.Close()
				dhtNode = nil
			}
		}
	}

	st, err := store.Open(sessionPath)
	if err != nil {
		if dhtNode != nil {
			dhtNode.Close()
		}
		cancel()
		log.Fatal().Err(err).Msg("failed to open session store")
	}

	v4, v6, _ := util.GetIPAddress()

	s := &Session{
		Ctx:    ctx,
		Cancel: cancel,

		Config: cfg,

		DHT:       dhtNode,
		FilePool:  filepool.New(),
		IOContext: gfs.NewIOContext(),
		HTTP:      newTrackerHTTPClient(cfg.App.MaxHTTPParallel),

		ConnSem:     semaphore.NewWeighted(int64(cfg.App.GlobalConnectionLimit)),
		DialSem:     semaphore.NewWeighted(max(int64(cfg.App.GlobalConnectionLimit)/10, 20)),
		DialLimiter: NewDialRateLimiter(int64(cfg.App.ConnectionSpeed)),
		TrackerSem:  semaphore.NewWeighted(int64(cfg.App.MaxHTTPParallel)),

		DownloadLimiter: ratelimit.New(cfg.App.GlobalDownloadSpeedLimit),
		UploadLimiter:   ratelimit.New(cfg.App.GlobalUploadSpeedLimit),

		PieceDownloadRate: flowrate.New(time.Second, 5*time.Second),
		PieceUploadRate:   flowrate.New(time.Second, 5*time.Second),

		MSEEnabled:         !outgoingMseDisabled,
		MSEForce:           cryptoMode == config.CryptoForce,
		MSESelector:        mseSelector,
		MSEPreferredCrypto: msePreferredCrypto,

		Store:       st,
		SessionPath: sessionPath,
		TorrentPath: filepath.Join(sessionPath, "torrents"),
		randKey:     random.Bytes(32),
		Debug:       debug,
	}

	s.RecheckOnComplete.Store(cfg.App.RecheckOnComplete)
	s.DownloadSlots.Store(uint32(cfg.App.DownloadSlots))
	s.TorrentConnLimit.Store(uint32(cfg.App.TorrentConnectionLimit))
	s.SlowDownloadSpeedThreshold.Store(cfg.App.SlowDownloadSpeedThreshold)

	s.IPv4.Store(v4)
	s.IPv6.Store(v6)
	return s
}

func (s *Session) PeerPriority(peer netip.AddrPort) uint32 {
	if peer.Addr().Is4() {
		localV4 := s.IPv4.Load()
		if localV4 == nil {
			return bep40.SimplePriority(s.randKey, unsafe.Bytes(peer.String()))
		}
		return bep40.Priority4(netip.AddrPortFrom(*localV4, s.Config.App.P2PPort), peer)
	}

	if peer.Addr().Is6() {
		localV6 := s.IPv6.Load()
		if localV6 == nil {
			return bep40.SimplePriority(s.randKey, unsafe.Bytes(peer.String()))
		}
		return bep40.Priority6(netip.AddrPortFrom(*localV6, s.Config.App.P2PPort), peer)
	}

	panic(fmt.Sprintf("unexpected addrPort address format %+v", peer))
}

func (s *Session) Enqueue(fn func()) bool {
	select {
	case s.UploadQ <- fn:
		return true
	default:
		return false
	}
}

func (s *Session) InitMetrics() {
	prometheus.MustRegister(s.IOContext.Collectors()...)
	prometheus.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "neptune_client_connections",
		Help: "Current number connections tracked by client",
	}, func() float64 {
		return float64(s.ConnCount.Load())
	}))
}
