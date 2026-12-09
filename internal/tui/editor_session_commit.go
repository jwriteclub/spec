// Copyright 2026 Christopher O'Connell
// SPDX-License-Identifier: Apache-2.0

package tui

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/jwriteclub/spec/internal/baseline"
	inferprompt "github.com/jwriteclub/spec/internal/infer/prompt"
	"github.com/jwriteclub/spec/internal/project"
	"github.com/jwriteclub/spec/internal/proposal"
	"github.com/jwriteclub/spec/internal/termtext"
	"github.com/jwriteclub/spec/internal/workflow"
)

type editorCommitPlan struct {
	approval string
	head     string
	files    map[string]string
	ids      []string
	input    inferprompt.CommitInput
	template string
}

type editorCommitChange struct {
	workflow.Change
	Label string `json:"label"`
}

func (s *EditorSession) previewCommit(args editorParams) (any, *EditorError) {
	if e := s.checkReady(); e != nil {
		return nil, e
	}
	proj, err := project.Open(s.root)
	if err != nil {
		return nil, editorIOError(err)
	}
	base, e := s.wf.LoadBaseline(proj, baseline.Source{}, true)
	if e != nil {
		return nil, editorWorkflowError(e)
	}
	if base.State == baseline.StateUnavailable {
		return nil, editorWorkflowError(workflow.NoBaseline(base))
	}
	loaded, err := proj.Load(nil)
	if err != nil {
		return nil, editorIOError(err)
	}
	others, err := workflow.OtherChanges(proj, base)
	if err != nil {
		return nil, editorIOError(err)
	}
	files := workflow.CommitSnapshot(loaded.Spec, others)
	data, _ := json.Marshal(struct {
		Head  string
		Files map[string]string
	}{base.Commit, files})
	revision := proposal.FileHash(data)
	if args.PreviewRevision != "" && args.PreviewRevision != revision {
		return nil, editorError("changed", "Saved files or HEAD changed. Refresh the commit selection.", nil)
	}

	all := append(workflow.Changes(base.Spec, loaded.Spec), others...)
	changes := make([]editorCommitChange, 0, len(all))
	wanted := make(map[string]bool, len(args.ChangeIDs))
	for _, id := range args.ChangeIDs {
		if wanted[id] {
			return nil, editorError("invalid_params", "A change can only be selected once", nil)
		}
		wanted[id] = true
	}
	selected := make([]workflow.Change, 0, len(wanted))
	ids := make([]string, 0, len(wanted))
	for _, change := range all {
		changes = append(changes, editorCommitChange{Change: change, Label: change.Label()})
		if wanted[change.ID] {
			selected = append(selected, change)
			ids = append(ids, change.ID)
		}
	}
	if len(selected) != len(wanted) {
		return nil, editorError("changed", "A selected change is no longer available. Refresh the selection.", nil)
	}
	trailers := []string{}
	template, patch := "", ""
	approval := ""
	s.commitPlan = nil
	if len(selected) > 0 {
		if args.PreviewRevision == "" {
			return nil, editorError("invalid_params", "Review the saved changes before selecting them", nil)
		}
		diff, lines, err := workflow.ReviewCommit(proj, base.Spec, loaded.Spec, selected)
		if err != nil {
			return nil, editorIOError(err)
		}
		trailers = append(trailers, lines...)
		patch = diff
		template = commitTemplate(selected, nil)
		approved, _ := json.Marshal(struct {
			Revision string
			IDs      []string
		}{revision, ids})
		approval = proposal.FileHash(approved)
		s.commitPlan = &editorCommitPlan{approval: approval, head: base.Commit, files: files, ids: ids,
			input: commitDraftInput(base.Spec, loaded.Spec, selected), template: template}
	}
	return map[string]any{
		"revision": revision, "changes": changes, "trailers": trailers,
		"selectedIds": ids, "message": template, "approval": approval, "patch": patch,
	}, nil
}

func (s *EditorSession) draftCommitMessage(ctx context.Context, args editorParams) (any, *EditorError) {
	if e := s.checkReady(); e != nil {
		return nil, e
	}
	plan := s.commitPlan
	if plan == nil || args.PreviewRevision != plan.approval {
		return nil, editorError("changed", "Review the selected changes before drafting a message", nil)
	}
	s.jobs[""] = "commit.draft"
	s.event(nil, nil)
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, draftTimeout)
	defer cancel()
	message, source := plan.template, "Generated from the selected changes"
	checker, e := s.wf.OpenChecker(ctx, false)
	if e == nil {
		draft, err := checker.DraftCommit(plan.input)
		if err == nil {
			message = strings.TrimSpace(termtext.Clean(draft.Message()))
			source = "Drafted by the configured model"
		}
	}
	s.mu.Lock()
	delete(s.jobs, "")
	if s.closed {
		return nil, editorError("session_closed", "The editor closed while drafting the commit message", nil)
	}
	s.event(nil, nil)
	return map[string]string{"message": message, "source": source}, nil
}

func (s *EditorSession) commitReviewed(args editorParams) (any, *EditorError) {
	if e := s.checkReady(); e != nil {
		return nil, e
	}
	plan := s.commitPlan
	if plan == nil || args.PreviewRevision != plan.approval {
		return nil, editorError("changed", "Review the selected changes and message before committing", nil)
	}
	message := strings.TrimSpace(args.Message)
	if message == "" {
		return nil, editorError("invalid_params", "Enter a commit message", nil)
	}
	s.commitPlan = nil
	proj := s.ws.Project
	s.jobs[""] = "commit.create"
	s.event(nil, nil)
	s.mu.Unlock()
	committed, failure := s.wf.CommitChangesSeen(proj, plan.ids, message, plan.head, plan.files)
	s.mu.Lock()
	delete(s.jobs, "")
	if s.closed {
		return nil, editorError("session_closed", "The editor closed before it could report the commit. Check Git history.", nil)
	}
	s.event(nil, nil)
	if failure != nil {
		return nil, editorWorkflowError(failure)
	}
	return committed, nil
}
