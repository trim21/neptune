// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package proto

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSendHandshakeDHTBit(t *testing.T) {
	var infoHash, peerID [20]byte
	for i := range 20 {
		infoHash[i] = byte(i + 1)
		peerID[i] = byte(100 + i)
	}

	cases := []struct {
		name       string
		private    bool
		dhtEnabled bool
		wantDHT    bool
	}{
		{name: "public dht running", private: false, dhtEnabled: true, wantDHT: true},
		{name: "public dht disabled", private: false, dhtEnabled: false, wantDHT: false},
		{name: "private never sets dht bit", private: true, dhtEnabled: true, wantDHT: false},
		{name: "private without dht", private: true, dhtEnabled: false, wantDHT: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			require.NoError(t, SendHandshake(&buf, infoHash, peerID, tc.private, tc.dhtEnabled))

			raw := buf.Bytes()
			require.Len(t, raw, 68)
			assert.Equal(t, tc.wantDHT, raw[27]&0x01 != 0)

			h, err := ReadHandshake(&buf)
			require.NoError(t, err)
			assert.Equal(t, tc.wantDHT, h.DhtEnabled)
			assert.Equal(t, infoHash, [20]byte(h.InfoHash))
			assert.Equal(t, peerID, [20]byte(h.PeerID))
			assert.True(t, h.FastExtension)
			assert.True(t, h.ExchangeExtensions)
		})
	}
}
