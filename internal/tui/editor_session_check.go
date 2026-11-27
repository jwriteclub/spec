// Copyright 2026 Christopher O'Connell
// SPDX-License-Identifier: Apache-2.0

package tui

import (
	"context"
	"slices"
	"strings"

	"github.com/jwriteclub/spec/internal/project"
	"github.com/jwriteclub/spec/internal/proposal"
	"github.com/jwriteclub/spec/internal/workflow"
)

type editorCheckRun struct {
	Mode   string   `json:"mode"`
	Stages []string `json:"stages"`
}

type editorCheckResult struct {
	Mode        string   `json:"mode"`
	Message     string   `json:"message"`
	ProposalIDs []string `json:"proposalIds"`
	Notes       []string `json:"notes"`
	Stages      []string `json:"stages"`
	Failed      bool     `json:"failed"`
}

func (s *EditorSession) checkRunSnapshot() *editorCheckRun {
	if s.activeCheck == nil {
		return nil
	}
	run := *s.activeCheck
	run.Stages = slices.Clone(run.Stages)
	return &run
}

func (s *EditorSession) checkReady() *EditorError {
	if len(s.jobs) > 0 {
		return editorError("busy", "Wait for the current Spec job to finish", nil)
	}
	for path, d := range s.ws.Docs() {
		if d.Ed.Buffer().Dirty() {
			return editorError("dirty_drafts", "Save the open drafts before checking saved changes", path)
		}
	}
	return nil
}

func (s *EditorSession) runEditorCheck(ctx context.Context, args editorParams) (any, *EditorError) {
	switch args.Mode {
	case "analyze", "check":
	case "propose":
		if len(args.Names) == 0 || strings.TrimSpace(args.Reason) == "" || args.PreviewRevision == "" {
			return nil, editorError("invalid_params", "Select previewed anchors and describe why they changed", nil)
		}
	default:
		return nil, editorError("invalid_params", "Choose analyze, check, or propose", nil)
	}
	if e := s.checkReady(); e != nil {
		return nil, e
	}
	proj := s.ws.Project
	run := &editorCheckRun{Mode: args.Mode, Stages: []string{}}
	s.activeCheck = run
	s.jobs[""] = "check.run"
	s.lastCheck = nil
	s.event(nil, nil)
	s.mu.Unlock()
	result, e := s.executeEditorCheck(ctx, proj, args, func(event workflow.StageEvent) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return
		}
		line := event.Anchor + " " + workflow.StageLine(event.Stage)
		if event.Stage.Outcome == proposal.OutcomeRunning {
			line = event.Anchor + " " + event.Stage.Name + " running"
		}
		if len(run.Stages) == 100 {
			run.Stages = run.Stages[1:]
		}
		run.Stages = append(run.Stages, line)
		s.event(nil, nil)
	})
	s.mu.Lock()
	s.activeCheck = nil
	delete(s.jobs, "")
	if s.closed {
		return nil, editorError("session_closed", "The editor closed while the check was running", nil)
	}
	if e != nil {
		result.Message = e.Message
		result.Failed = true
	}
	result.Stages = run.Stages
	s.lastCheck = result
	var files []string
	if args.Mode == "propose" {
		for _, path := range s.ws.OpenPaths() {
			if outcome, _ := s.ws.Refresh(path); outcome != DiskSame {
				files = append(files, path)
			}
		}
	}
	s.ws.Relint()
	s.event(files, result.ProposalIDs)
	if e != nil {
		return nil, e
	}
	return result, nil
}

func (s *EditorSession) executeEditorCheck(ctx context.Context, proj *project.Project, args editorParams, onStage func(workflow.StageEvent)) (*editorCheckResult, *EditorError) {
	result := &editorCheckResult{Mode: args.Mode, ProposalIDs: []string{}, Notes: []string{}}
	if args.Mode == "analyze" {
		an, e := s.wf.Analyze(ctx, proj, workflow.AnalyzeRequest{Mode: workflow.ModeChanged, Author: proposal.AuthorHuman})
		if e != nil {
			return result, editorWorkflowError(e)
		}
		if an.Nothing {
			result.Message = "No saved text differs from HEAD."
			return result, nil
		}
		p := an.Proposal
		result.Message = p.Summary
		if result.Message == "" {
			result.Message = "Analysis complete."
		}
		for _, note := range p.Notes {
			result.Notes = append(result.Notes, note.Explanation)
		}
		if an.Saved {
			result.ProposalIDs = append(result.ProposalIDs, p.ID)
		}
		if _, e := s.wf.SupersedeAnalyses(ctx, proj.Root, p, proposal.AuthorHuman); e != nil {
			result.Notes = append(result.Notes, e.Message)
		}
		return result, nil
	}

	keep := args.Mode == "check"
	reason := strings.TrimSpace(args.Reason)
	if keep {
		reason = "Check saved manual edits"
	}
	res, e := s.wf.Propose(ctx, proj, workflow.ProposeRequest{
		Names: args.Names, Why: reason, Author: proposal.AuthorHuman, SourceKind: "human",
		Keep: keep, Preview: args.PreviewRevision, OnStage: onStage,
	})
	if e != nil {
		return result, editorWorkflowError(e)
	}
	if keep {
		if ctx.Err() != nil {
			return result, editorError("cancelled", ctx.Err().Error(), nil)
		}
		s.wf.SpellNotes(ctx, proj, append(slices.Clone(res.Proposals), res.Cleared...))
		store := s.wf.Store(proj.Root)
		for _, p := range res.Proposals {
			if ctx.Err() != nil {
				return result, editorError("cancelled", ctx.Err().Error(), nil)
			}
			if err := store.Create(p); err != nil {
				return result, editorError("write_failed", err.Error(), nil)
			}
			result.ProposalIDs = append(result.ProposalIDs, p.ID)
			if p.Summary != "" {
				result.Notes = append(result.Notes, p.Summary)
			}
		}
		result.Message = "Checked the saved edits and kept them in place."
	} else {
		for _, p := range res.Proposals {
			result.ProposalIDs = append(result.ProposalIDs, p.ID)
		}
		result.Message = "Moved the selected edits into a proposal for review."
	}
	for _, cleared := range res.Cleared {
		result.Notes = append(result.Notes, cleared.Primary.Name+" "+cleared.Summary)
	}
	if len(res.Proposals) == 0 && len(res.Cleared) == 0 {
		result.Message = "No eligible changed anchors to check."
	}
	result.Notes = append(result.Notes, res.Skipped...)
	return result, nil
}
