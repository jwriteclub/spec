// Copyright 2026 Christopher O'Connell
// SPDX-License-Identifier: Apache-2.0

package editorrpc

import (
	"bufio"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInitializeRejectsUnsupportedVersionAsJSONRPCError(t *testing.T) {
	var out strings.Builder
	err := Serve(context.Background(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersions":[99]}}`+"\n"), &out, t.TempDir(), nil)
	require.NoError(t, err)
	var got struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Error   struct {
			Code int `json:"code"`
			Data struct {
				Code string `json:"code"`
			} `json:"data"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(out.String())), &got))
	require.Equal(t, "2.0", got.JSONRPC)
	require.Equal(t, 1, got.ID)
	require.Equal(t, -32000, got.Error.Code)
	require.Equal(t, "unsupported_protocol", got.Error.Data.Code)
}

func TestMalformedFrameReturnsParseError(t *testing.T) {
	var out strings.Builder
	err := Serve(context.Background(), strings.NewReader("{oops}\n"), &out, t.TempDir(), nil)
	require.NoError(t, err)
	var got struct {
		Error struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(out.String())), &got))
	require.Equal(t, -32700, got.Error.Code)
}

func TestOversizedResponseLeavesTransportUsable(t *testing.T) {
	var out strings.Builder
	wire := writer{w: bufio.NewWriter(&out)}
	require.NoError(t, wire.write(rpcResponse{
		JSONRPC: "2.0", ID: json.RawMessage("1"), Result: strings.Repeat("x", maxFrame),
	}))
	require.NoError(t, wire.write(rpcResponse{
		JSONRPC: "2.0", ID: json.RawMessage("2"), Result: "available",
	}))

	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	require.Len(t, lines, 2)
	require.Less(t, len(lines[0]), maxFrame)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"the editor response exceeds the protocol frame limit","data":{"code":"frame_too_large","details":null}}}`, lines[0])
	require.JSONEq(t, `{"jsonrpc":"2.0","id":2,"result":"available"}`, lines[1])
}
