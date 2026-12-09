// Copyright 2026 Christopher O'Connell
// SPDX-License-Identifier: Apache-2.0

package tui

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jwriteclub/spec/internal/pos"
	"github.com/jwriteclub/spec/internal/proposal"
)

func editorCall(t *testing.T, s *EditorSession, method string, params any) any {
	t.Helper()
	raw, err := json.Marshal(params)
	require.NoError(t, err)
	result, failure := s.Call(t.Context(), method, raw)
	require.Nil(t, failure)
	return result
}

func TestEditorSessionPartialSaveAndDiscard(t *testing.T) {
	dir := demoRepo(t)
	p := agentProposal(t, dir, true)
	s, err := OpenEditorSession(dir, testWorkflow(t, nil))
	require.NoError(t, err)
	t.Cleanup(s.Close)

	main := editorCall(t, s, "document.open", map[string]any{"path": "demo.spec.md"}).(editorDocument)
	other := editorCall(t, s, "document.open", map[string]any{"path": "other.spec.md"}).(editorDocument)
	staged := editorCall(t, s, "proposal.applyHunks", map[string]any{
		"proposalId": p.ID, "expectedRevision": p.Revision, "hunks": []int{1, 2, 3},
		"expectedDraftRevisions": map[string]uint64{main.ID: main.Revision, other.ID: other.Revision},
	}).(map[string]any)
	require.Equal(t, []int{1, 2, 3}, staged["applied"])
	docs := staged["documents"].([]editorDocumentChange)
	require.Len(t, docs, 2)
	require.Equal(t, main.ID, docs[0].ID)
	require.Equal(t, other.ID, docs[1].ID)

	editorCall(t, s, "document.save", map[string]any{
		"documentId": main.ID, "expectedRevision": docs[0].Revision,
	})
	stored, err := proposal.NewStore(dir).Load(p.ID)
	require.NoError(t, err)
	require.Equal(t, proposal.StatusPending, stored.Status)
	require.Equal(t, []int{1, 2}, stored.Decision.Applied)
	require.Contains(t, readFile(t, dir, main.ID), timingNew)

	undone := editorCall(t, s, "document.undo", map[string]any{
		"documentId": other.ID, "expectedRevision": docs[1].Revision,
	}).(editorDocumentChange)
	require.Equal(t, other.Text, undone.Text)
	require.False(t, undone.Dirty)
	editorCall(t, s, "document.save", map[string]any{
		"documentId": other.ID, "expectedRevision": undone.Revision,
	})
	stored, err = proposal.NewStore(dir).Load(p.ID)
	require.NoError(t, err)
	require.Equal(t, []int{1, 2}, stored.Decision.Applied)

	redone := editorCall(t, s, "document.redo", map[string]any{
		"documentId": other.ID, "expectedRevision": undone.Revision,
	}).(editorDocumentChange)
	require.True(t, redone.Dirty)
	editorCall(t, s, "document.discard", map[string]any{
		"documentId": other.ID, "expectedRevision": redone.Revision,
	})
	stored, err = proposal.NewStore(dir).Load(p.ID)
	require.NoError(t, err)
	require.Equal(t, []int{1, 2}, stored.Decision.Applied)
	require.Equal(t, other.Text, readFile(t, dir, other.ID))
}

func TestEditorSessionSaveProposalDrafts(t *testing.T) {
	for _, dirtyTarget := range []bool{false, true} {
		name := "automatically saves only clean targets"
		if dirtyTarget {
			name = "waits for explicit save when a target is dirty"
		}
		t.Run(name, func(t *testing.T) {
			dir := demoRepo(t)
			p := agentProposal(t, dir, false)
			s, err := OpenEditorSession(dir, testWorkflow(t, nil))
			require.NoError(t, err)
			t.Cleanup(s.Close)
			main := editorCall(t, s, "document.open", map[string]any{"path": "demo.spec.md"}).(editorDocument)
			other := editorCall(t, s, "document.open", map[string]any{"path": "other.spec.md"}).(editorDocument)
			addDraft := func(d editorDocument, note string) editorDocument {
				s.ws.Docs()[d.ID].Ed.ReplaceAll(d.Text+note, 0)
				return s.document(s.ws.Docs()[d.ID])
			}
			other = addDraft(other, "\nAn unrelated unsaved draft.\n")
			before := readFile(t, dir, main.ID)
			otherBefore := readFile(t, dir, other.ID)
			if dirtyTarget {
				main = addDraft(main, "\nAn unsaved note in the selected file.\n")
			}
			result := editorCall(t, s, "proposal.applyHunks", map[string]any{
				"proposalId": p.ID, "expectedRevision": p.Revision, "hunks": []int{1, 2}, "saveCleanDrafts": true,
				"expectedDraftRevisions": map[string]uint64{main.ID: main.Revision, other.ID: other.Revision},
			}).(map[string]any)
			docs := result["documents"].([]editorDocumentChange)
			require.Len(t, docs, 1)
			require.Equal(t, dirtyTarget, docs[0].Dirty)
			if dirtyTarget {
				require.Equal(t, before, readFile(t, dir, main.ID))
				staged := result["proposal"].(editorProposalView)
				require.Equal(t, []int{1, 2}, staged.StagedHunks)
				editorCall(t, s, "proposal.saveDrafts", map[string]any{
					"proposalId": p.ID, "expectedRevision": staged.Revision,
					"expectedDraftRevisions": map[string]uint64{main.ID: docs[0].Revision, other.ID: other.Revision},
				})
				require.Contains(t, readFile(t, dir, main.ID), "An unsaved note in the selected file.")
			}
			stored, err := proposal.NewStore(dir).Load(p.ID)
			require.NoError(t, err)
			require.Equal(t, proposal.StatusApplied, stored.Status)
			require.Contains(t, readFile(t, dir, main.ID), timingNew)
			require.Equal(t, otherBefore, readFile(t, dir, other.ID))
			require.True(t, s.document(s.ws.Docs()[other.ID]).Dirty)
		})
	}
}

func TestEditorSessionPollProposalAndRejectStaleSave(t *testing.T) {
	dir := demoRepo(t)
	s, err := openEditorSession(dir, testWorkflow(t, nil), true)
	require.NoError(t, err)
	t.Cleanup(s.Close)
	p := agentProposal(t, dir, false)

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
wait:
	for {
		select {
		case ev := <-s.Changes():
			if _, ok := ev.ProposalRevisions[p.ID]; ok {
				break wait
			}
		case <-timer.C:
			t.Fatal("polling did not notify the newly filed proposal")
		}
	}

	d := editorCall(t, s, "document.open", map[string]any{"path": "demo.spec.md"}).(editorDocument)
	staged := editorCall(t, s, "proposal.applyHunks", map[string]any{
		"proposalId": p.ID, "expectedRevision": p.Revision, "hunks": []int{1, 2},
		"expectedDraftRevisions": map[string]uint64{d.ID: d.Revision},
	}).(map[string]any)
	draft := staged["documents"].([]editorDocumentChange)[0]
	reviseElsewhere(t, dir, p.ID, 2)
	saved := editorCall(t, s, "document.save", map[string]any{
		"documentId": d.ID, "expectedRevision": draft.Revision,
	})
	raw, err := json.Marshal(saved)
	require.NoError(t, err)
	var outcome struct {
		Written   bool
		Decisions []editorReceipt
	}
	require.NoError(t, json.Unmarshal(raw, &outcome))
	require.True(t, outcome.Written)
	require.Len(t, outcome.Decisions, 1)
	require.True(t, outcome.Decisions[0].ReviewNeeded)
	require.Equal(t, "changed", outcome.Decisions[0].Code)
	require.Equal(t, draft.Text, readFile(t, dir, d.ID))
	stored, err := proposal.NewStore(dir).Load(p.ID)
	require.NoError(t, err)
	require.Nil(t, stored.Decision)
}

func TestEditorSessionUTF16EditsOnCRLF(t *testing.T) {
	before := "𝄞x\r\nnext\r\n"
	index := pos.NewIndex([]byte(before))
	r := func(from, to int) editorRange {
		return editorRange{Start: pos.LSPPosition{Character: from}, End: pos.LSPPosition{Character: to}}
	}
	after, e := applyEditorEdits(index, before, []editorTextEdit{{Range: r(2, 3), Text: "first\nsecond"}})
	require.Nil(t, e)
	require.Equal(t, "𝄞first\r\nsecond\r\nnext\r\n", after)
	changes := editorTextChanges(before, after)
	roundTrip, e := applyEditorEdits(index, before, changes)
	require.Nil(t, e)
	require.Equal(t, after, roundTrip)
	for _, invalid := range [][]editorTextEdit{
		{{Range: r(1, 2), Text: "split surrogate"}},
		{{Range: r(3, 4), Text: "past CRLF content"}},
		{{Range: r(0, 3), Text: "overlap"}, {Range: r(2, 3), Text: "second edit"}},
	} {
		_, e = applyEditorEdits(index, before, invalid)
		require.NotNil(t, e)
		require.Equal(t, "invalid_range", e.Code)
	}
	require.False(t, strings.ContainsRune(after, '\uFFFD'))
}

func TestEditorSessionSaveConflictPreservesStagedDraft(t *testing.T) {
	dir := demoRepo(t)
	p := agentProposal(t, dir, false)
	s, err := OpenEditorSession(dir, testWorkflow(t, nil))
	require.NoError(t, err)
	t.Cleanup(s.Close)

	d := editorCall(t, s, "document.open", map[string]any{"path": "demo.spec.md"}).(editorDocument)
	staged := editorCall(t, s, "proposal.applyHunks", map[string]any{
		"proposalId": p.ID, "expectedRevision": p.Revision, "hunks": []int{1, 2},
		"expectedDraftRevisions": map[string]uint64{d.ID: d.Revision},
	}).(map[string]any)
	draft := staged["documents"].([]editorDocumentChange)[0]
	external := d.Text + "\nEdited outside Spec.\n"
	writeFile(t, dir, d.ID, external)
	params, err := json.Marshal(map[string]any{"documentId": d.ID, "expectedRevision": draft.Revision})
	require.NoError(t, err)
	_, failure := s.Call(t.Context(), "document.save", params)
	require.NotNil(t, failure)
	require.Equal(t, "disk_conflict", failure.Code)
	require.Equal(t, external, readFile(t, dir, d.ID))
	require.Equal(t, draft.Text, failure.Data.(editorDocument).Text)
	stored, err := proposal.NewStore(dir).Load(p.ID)
	require.NoError(t, err)
	require.Equal(t, proposal.StatusPending, stored.Status)
	require.Nil(t, stored.Decision)
}
