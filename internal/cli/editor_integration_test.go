// Copyright 2026 Christopher O'Connell
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jwriteclub/spec/internal/proposal"
)

// TestEditorCLIProcess reuses the real CLI entry point in separate processes
// so each command has its own locks, filesystem observations and stdio.
func TestEditorCLIProcess(t *testing.T) {
	index := slices.Index(os.Args, "--")
	if index < 0 || os.Getenv("SPEC_EDITOR_TEST_PROCESS") != "1" {
		return
	}
	os.Exit(Run(os.Args[index+1:], Env{
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
	}))
}

func editorTestCommand(ctx context.Context, setup *inferSetup, args ...string) *exec.Cmd {
	childArgs := append([]string{"-test.run=^TestEditorCLIProcess$", "--"}, args...)
	cmd := exec.CommandContext(ctx, os.Args[0], childArgs...)
	cmd.Dir = setup.dir
	cmd.Env = cmd.Environ()
	for key, value := range setup.env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.Env = append(cmd.Env, "SPEC_EDITOR_TEST_PROCESS=1")
	return cmd
}

type editorTestPeer struct {
	t       *testing.T
	encoder *json.Encoder
	decoder *json.Decoder
	nextID  int
}

type editorTestMessage struct {
	ID     int             `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

func (p *editorTestPeer) read() editorTestMessage {
	p.t.Helper()
	var message editorTestMessage
	require.NoError(p.t, p.decoder.Decode(&message))
	return message
}

func (p *editorTestPeer) send(method string, params any) int {
	p.t.Helper()
	p.nextID++
	require.NoError(p.t, p.encoder.Encode(map[string]any{
		"jsonrpc": "2.0", "id": p.nextID, "method": method, "params": params,
	}))
	return p.nextID
}

func (p *editorTestPeer) response(id int) editorTestMessage {
	p.t.Helper()
	for {
		message := p.read()
		if message.Method != "" {
			continue
		}
		require.Equal(p.t, id, message.ID)
		return message
	}
}

func (p *editorTestPeer) request(method string, params any) json.RawMessage {
	p.t.Helper()
	message := p.response(p.send(method, params))
	require.Empty(p.t, message.Error, "%s returned %s", method, message.Error)
	require.NotEmpty(p.t, message.Result, "%s returned no result", method)
	return message.Result
}

func startEditorTestPeer(t *testing.T, ctx context.Context, setup *inferSetup) (*editorTestPeer, io.Closer, *exec.Cmd) {
	t.Helper()
	cmd := editorTestCommand(ctx, setup, "editor", "--stdio")
	in, err := cmd.StdinPipe()
	require.NoError(t, err)
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = in.Close()
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return &editorTestPeer{t: t, encoder: json.NewEncoder(in), decoder: json.NewDecoder(out)}, in, cmd
}

func editorTestDecode[T any](t *testing.T, raw json.RawMessage) T {
	t.Helper()
	var decoded T
	require.NoError(t, json.Unmarshal(raw, &decoded))
	return decoded
}

func TestEditorSharesProposalsWithSeparateCLI(t *testing.T) {
	requireGit(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	reply := modelReply{Summary: "Mention the new bound", Findings: []modelFinding{proseFix}}
	setup := setupInfer(t, okReply(reply.json(t)))
	write(t, setup.dir, "body.md", timingNew+"\n")
	peer, input, process := startEditorTestPeer(t, ctx, setup)

	handshake := editorTestDecode[struct {
		SessionID       string `json:"sessionId"`
		ProtocolVersion int    `json:"protocolVersion"`
	}](t, peer.request("initialize", map[string]any{"protocolVersions": []int{1}}))
	require.Equal(t, 1, handshake.ProtocolVersion)
	require.NotEmpty(t, handshake.SessionID)
	session := map[string]any{"sessionId": handshake.SessionID}
	type draft struct {
		ID       string `json:"id"`
		Text     string `json:"text"`
		Revision uint64 `json:"revision"`
		Dirty    bool   `json:"dirty"`
	}
	edit := editorTestDecode[draft](t, peer.request("document.open", map[string]any{
		"sessionId": handshake.SessionID, "path": "other.spec.md",
	}))
	end := map[string]int{"line": strings.Count(edit.Text, "\n"), "character": 0}
	editParams := map[string]any{
		"sessionId": handshake.SessionID, "mutationId": 1,
		"documentId": edit.ID, "expectedRevision": edit.Revision,
		"edits": []any{map[string]any{
			"range": map[string]any{"start": end, "end": end}, "text": "\nThe queue is shared.\n",
		}},
	}
	changed := editorTestDecode[draft](t, peer.request("document.edit", editParams))
	require.Equal(t, changed, editorTestDecode[draft](t, peer.request("document.edit", editParams)))
	require.True(t, changed.Dirty)
	require.Equal(t, otherSpec, readFile(t, setup.dir, "other.spec.md"))
	peer.request("document.save", map[string]any{
		"sessionId": handshake.SessionID, "mutationId": 2,
		"documentId": changed.ID, "expectedRevision": changed.Revision,
	})
	require.Equal(t, changed.Text, readFile(t, setup.dir, "other.spec.md"))

	type snapshot struct {
		Sequence  uint64 `json:"sequence"`
		Proposals []struct {
			ID string `json:"id"`
		} `json:"proposals"`
	}
	before := editorTestDecode[snapshot](t, peer.request("session.snapshot", session))
	submit := editorTestCommand(ctx, setup, "--json", "change", "Frame.Timing", "--body-file", "body.md",
		"--why", "bound fragment length", "--by", "integration-agent")
	output, err := submit.Output()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", output)
	require.Equal(t, exitPending, exit.ExitCode(), "%s", output)
	filed := filedOf(t, decodeEnvelope(t, result{code: exit.ExitCode(), stdout: string(output), stderr: string(exit.Stderr)}, submit.Args))
	require.Len(t, filed.Proposals, 1)
	proposalID := filed.Proposals[0].ID

	for {
		event := peer.read()
		require.Equal(t, "session.event", event.Method)
		params := editorTestDecode[struct {
			Sequence uint64 `json:"sequence"`
		}](t, event.Params)
		if params.Sequence <= before.Sequence {
			continue
		}
		state := editorTestDecode[snapshot](t, peer.request("session.snapshot", session))
		if slices.ContainsFunc(state.Proposals, func(item struct {
			ID string `json:"id"`
		}) bool {
			return item.ID == proposalID
		}) {
			break
		}
	}

	review := editorTestDecode[struct {
		Revision uint64 `json:"revision"`
	}](t, peer.request("proposal.get", map[string]any{"sessionId": handshake.SessionID, "proposalId": proposalID}))
	document := editorTestDecode[draft](t, peer.request("document.open", map[string]any{
		"sessionId": handshake.SessionID, "path": "demo.spec.md",
	}))
	staged := editorTestDecode[struct {
		Documents []draft `json:"documents"`
		Applied   []int   `json:"applied"`
	}](t, peer.request("proposal.applyHunks", map[string]any{
		"sessionId": handshake.SessionID, "mutationId": 3,
		"proposalId": proposalID, "expectedRevision": review.Revision,
		"hunks": []int{1, 2}, "expectedDraftRevisions": map[string]uint64{document.ID: document.Revision},
	}))
	require.Equal(t, []int{1, 2}, staged.Applied)
	require.Len(t, staged.Documents, 1)
	require.True(t, staged.Documents[0].Dirty)
	require.Equal(t, baseSpec, readFile(t, setup.dir, "demo.spec.md"))
	peer.request("document.save", map[string]any{
		"sessionId": handshake.SessionID, "mutationId": 4,
		"documentId": document.ID, "expectedRevision": staged.Documents[0].Revision,
	})
	require.Contains(t, readFile(t, setup.dir, "demo.spec.md"), timingNew)
	require.Contains(t, readFile(t, setup.dir, "demo.spec.md"), proseFix.Replace)

	read := editorTestCommand(ctx, setup, "--json", "proposal", proposalID)
	output, err = read.Output()
	require.NoError(t, err, "%s", output)
	var recorded proposalData
	decodeEnvelope(t, result{stdout: string(output)}, read.Args).decode(t, &recorded)
	require.Equal(t, proposal.StatusApplied, recorded.Proposal.Status)
	badClose := peer.response(peer.send("session.close", map[string]any{"sessionId": "previous-session"}))
	require.Contains(t, string(badClose.Error), "stale_session")
	peer.request("session.close", session)
	require.NoError(t, input.Close())
	require.NoError(t, process.Wait())
}

func TestEditorServesSnapshotsWhileAnswerChecksRun(t *testing.T) {
	requireGit(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	first := okReply(modelReply{Summary: "Unclear", Questions: []string{"Which limit?"}}.json(t))
	second := okReply(modelReply{Summary: "Resolved"}.json(t))
	var calls atomic.Int64
	setup := setupInfer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			first(w, r)
			return
		}
		close(started)
		select {
		case <-release:
			second(w, r)
		case <-r.Context().Done():
		}
	})
	defer close(release)
	write(t, setup.dir, "demo.spec.md", strings.Replace(baseSpec, timingOld, timingNew, 1))
	filed := setup.run(t, "propose", "Frame.Timing", "--keep", "--source", "human", "--why", "refine limit")
	require.Equal(t, exitPending, filed.code, filed.stdout)
	p := filedOf(t, filed).Proposals[0]
	peer, input, process := startEditorTestPeer(t, ctx, setup)
	peer.request("initialize", map[string]any{"protocolVersions": []int{1}})
	peer.send("proposal.answer", map[string]any{
		"mutationId": 1, "proposalId": p.ID, "expectedRevision": p.Revision,
		"question": 0, "answer": "5 seconds",
	})
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("answer did not reach the provider")
	}
	snapshot := editorTestDecode[struct {
		Jobs []struct {
			ProposalID string `json:"proposalId"`
			Method     string `json:"method"`
		} `json:"jobs"`
	}](t, peer.request("session.snapshot", nil))
	require.Len(t, snapshot.Jobs, 1)
	require.Equal(t, p.ID, snapshot.Jobs[0].ProposalID)
	require.Equal(t, "proposal.answer", snapshot.Jobs[0].Method)
	require.NoError(t, input.Close(), "a disconnected peer cancels the outstanding answer")
	require.NoError(t, process.Wait())
}
