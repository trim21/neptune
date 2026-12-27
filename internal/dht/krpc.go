// Copyright 2026 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package dht

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"

	"github.com/trim21/go-bencode"
)

const (
	maxPacketSize = 64 * 1024

	protocolErrorCode = 203
	methodUnknownCode = 204
)

var (
	errInvalidPacket = errors.New("invalid krpc packet")
	errNotDHTRunning = errors.New("dht is not running")
)

type krpcArgs struct {
	id          string
	target      string
	infoHash    string
	token       string
	port        int64
	impliedPort int64
	hasPort     bool
	hasImplied  bool
}

type krpcMsg struct {
	t          string
	y          string
	q          string
	rID        string
	errMsg     string
	nodes      []nodeInfo
	token      []byte
	values     []string
	a          krpcArgs
	reannounce int64
	errCode    int64
	hasValues  bool
}

func decodeKRPC(data []byte) (krpcMsg, error) {
	if len(data) == 0 || len(data) > maxPacketSize || data[0] != 'd' {
		return krpcMsg{}, errInvalidPacket
	}

	var raw map[string]bencode.RawBytes
	if err := bencode.UnmarshalRelaxed(data, &raw); err != nil {
		return krpcMsg{}, errInvalidPacket
	}

	t, ok, err := rawString(raw, "t", true)
	if err != nil || !ok || len(t) == 0 || len(t) > 64 {
		return krpcMsg{}, errInvalidPacket
	}

	y, _, err := rawString(raw, "y", true)
	if err != nil {
		return krpcMsg{}, errInvalidPacket
	}

	m := krpcMsg{t: t, y: y}

	switch y {
	case "q":
		q, ok, err := rawString(raw, "q", true)
		if err != nil || !ok || q == "" {
			return krpcMsg{}, errInvalidPacket
		}
		aRaw, err := rawDict(raw, "a")
		if err != nil {
			return krpcMsg{}, errInvalidPacket
		}
		a, err := decodeArgs(aRaw)
		if err != nil {
			return krpcMsg{}, errInvalidPacket
		}
		m.q = q
		m.a = a
		return m, nil
	case "r":
		rRaw, err := rawDict(raw, "r")
		if err != nil {
			return krpcMsg{}, errInvalidPacket
		}
		id, ok, err := rawString(rRaw, "id", true)
		if err != nil || !ok || len(id) != 20 {
			return krpcMsg{}, errInvalidPacket
		}
		m.rID = id

		if nodes, ok, err := rawString(rRaw, "nodes", false); err != nil {
			return krpcMsg{}, errInvalidPacket
		} else if ok {
			parsed, err := decodeCompactNodes([]byte(nodes))
			if err != nil {
				return krpcMsg{}, errInvalidPacket
			}
			m.nodes = parsed
		}

		if nodes6, ok, err := rawString(rRaw, "nodes6", false); err != nil {
			return krpcMsg{}, errInvalidPacket
		} else if ok && len(nodes6)%38 != 0 {
			return krpcMsg{}, errInvalidPacket
		}

		if token, ok, err := rawString(rRaw, "token", false); err != nil {
			return krpcMsg{}, errInvalidPacket
		} else if ok {
			m.token = []byte(token)
		}

		if valuesRaw, exists := rRaw["values"]; exists {
			if len(valuesRaw) == 0 || valuesRaw[0] != 'l' {
				return krpcMsg{}, errInvalidPacket
			}
			var values []string
			if err := bencode.Unmarshal(valuesRaw, &values); err != nil {
				return krpcMsg{}, errInvalidPacket
			}
			for _, v := range values {
				if len(v) != 6 {
					return krpcMsg{}, errInvalidPacket
				}
			}
			m.values = values
			m.hasValues = true
		}

		if reannounce, ok, err := rawInt(rRaw, "reannounce", false); err != nil {
			return krpcMsg{}, errInvalidPacket
		} else if ok && reannounce > 0 {
			m.reannounce = reannounce
		}
		return m, nil
	case "e":
		eRaw, exists := raw["e"]
		if !exists || len(eRaw) == 0 || eRaw[0] != 'l' {
			return krpcMsg{}, errInvalidPacket
		}
		var list []bencode.RawBytes
		if err := bencode.Unmarshal(eRaw, &list); err != nil || len(list) != 2 {
			return krpcMsg{}, errInvalidPacket
		}
		if len(list[0]) == 0 || list[0][0] != 'i' {
			return krpcMsg{}, errInvalidPacket
		}
		if err := bencode.Unmarshal(list[0], &m.errCode); err != nil {
			return krpcMsg{}, errInvalidPacket
		}
		msgStr, err := decodeBencodeString(list[1])
		if err != nil {
			return krpcMsg{}, errInvalidPacket
		}
		m.errMsg = msgStr
		return m, nil
	default:
		return krpcMsg{}, errInvalidPacket
	}
}

func decodeArgs(raw map[string]bencode.RawBytes) (krpcArgs, error) {
	var a krpcArgs

	var err error
	a.id, _, err = rawString(raw, "id", false)
	if err != nil {
		return a, errInvalidPacket
	}
	a.target, _, err = rawString(raw, "target", false)
	if err != nil {
		return a, errInvalidPacket
	}
	a.infoHash, _, err = rawString(raw, "info_hash", false)
	if err != nil {
		return a, errInvalidPacket
	}
	a.token, _, err = rawString(raw, "token", false)
	if err != nil {
		return a, errInvalidPacket
	}
	a.port, a.hasPort, err = rawInt(raw, "port", false)
	if err != nil {
		return a, errInvalidPacket
	}
	a.impliedPort, a.hasImplied, err = rawInt(raw, "implied_port", false)
	if err != nil || (a.hasImplied && (a.impliedPort < 0 || a.impliedPort > 1)) {
		return a, errInvalidPacket
	}
	return a, nil
}

func decodeBencodeString(v bencode.RawBytes) (string, error) {
	if len(v) == 0 || v[0] < '0' || v[0] > '9' {
		return "", errInvalidPacket
	}
	var s string
	if err := bencode.Unmarshal(v, &s); err != nil {
		return "", errInvalidPacket
	}
	return s, nil
}

func rawDict(m map[string]bencode.RawBytes, key string) (map[string]bencode.RawBytes, error) {
	v, ok := m[key]
	if !ok || len(v) == 0 || v[0] != 'd' {
		return nil, errInvalidPacket
	}
	var out map[string]bencode.RawBytes
	if err := bencode.Unmarshal(v, &out); err != nil {
		return nil, errInvalidPacket
	}
	return out, nil
}

func rawString(m map[string]bencode.RawBytes, key string, required bool) (string, bool, error) {
	v, ok := m[key]
	if !ok {
		if required {
			return "", false, errInvalidPacket
		}
		return "", false, nil
	}
	s, err := decodeBencodeString(v)
	if err != nil {
		return "", false, err
	}
	return s, true, nil
}

func rawInt(m map[string]bencode.RawBytes, key string, required bool) (int64, bool, error) {
	v, ok := m[key]
	if !ok {
		if required {
			return 0, false, errInvalidPacket
		}
		return 0, false, nil
	}
	if len(v) < 3 || v[0] != 'i' {
		return 0, false, errInvalidPacket
	}
	var n int64
	if err := bencode.Unmarshal(v, &n); err != nil {
		return 0, false, errInvalidPacket
	}
	return n, true, nil
}

func appendKey(b []byte, key string) []byte {
	return bencode.AppendStr(b, key)
}

func encodePingQuery(t string, id NodeID) []byte {
	b := []byte{'d'}
	b = appendKey(b, "a")
	b = append(b, 'd')
	b = appendKey(b, "id")
	b = bencode.AppendStr(b, string(id[:]))
	b = append(b, 'e')
	b = appendKey(b, "q")
	b = bencode.AppendStr(b, "ping")
	b = appendKey(b, "t")
	b = bencode.AppendStr(b, t)
	b = appendKey(b, "y")
	b = bencode.AppendStr(b, "q")
	return append(b, 'e')
}

func encodeFindNodeQuery(t string, id, target NodeID) []byte {
	b := []byte{'d'}
	b = appendKey(b, "a")
	b = append(b, 'd')
	b = appendKey(b, "id")
	b = bencode.AppendStr(b, string(id[:]))
	b = appendKey(b, "target")
	b = bencode.AppendStr(b, string(target[:]))
	b = append(b, 'e')
	b = appendKey(b, "q")
	b = bencode.AppendStr(b, "find_node")
	b = appendKey(b, "t")
	b = bencode.AppendStr(b, t)
	b = appendKey(b, "y")
	b = bencode.AppendStr(b, "q")
	return append(b, 'e')
}

func encodeGetPeersQuery(t string, id NodeID, infoHash [20]byte) []byte {
	b := []byte{'d'}
	b = appendKey(b, "a")
	b = append(b, 'd')
	b = appendKey(b, "id")
	b = bencode.AppendStr(b, string(id[:]))
	b = appendKey(b, "info_hash")
	b = bencode.AppendStr(b, string(infoHash[:]))
	b = append(b, 'e')
	b = appendKey(b, "q")
	b = bencode.AppendStr(b, "get_peers")
	b = appendKey(b, "t")
	b = bencode.AppendStr(b, t)
	b = appendKey(b, "y")
	b = bencode.AppendStr(b, "q")
	return append(b, 'e')
}

func encodeAnnounceQuery(t string, id NodeID, infoHash [20]byte, port uint16, token []byte, impliedPort bool) []byte {
	b := []byte{'d'}
	b = appendKey(b, "a")
	b = append(b, 'd')
	b = appendKey(b, "id")
	b = bencode.AppendStr(b, string(id[:]))
	if impliedPort {
		b = appendKey(b, "implied_port")
		b = bencode.AppendInt(b, 1)
	}
	b = appendKey(b, "info_hash")
	b = bencode.AppendStr(b, string(infoHash[:]))
	if !impliedPort {
		b = appendKey(b, "port")
		b = bencode.AppendInt(b, int64(port))
	}
	b = appendKey(b, "token")
	b = bencode.AppendBytes(b, token)
	b = append(b, 'e')
	b = appendKey(b, "q")
	b = bencode.AppendStr(b, "announce_peer")
	b = appendKey(b, "t")
	b = bencode.AppendStr(b, t)
	b = appendKey(b, "y")
	b = bencode.AppendStr(b, "q")
	return append(b, 'e')
}

func encodePingReply(t string, id NodeID) []byte {
	return encodeIDReply(t, id, nil)
}

func encodeFindNodeReply(t string, id NodeID, nodes []nodeInfo) []byte {
	compact := encodeCompactNodes(nodes)
	extra := make([]byte, 0, len(compact)+10)
	extra = appendKey(extra, "nodes")
	extra = bencode.AppendBytes(extra, compact)
	return encodeIDReply(t, id, extra)
}

func encodeGetPeersReply(t string, id NodeID, token []byte, values []string, nodes []nodeInfo) []byte {
	extra := make([]byte, 0, 256)
	if len(values) == 0 {
		compact := encodeCompactNodes(nodes)
		extra = appendKey(extra, "nodes")
		extra = bencode.AppendBytes(extra, compact)
	}
	extra = appendKey(extra, "token")
	extra = bencode.AppendBytes(extra, token)
	if len(values) > 0 {
		extra = appendKey(extra, "values")
		extra = append(extra, 'l')
		for _, v := range values {
			extra = bencode.AppendStr(extra, v)
		}
		extra = append(extra, 'e')
	}
	return encodeIDReply(t, id, extra)
}

func encodeAnnounceReply(t string, id NodeID, reannounceSec int64) []byte {
	extra := make([]byte, 0, 20)
	if reannounceSec > 0 {
		extra = appendKey(extra, "reannounce")
		extra = bencode.AppendInt(extra, reannounceSec)
	}
	return encodeIDReply(t, id, extra)
}

// encodeIDReply builds a reply whose r dict has keys id followed by pre-encoded
// extra fields that must already be in sorted key order after "id".
func encodeIDReply(t string, id NodeID, extraRFields []byte) []byte {
	b := []byte{'d'}
	b = appendKey(b, "r")
	b = append(b, 'd')
	b = appendKey(b, "id")
	b = bencode.AppendStr(b, string(id[:]))
	b = append(b, extraRFields...)
	b = append(b, 'e')
	b = appendKey(b, "t")
	b = bencode.AppendStr(b, t)
	b = appendKey(b, "y")
	b = bencode.AppendStr(b, "r")
	return append(b, 'e')
}

func encodeErrorReply(t string, code int64, msg string) []byte {
	b := []byte{'d'}
	b = appendKey(b, "e")
	b = append(b, 'l')
	b = bencode.AppendInt(b, code)
	b = bencode.AppendStr(b, msg)
	b = append(b, 'e')
	b = appendKey(b, "t")
	b = bencode.AppendStr(b, t)
	b = appendKey(b, "y")
	b = bencode.AppendStr(b, "e")
	return append(b, 'e')
}

func encodeCompactNodes(nodes []nodeInfo) []byte {
	out := make([]byte, 0, len(nodes)*26)
	for _, n := range nodes {
		if !n.addr.IsValid() || n.addr.Port() == 0 {
			continue
		}
		ip := n.addr.Addr().Unmap()
		if !ip.Is4() {
			continue
		}
		v4 := ip.As4()
		out = append(out, n.id[:]...)
		out = append(out, v4[:]...)
		out = binary.BigEndian.AppendUint16(out, n.addr.Port())
	}
	return out
}

func decodeCompactNodes(b []byte) ([]nodeInfo, error) {
	if len(b)%26 != 0 {
		return nil, errInvalidPacket
	}
	out := make([]nodeInfo, 0, len(b)/26)
	for off := 0; off < len(b); off += 26 {
		chunk := b[off : off+26]
		var id NodeID
		copy(id[:], chunk[:20])
		var ip [4]byte
		copy(ip[:], chunk[20:24])
		port := binary.BigEndian.Uint16(chunk[24:26])
		out = append(out, nodeInfo{
			id:   id,
			addr: netip.AddrPortFrom(netip.AddrFrom4(ip), port),
		})
	}
	return out, nil
}

func encodeCompactNodes6(nodes []nodeInfo) []byte {
	out := make([]byte, 0, len(nodes)*38)
	for _, n := range nodes {
		if !n.addr.IsValid() || n.addr.Port() == 0 || !n.addr.Addr().Is6() {
			continue
		}
		v6 := n.addr.Addr().As16()
		out = append(out, n.id[:]...)
		out = append(out, v6[:]...)
		out = binary.BigEndian.AppendUint16(out, n.addr.Port())
	}
	return out
}

func decodeCompactNodes6(b []byte) ([]nodeInfo, error) {
	if len(b)%38 != 0 {
		return nil, errInvalidPacket
	}
	out := make([]nodeInfo, 0, len(b)/38)
	for off := 0; off < len(b); off += 38 {
		chunk := b[off : off+38]
		var id NodeID
		copy(id[:], chunk[:20])
		var ip [16]byte
		copy(ip[:], chunk[20:36])
		port := binary.BigEndian.Uint16(chunk[36:38])
		out = append(out, nodeInfo{
			id:   id,
			addr: netip.AddrPortFrom(netip.AddrFrom16(ip), port),
		})
	}
	return out, nil
}

func compactValueString(addr netip.AddrPort) string {
	v4 := addr.Addr().As4()
	var b [6]byte
	copy(b[:4], v4[:])
	binary.BigEndian.PutUint16(b[4:], addr.Port())
	return string(b[:])
}

func decodeCompactValue(s string) (netip.AddrPort, bool) {
	if len(s) != 6 {
		return netip.AddrPort{}, false
	}
	var ip [4]byte
	copy(ip[:], s[:4])
	port := binary.BigEndian.Uint16([]byte(s[4:6]))
	if port == 0 {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(netip.AddrFrom4(ip), port), true
}

func nodeIDFromString(s string) (NodeID, bool) {
	var id NodeID
	if len(s) != 20 {
		return id, false
	}
	copy(id[:], s)
	return id, true
}

func remoteError(code int64, msg string) error {
	return fmt.Errorf("dht remote error %d: %s", code, msg)
}
