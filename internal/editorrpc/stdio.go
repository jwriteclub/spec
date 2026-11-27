// Copyright 2026 Christopher O'Connell
// SPDX-License-Identifier: Apache-2.0

// Package editorrpc implements the line framed JSON-RPC transport used by
// external Spec editors.
package editorrpc

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"runtime/debug"
	"sync"

	"github.com/jwriteclub/spec/internal/project"
	"github.com/jwriteclub/spec/internal/tui"
	"github.com/jwriteclub/spec/internal/workflow"
)

const ProtocolVersion = 1
const maxFrame = 4 << 20

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}
type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Serve runs one stdio editor session. It returns when stdin closes or the
// peer requests session.close.
func Serve(ctx context.Context, in io.Reader, out io.Writer, root string, wf *workflow.Workflow) error {
	ctx, cancel := context.WithCancel(ctx)
	var sess *tui.EditorSession
	defer func() {
		cancel()
		if reader, ok := in.(io.ReadCloser); ok {
			_ = reader.Close()
		}
		if sess != nil {
			sess.Close()
		}
	}()
	enc := &writer{w: bufio.NewWriter(out)}
	lines := make(chan []byte)
	readErr := make(chan error, 1)
	go func() {
		s := bufio.NewScanner(in)
		s.Buffer(make([]byte, 64*1024), maxFrame)
		for s.Scan() {
			select {
			case lines <- append([]byte(nil), s.Bytes()...):
			case <-ctx.Done():
				return
			}
		}
		if err := s.Err(); err != nil {
			readErr <- err
		} else {
			readErr <- io.EOF
		}
	}()
	var sessionID string
	initialized := false
	highestMutation := uint64(0)
	type cachedMutation struct {
		fingerprint string
		result      any
		rpcErr      *rpcError
	}
	type pendingMutation struct {
		id          uint64
		fingerprint string
		replies     []json.RawMessage
	}
	type mutationResult struct {
		value any
		err   *rpcError
	}
	jobDone := make(chan mutationResult, 1)
	var pending *pendingMutation
	mutations := map[uint64]cachedMutation{}
	mutationOrder := []uint64{}
	remember := func(id uint64, fingerprint string, result mutationResult) {
		mutations[id] = cachedMutation{fingerprint: fingerprint, result: result.value, rpcErr: result.err}
		mutationOrder = append(mutationOrder, id)
		if len(mutationOrder) > 128 {
			evicted := mutationOrder[0]
			mutationOrder = mutationOrder[1:]
			delete(mutations, evicted)
		}
	}
	for {
		var events <-chan tui.EditorEvent
		if sess != nil {
			events = sess.Changes()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-readErr:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case result := <-jobDone:
			remember(pending.id, pending.fingerprint, result)
			for _, id := range pending.replies {
				if err := enc.write(rpcResponse{JSONRPC: "2.0", ID: id, Result: result.value, Error: result.err}); err != nil {
					return err
				}
			}
			pending = nil
		case event := <-events:
			params := struct {
				SessionID string `json:"sessionId"`
				tui.EditorEvent
			}{sessionID, event}
			if err := enc.write(map[string]any{"jsonrpc": "2.0", "method": "session.event", "params": params}); err != nil {
				return err
			}
		case line := <-lines:
			var req rpcRequest
			if err := json.Unmarshal(line, &req); err != nil || req.JSONRPC != "2.0" || req.Method == "" {
				if err := enc.write(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "malformed JSON-RPC frame", Data: map[string]any{"code": "protocol_error"}}}); err != nil {
					return err
				}
				continue
			}
			if len(req.ID) == 0 { // Client notifications do not produce responses.
				continue
			}
			replyLater := false
			result, rpcErr, closeAfter := func() (any, *rpcError, bool) {
				if req.Method == "initialize" {
					if initialized {
						return nil, specError("already_initialized", "session is already initialized", nil), false
					}
					var p struct {
						ProtocolVersions []int `json:"protocolVersions"`
					}
					if json.Unmarshal(req.Params, &p) != nil {
						return nil, specError("invalid_params", "protocolVersions is required", nil), false
					}
					ok := false
					for _, v := range p.ProtocolVersions {
						if v == ProtocolVersion {
							ok = true
						}
					}
					if !ok {
						return nil, specError("unsupported_protocol", "no mutually supported protocol version", map[string]any{"supportedVersions": []int{ProtocolVersion}}), false
					}
					opened, err := tui.OpenEditorSession(root, wf)
					if err != nil {
						var held *project.LockHeldError
						if errors.As(err, &held) {
							return nil, specError("lock_contention", err.Error(), held.Record), false
						}
						var missing *project.NotFoundError
						if errors.As(err, &missing) {
							return nil, specError("no_project", err.Error(), missing.Suggestions), false
						}
						return nil, specError("project_unavailable", err.Error(), nil), false
					}
					sess = opened
					sessionID = randomID()
					initialized = true
					return map[string]any{"protocolVersion": ProtocolVersion, "specVersion": releaseVersion(), "sessionId": sessionID, "root": opened.Root(), "positionEncoding": "utf-16",
						"capabilities": []string{"check.run", "proposal.preview", "document.reading", "proposal.recheck", "commit.create", "proposal.saveDrafts"}}, nil, false
				}
				if !initialized {
					return nil, specError("not_initialized", "initialize must be the first request", nil), false
				}
				params := req.Params
				var m map[string]json.RawMessage
				if len(params) > 0 && string(params) != "null" {
					if json.Unmarshal(params, &m) != nil {
						return nil, specError("invalid_params", "params must be an object", nil), false
					}
				} else {
					m = map[string]json.RawMessage{}
				}
				if raw := m["sessionId"]; len(raw) > 0 {
					var got string
					_ = json.Unmarshal(raw, &got)
					if got != sessionID {
						return nil, specError("stale_session", "sessionId does not match this session", nil), false
					}
				} else {
					m["sessionId"], _ = json.Marshal(sessionID)
				}
				if mutationMethod(req.Method) {
					var id uint64
					if json.Unmarshal(m["mutationId"], &id) != nil || id == 0 {
						return nil, specError("invalid_params", "mutationId must be a positive integer", nil), false
					}
					fingerprintBytes, _ := json.Marshal(map[string]any{"method": req.Method, "params": m})
					sum := sha256.Sum256(fingerprintBytes)
					fingerprint := hex.EncodeToString(sum[:])
					if prior, ok := mutations[id]; ok {
						if prior.fingerprint != fingerprint {
							return nil, specError("mutation_id_reused", "mutationId was already used with different arguments", nil), false
						}
						return prior.result, prior.rpcErr, false
					}
					if pending != nil && id == pending.id {
						if fingerprint != pending.fingerprint {
							return nil, specError("mutation_id_reused", "mutationId was already used with different arguments", nil), false
						}
						if len(pending.replies) >= 128 {
							return nil, specError("busy", "the editor has too many pending replies", nil), false
						}
						pending.replies = append(pending.replies, req.ID)
						replyLater = true
						return nil, nil, false
					}
					if id <= highestMutation {
						return nil, specError("unknown_outcome", "mutation ID was already reserved or evicted; it will not be executed again", nil), false
					}
					if pending != nil {
						return nil, specError("busy", "wait for the current editor mutation to finish", nil), false
					}
					highestMutation = id
					params, _ = json.Marshal(m)
					if req.Method == "proposal.answer" || req.Method == "check.run" || req.Method == "proposal.recheck" || req.Method == "commit.create" || req.Method == "commit.draft" {
						pending = &pendingMutation{id: id, fingerprint: fingerprint, replies: []json.RawMessage{req.ID}}
						go func(method string, params json.RawMessage) {
							v, e := sess.Call(ctx, method, params)
							jobDone <- mutationResult{value: v, err: toRPCError(e)}
						}(req.Method, params)
						replyLater = true
						return nil, nil, false
					}
					v, e := sess.Call(ctx, req.Method, params)
					callErr := toRPCError(e)
					remember(id, fingerprint, mutationResult{value: v, err: callErr})
					return v, callErr, false
				}
				if pending != nil && req.Method == "session.close" {
					return nil, specError("busy", "wait for the current editor mutation to finish", nil), false
				}
				params, _ = json.Marshal(m)
				v, e := sess.Call(ctx, req.Method, params)
				if e != nil {
					return nil, toRPCError(e), false
				}
				if req.Method == "session.snapshot" {
					if snapshot, ok := v.(map[string]any); ok {
						snapshot["sessionId"] = sessionID
						snapshot["highestMutation"] = highestMutation
					}
				}
				return v, nil, req.Method == "session.close"
			}()
			if replyLater {
				continue
			}
			if err := enc.write(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result, Error: rpcErr}); err != nil {
				return err
			}
			if closeAfter {
				return nil
			}
		}
	}
}

func toRPCError(e *tui.EditorError) *rpcError {
	if e == nil {
		return nil
	}
	return specError(e.Code, e.Message, e.Data)
}
func specError(code, message string, data any) *rpcError {
	return &rpcError{Code: -32000, Message: message, Data: map[string]any{"code": code, "details": data}}
}
func mutationMethod(s string) bool {
	switch s {
	case "document.edit", "document.undo", "document.redo", "document.save", "document.discard", "proposal.applyHunks", "proposal.saveDrafts", "proposal.answer", "proposal.reject", "proposal.recheck", "check.run", "commit.create", "commit.draft":
		return true
	}
	return false
}
func randomID() string {
	var b [8]byte
	if _, e := rand.Read(b[:]); e != nil {
		return "es_unknown"
	}
	return "es_" + hex.EncodeToString(b[:])
}
func releaseVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		if info.Main.Version != "" && info.Main.Version != "(devel)" {
			return info.Main.Version
		}
	}
	return "development"
}

type writer struct {
	mu sync.Mutex
	w  *bufio.Writer
}

func (w *writer) write(v any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	if len(b) >= maxFrame {
		response, ok := v.(rpcResponse)
		if !ok {
			return nil // A subsequent invalidation exposes the sequence gap.
		}
		response.Result = nil
		response.Error = specError("frame_too_large", "the editor response exceeds the protocol frame limit", nil)
		b, e = json.Marshal(response)
		if e != nil || len(b) >= maxFrame {
			return errors.New("editor response ID exceeds the protocol frame limit")
		}
	}
	if _, e = w.w.Write(append(b, '\n')); e != nil {
		return e
	}
	return w.w.Flush()
}
