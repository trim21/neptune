// Copyright 2024 trim21 <trim21.me@gmail.com>
// SPDX-License-Identifier: GPL-3.0-only

package proto_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"neptune/internal/proto"
)

func TestSendIndexOnly(t *testing.T) {
	var b bytes.Buffer

	require.NoError(t, proto.SendIndexOnly(&b, proto.Suggest, 0x01020304))

	require.Equal(t, "\x00\x00\x00\x05\x0d\x01\x02\x03\x04", b.String())
}
