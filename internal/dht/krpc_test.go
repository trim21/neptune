// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package dht

import (
	"bytes"
	"net/netip"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testNodeID(fill byte) NodeID {
	var id NodeID
	for i := range id {
		id[i] = fill + byte(i)
	}
	return id
}

func TestKRPCRoundTrip(t *testing.T) {
	id := testNodeID(1)
	target := testNodeID(40)
	infoHash := [20]byte(id)
	token := []byte{0x00, 0xff, 0x01, 0x02, 0x7f, 0x80}

	nodes := []nodeInfo{
		{id: id, addr: netip.MustParseAddrPort("192.0.2.1:6881")},
		{id: target, addr: netip.MustParseAddrPort("198.51.100.7:51413")},
	}
	v1 := compactValueString(netip.MustParseAddrPort("203.0.113.10:50000"))
	v2 := compactValueString(netip.MustParseAddrPort("203.0.113.11:50001"))

	t.Run("ping query", func(t *testing.T) {
		m, err := decodeKRPC(encodePingQuery("t1", id))
		require.NoError(t, err)
		assert.Equal(t, "t1", m.t)
		assert.Equal(t, "q", m.y)
		assert.Equal(t, "ping", m.q)
		assert.Equal(t, string(id[:]), m.a.id)
	})

	t.Run("ping reply", func(t *testing.T) {
		m, err := decodeKRPC(encodePingReply("t2", id))
		require.NoError(t, err)
		assert.Equal(t, "t2", m.t)
		assert.Equal(t, "r", m.y)
		assert.Equal(t, string(id[:]), m.rID)
	})

	t.Run("find_node query and reply", func(t *testing.T) {
		m, err := decodeKRPC(encodeFindNodeQuery("fn1", id, target))
		require.NoError(t, err)
		assert.Equal(t, "find_node", m.q)
		assert.Equal(t, string(id[:]), m.a.id)
		assert.Equal(t, string(target[:]), m.a.target)

		r, err := decodeKRPC(encodeFindNodeReply("fn1", id, nodes))
		require.NoError(t, err)
		assert.Equal(t, "r", r.y)
		assert.Equal(t, nodes, r.nodes)
	})

	t.Run("get_peers query and values reply", func(t *testing.T) {
		q, err := decodeKRPC(encodeGetPeersQuery("gp1", id, infoHash))
		require.NoError(t, err)
		assert.Equal(t, "get_peers", q.q)
		assert.Equal(t, string(infoHash[:]), q.a.infoHash)

		r, err := decodeKRPC(encodeGetPeersReply("gp1", id, token, []string{v1, v2}, nodes))
		require.NoError(t, err)
		assert.True(t, r.hasValues)
		assert.Equal(t, []string{v1, v2}, r.values)
		assert.Empty(t, r.nodes, "values replies must not encode nodes field")
		assert.Equal(t, token, r.token)
	})

	t.Run("get_peers reply without values uses nodes", func(t *testing.T) {
		r, err := decodeKRPC(encodeGetPeersReply("gp2", id, token, nil, nodes))
		require.NoError(t, err)
		assert.False(t, r.hasValues)
		assert.Equal(t, nodes, r.nodes)
		assert.Equal(t, token, r.token)
	})

	t.Run("announce_peer query and reply", func(t *testing.T) {
		q, err := decodeKRPC(encodeAnnounceQuery("an1", id, infoHash, 50047, token, false))
		require.NoError(t, err)
		assert.Equal(t, "announce_peer", q.q)
		assert.Equal(t, int64(50047), q.a.port)
		assert.True(t, q.a.hasPort)
		assert.Equal(t, int64(0), q.a.impliedPort)
		assert.False(t, q.a.hasImplied)
		assert.Equal(t, string(token), q.a.token)

		imp, err := decodeKRPC(encodeAnnounceQuery("an2", id, infoHash, 0, token, true))
		require.NoError(t, err)
		assert.True(t, imp.a.hasImplied)
		assert.Equal(t, int64(1), imp.a.impliedPort)
		assert.False(t, imp.a.hasPort)

		r, err := decodeKRPC(encodeAnnounceReply("an1", id, 900))
		require.NoError(t, err)
		assert.Equal(t, "r", r.y)
		assert.Equal(t, int64(900), r.reannounce)
	})

	t.Run("error reply", func(t *testing.T) {
		m, err := decodeKRPC(encodeErrorReply("err1", protocolErrorCode, "invalid token"))
		require.NoError(t, err)
		assert.Equal(t, "e", m.y)
		assert.Equal(t, int64(protocolErrorCode), m.errCode)
		assert.Equal(t, "invalid token", m.errMsg)
	})

	t.Run("unknown method query decodes with name", func(t *testing.T) {
		b := []byte{'d'}
		b = appendKey(b, "a")
		b = append(b, 'd')
		b = appendKey(b, "id")
		b = append(b, bencodeStr(string(id[:]))...)
		b = append(b, 'e')
		b = appendKey(b, "q")
		b = append(b, bencodeStr("vote")...)
		b = appendKey(b, "t")
		b = append(b, bencodeStr("u1")...)
		b = appendKey(b, "y")
		b = append(b, bencodeStr("q")...)
		b = append(b, 'e')

		m, err := decodeKRPC(b)
		require.NoError(t, err)
		assert.Equal(t, "vote", m.q)
	})
}

func bencodeStr(s string) []byte {
	return []byte(strconv.Itoa(len(s)) + ":" + s)
}

func TestCompactNodes6RoundTrip(t *testing.T) {
	nodes := []nodeInfo{
		{id: testNodeID(3), addr: netip.MustParseAddrPort("[2001:db8::1]:6881")},
		{id: testNodeID(9), addr: netip.MustParseAddrPort("[::1]:51413")},
	}
	enc := encodeCompactNodes6(nodes)
	require.Len(t, enc, 2*38)

	dec, err := decodeCompactNodes6(enc)
	require.NoError(t, err)
	assert.Equal(t, nodes, dec)

	id0 := testNodeID(3)
	buildReply := func(nodes6Bytes []byte) []byte {
		b := []byte{'d'}
		b = appendKey(b, "r")
		b = append(b, 'd')
		b = appendKey(b, "id")
		b = append(b, bencodeStr(string(id0[:]))...)
		b = appendKey(b, "nodes6")
		b = append(b, bencodeStr(string(nodes6Bytes))...)
		b = append(b, 'e')
		b = appendKey(b, "t")
		b = append(b, '1', ':', 'x')
		b = appendKey(b, "y")
		b = append(b, '1', ':', 'r')
		return append(b, 'e')
	}

	m, err := decodeKRPC(buildReply(enc))
	require.NoError(t, err)
	assert.Equal(t, "x", m.t)

	_, err = decodeKRPC(buildReply(enc[:len(enc)-1]))
	require.Error(t, err)

	_, err = decodeCompactNodes6([]byte("short"))
	require.Error(t, err)
}

func TestDecodeKRPCMalformedNeverPanics(t *testing.T) {
	id := testNodeID(1)
	idRaw := string(id[:])

	validReplyWithR := func(extraR string) []byte {
		b := []byte("d1:rd2:id")
		b = append(b, bencodeStr(idRaw)...)
		b = append(b, extraR...)
		b = append(b, "e1:t2:ab1:y1:re"...)
		return b
	}

	noT := []byte("d1:ad2:id")
	noT = append(noT, bencodeStr(idRaw)...)
	noT = append(noT, "e1:q4:ping1:y1:qe"...)

	cases := [][]byte{
		nil,
		{},
		[]byte("le"),
		[]byte("i1e"),
		[]byte("5:hello"),
		[]byte("d"),
		noT,                      // missing t
		[]byte("d1:ti1e1:y1:qe"), // t is int
		[]byte("d1:a3:foo1:q4:ping1:t1:a1:y1:qe"),                     // a is string
		[]byte("d1:ad2:id20:" + idRaw + "e1:q4:ping1:t1:a1:y1:i1e"),   // y is int
		append([]byte("d"), make([]byte, maxPacketSize+1)...),         // oversized
		validReplyWithR("4:nodes"),                                    // nodes value missing
		validReplyWithR("4:nodes25:" + string(make([]byte, 25))),      // nodes wrong length
		validReplyWithR("6:values5:abcde"),                            // values is string not list
		validReplyWithR("6:valuesl5:abcdee"),                          // values item wrong length
		[]byte("d1:ei1e1:t2:ab1:y1:ee"),                               // e is int not list
		[]byte("d1:el1:ae1:t2:ab1:y1:ee"),                             // e[0] is string not int
		append(append([]byte(nil), encodePingQuery("t", id)...), 'x'), // trailing bytes
	}
	for i, tc := range cases {
		_, err := decodeKRPC(tc)
		require.Error(t, err, "case %d must be rejected", i)
	}

	seeds := [][]byte{
		encodePingQuery("t", id),
		encodeFindNodeQuery("t2", id, testNodeID(2)),
		encodeGetPeersReply("t3", id, []byte("tok"), []string{compactValueString(netip.MustParseAddrPort("1.2.3.4:6881"))}, nil),
		encodeErrorReply("t4", 203, "bad"),
	}
	for _, s := range seeds {
		for cut := range s {
			_, _ = decodeKRPC(s[:cut])
		}
		for pos := range s {
			cp := bytes.Clone(s)
			cp[pos] ^= 0xff
			_, _ = decodeKRPC(cp)
		}
	}
}
