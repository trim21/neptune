// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package session_test

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/trim21/go-bencode"

	"neptune/internal/config"
	"neptune/internal/session"
)

func TestSessionStartsAndStopsDHT(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.App.DHT = true
	cfg.App.P2PPort = 0 // bind ephemeral UDP port on loopback/all interfaces

	s := session.New(cfg, t.TempDir(), false)
	t.Cleanup(func() {
		s.Cancel()
		if s.DHT != nil {
			s.DHT.Close()
		}
		s.IOContext.Close()
		_ = s.Store.Close()
	})

	require.NotNil(t, s.DHT)
	require.True(t, s.DHT.Running())
	require.NotZero(t, s.DHT.Port)

	// Real UDP ping to the DHT socket proves the single read loop serves it.
	rawConn, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer rawConn.Close()
	require.NoError(t, rawConn.SetDeadline(time.Now().Add(3*time.Second)))

	pkt := []byte{'d'}
	pkt = bencode.AppendStr(pkt, "a")
	pkt = append(pkt, 'd')
	pkt = bencode.AppendStr(pkt, "id")
	pkt = bencode.AppendStr(pkt, "01234567890123456789")
	pkt = append(pkt, 'e')
	pkt = bencode.AppendStr(pkt, "q")
	pkt = bencode.AppendStr(pkt, "ping")
	pkt = bencode.AppendStr(pkt, "t")
	pkt = bencode.AppendStr(pkt, "st1")
	pkt = bencode.AppendStr(pkt, "y")
	pkt = bencode.AppendStr(pkt, "q")
	pkt = append(pkt, 'e')

	_, err = rawConn.WriteTo(pkt, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(s.DHT.Port)})
	require.NoError(t, err)

	buf := make([]byte, 4096)
	n, _, err := rawConn.ReadFrom(buf)
	require.NoError(t, err)

	var pong struct {
		Y string `bencode:"y"`
		R struct {
			ID string `bencode:"id"`
		} `bencode:"r"`
	}
	require.NoError(t, bencode.UnmarshalRelaxed(buf[:n], &pong))
	assert.Equal(t, "r", pong.Y)
	assert.Len(t, pong.R.ID, 20)

	port := s.DHT.Port
	s.DHT.Close()
	assert.False(t, s.DHT.Running())

	rebind, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp", fmt.Sprintf(":%d", port))
	require.NoError(t, err, "session DHT socket must be closed and rebindable")
	require.NoError(t, rebind.Close())
}

func TestSessionDHTDisabled(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.App.DHT = false
	cfg.App.P2PPort = 0

	s := session.New(cfg, t.TempDir(), false)
	t.Cleanup(func() {
		s.Cancel()
		s.IOContext.Close()
		_ = s.Store.Close()
	})
	assert.Nil(t, s.DHT)
}
