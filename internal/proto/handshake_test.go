// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package proto_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"neptune/internal/proto"
)

func TestSendHandshakeDoesNotAdvertiseDHT(t *testing.T) {
	var infoHash, peerID [20]byte
	for i := range infoHash {
		infoHash[i] = byte(i + 1)
		peerID[i] = byte(i + 101)
	}

	var buf bytes.Buffer
	require.NoError(t, proto.SendHandshake(&buf, infoHash, peerID))

	h, err := proto.ReadHandshake(bytes.NewReader(buf.Bytes()))
	require.NoError(t, err)
	require.Equal(t, infoHash, [20]byte(h.InfoHash))
	require.Equal(t, peerID, [20]byte(h.PeerID))
	require.True(t, h.FastExtension)
	require.True(t, h.ExchangeExtensions)
	require.False(t, h.DhtEnabled, "client must not advertise DHT support until DHT is implemented")

	// A remote peer advertising DHT (reserved byte 7, bit 0x01) is still parsed.
	withDHT := append([]byte(nil), buf.Bytes()...)
	require.Len(t, withDHT, 68)
	withDHT[27] |= 0x01

	remoteH, err := proto.ReadHandshake(bytes.NewReader(withDHT))
	require.NoError(t, err)
	require.True(t, remoteH.DhtEnabled)
}
