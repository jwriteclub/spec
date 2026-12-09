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

func TestEditorChecksAndGuardsProposalPreview(t *testing.T) {
	requireGit(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	reply := modelReply{Summary: "No contradictions found"}.json(t)
	setup := setupInfer(t, okReply(reply))
	changed := strings.Replace(baseSpec, timingOld, timingNew, 1)
	write(t, setup.dir, "demo.spec.md", changed)
	peer, input, process := startEditorTestPeer(t, ctx, setup)
	handshake := editorTestDecode[struct {
		Capabilities []string `json:"capabilities"`
	}](t, peer.request("initialize", map[string]any{"protocolVersions": []int{1}}))
	require.Contains(t, handshake.Capabilities, "check.run")
	type preview struct {
		Revision string `json:"revision"`
		Anchors  []struct {
			Name   string `json:"name"`
			Before string `json:"before"`
			After  string `json:"after"`
		} `json:"anchors"`
	}
	plan := editorTestDecode[preview](t, peer.request("check.preview", nil))
	require.Len(t, plan.Anchors, 1)
	require.Equal(t, "Frame.Timing", plan.Anchors[0].Name)
	require.Equal(t, timingOld, plan.Anchors[0].Before)
	require.Equal(t, timingNew, plan.Anchors[0].After)

	changed = strings.Replace(changed, "at most 5 s", "at most 7 s", 1)
	write(t, setup.dir, "demo.spec.md", changed)
	args := map[string]any{
		"mode": "propose", "mutationId": 1, "names": []string{"Frame.Timing"},
		"reason": "Review the timing bound", "previewRevision": plan.Revision,
	}
	stale := peer.response(peer.send("check.run", args))
	require.Contains(t, string(stale.Error), "proposal_preview_changed")
	require.Equal(t, changed, readFile(t, setup.dir, "demo.spec.md"))
	bodies, _ := setup.srv.requests()
	require.Empty(t, bodies)

	type result struct {
		Message     string   `json:"message"`
		ProposalIDs []string `json:"proposalIds"`
	}
	analysis := editorTestDecode[result](t, peer.request("check.run", map[string]any{"mode": "analyze", "mutationId": 2}))
	require.Equal(t, "No contradictions found", analysis.Message)
	check := editorTestDecode[result](t, peer.request("check.run", map[string]any{"mode": "check", "mutationId": 3}))
	require.Contains(t, check.Message, "kept them in place")
	require.Equal(t, changed, readFile(t, setup.dir, "demo.spec.md"))

	plan = editorTestDecode[preview](t, peer.request("check.preview", nil))
	args["mutationId"] = 4
	args["previewRevision"] = plan.Revision
	filed := editorTestDecode[result](t, peer.request("check.run", args))
	require.Len(t, filed.ProposalIDs, 1)
	require.Equal(t, baseSpec, readFile(t, setup.dir, "demo.spec.md"))
	viewed := setup.run(t, "proposal", filed.ProposalIDs[0])
	require.Equal(t, 0, viewed.code, viewed.stdout)
	var recorded proposalData
	viewed.decode(t, &recorded)
	require.Equal(t, proposal.StatusPending, recorded.Proposal.Status)
	require.Contains(t, recorded.Proposal.Primary.NewText, "at most 7 s")
	require.Equal(t, "Review the timing bound", recorded.Proposal.Why)
	peer.request("session.close", nil)
	require.NoError(t, input.Close())
	require.NoError(t, process.Wait())
}

func TestEditorCommitUsesReviewedSelection(t *testing.T) {
	requireGit(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	setup := setupInfer(t, okReply(`{"subject":"spec: cap fragment duration","body":""}`))
	const oldProse = "Prose that mentions $Frame.Order for the reader."
	const newProse = "A separate comment about $Frame.Order."
	const laterProse = "An unrelated edit about $Frame.Order."
	replaceIn(t, setup.dir, "demo.spec.md", timingOld, timingNew)
	replaceIn(t, setup.dir, "demo.spec.md", oldProse, newProse)
	peer, input, process := startEditorTestPeer(t, ctx, setup)
	peer.request("initialize", map[string]any{"protocolVersions": []int{1}})
	type commitPreview struct {
		Revision string   `json:"revision"`
		Approval string   `json:"approval"`
		Patch    string   `json:"patch"`
		Trailers []string `json:"trailers"`
		Changes  []struct {
			ID    string `json:"id"`
			Label string `json:"label"`
		} `json:"changes"`
	}
	review := func() commitPreview {
		t.Helper()
		inventory := editorTestDecode[commitPreview](t, peer.request("commit.preview", nil))
		require.Len(t, inventory.Changes, 2)
		i := slices.IndexFunc(inventory.Changes, func(c struct {
			ID    string `json:"id"`
			Label string `json:"label"`
		}) bool {
			return c.Label == "$Frame.Timing"
		})
		require.NotEqual(t, -1, i)
		plan := editorTestDecode[commitPreview](t, peer.request("commit.preview", map[string]any{
			"previewRevision": inventory.Revision, "changeIds": []string{inventory.Changes[i].ID},
		}))
		require.Contains(t, plan.Patch, "at most 5 s")
		require.NotContains(t, plan.Patch, newProse)
		require.NotContains(t, plan.Patch, laterProse)
		require.Len(t, plan.Trailers, 1)
		require.Contains(t, plan.Trailers[0], "Spec-Change:")
		return plan
	}
	plan := review()
	draft := editorTestDecode[struct {
		Message string `json:"message"`
	}](t, peer.request("commit.draft", map[string]any{"previewRevision": plan.Approval, "mutationId": 1}))
	require.Equal(t, "spec: cap fragment duration", draft.Message)

	head := git(t, setup.dir, "rev-parse", "HEAD")
	replaceIn(t, setup.dir, "demo.spec.md", newProse, laterProse)
	stale := peer.response(peer.send("commit.create", map[string]any{
		"previewRevision": plan.Approval, "message": "spec: use a revised subject", "mutationId": 2,
	}))
	require.Contains(t, string(stale.Error), "Saved files or HEAD changed")
	require.Equal(t, head, git(t, setup.dir, "rev-parse", "HEAD"))

	plan = review()
	receipt := editorTestDecode[struct {
		Commit string `json:"commit"`
	}](t, peer.request("commit.create", map[string]any{
		"previewRevision": plan.Approval, "message": "spec: use a revised subject", "mutationId": 3,
	}))
	require.Equal(t, strings.TrimSpace(git(t, setup.dir, "rev-parse", "HEAD")), receipt.Commit)
	committed := git(t, setup.dir, "show", "HEAD:demo.spec.md")
	require.Contains(t, committed, timingNew)
	require.Contains(t, committed, oldProse)
	require.NotContains(t, committed, laterProse)
	require.Contains(t, readFile(t, setup.dir, "demo.spec.md"), laterProse)
	message := git(t, setup.dir, "log", "-1", "--format=%B")
	require.Contains(t, message, "spec: use a revised subject")
	require.Contains(t, message, plan.Trailers[0])
	peer.request("session.close", nil)
	require.NoError(t, input.Close())
	require.NoError(t, process.Wait())
}
