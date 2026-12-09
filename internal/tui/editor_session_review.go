// Copyright 2026 Christopher O'Connell
// SPDX-License-Identifier: Apache-2.0

package tui

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jwriteclub/spec/internal/edit"
	"github.com/jwriteclub/spec/internal/pos"
	"github.com/jwriteclub/spec/internal/project"
	"github.com/jwriteclub/spec/internal/proposal"
	"github.com/jwriteclub/spec/internal/workflow"
)

type editorProposalSummary struct {
	ID         string `json:"id"`
	Revision   int    `json:"revision"`
	Summary    string `json:"summary"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	SourceKind string `json:"sourceKind"`
}

type editorProposalView struct {
	*proposal.Proposal
	Revision         int      `json:"revision"`
	AvailableActions []string `json:"availableActions"`
	AcceptBlocked    string   `json:"acceptBlocked,omitempty"`
	StagedHunks      []int    `json:"stagedHunks"`
	Sequence         uint64   `json:"sequence"`
}

type editorReceipt struct {
	ProposalID   string `json:"proposalId"`
	Status       string `json:"status"`
	Code         string `json:"code,omitempty"`
	Message      string `json:"message,omitempty"`
	ReviewNeeded bool   `json:"reviewNeeded"`
}

func editorWorkflowError(e *workflow.Error) *EditorError {
	code := e.Code
	var data any = e.Proposal
	switch code {
	case "changed":
		code = "stale_proposal"
	case "not_pending":
		code = "action_unavailable"
	case "lock_held":
		code = "lock_contention"
		if e.Lock != nil {
			data = e.Lock.Record
		}
	}
	return editorError(code, e.Message, data)
}

func (s *EditorSession) pruneStaged() {
	s.staged = slices.DeleteFunc(s.staged, func(a *bufferedApply) bool {
		return !s.ws.canRestoreApply(a)
	})
}

func (s *EditorSession) proposalsStagedIn(path string) []string {
	var ids []string
	for _, a := range s.staged {
		if _, ok := a.edits[path]; ok && !slices.Contains(ids, a.seen.ID) {
			ids = append(ids, a.seen.ID)
		}
	}
	return ids
}

func reviewHunkPath(p *proposal.Proposal, number int) (string, bool) {
	for _, pr := range p.Primaries() {
		if pr.N == number {
			return pr.File, true
		}
	}
	h, ok := hunkOf(p, number)
	return h.File, ok
}

func reviewHunks(p *proposal.Proposal) []int {
	return slices.DeleteFunc(p.Numbers(), func(n int) bool { return p.AppliedHunk(n) })
}

// stagedOn overlays only applies still present in their draft histories and
// based on the current durable proposal. A concurrent revision requires review.
func (s *EditorSession) stagedOn(p *proposal.Proposal) []int {
	ns := []int{}
	for _, a := range s.staged {
		if a.seen.ID != p.ID || a.seen.Revision != p.Revision || !s.ws.inBuffers(a) {
			continue
		}
		d := workflow.MergeDecision(p, *a.decision)
		p.Decision = &d
		workflow.CopySnapshot(p, a.seen)
		ns = append(ns, a.decision.Applied...)
	}
	return workflow.SortedInts(ns)
}

func (s *EditorSession) proposalView(p *proposal.Proposal) editorProposalView {
	p.Normalize()
	staged := s.stagedOn(p)
	actions := []string{}
	blocked := ""
	if p.Status == proposal.StatusPending {
		check := workflow.CheckReady(p)
		if check != nil {
			blocked = check.Message
		}
		if len(reviewHunks(p)) > 0 && check == nil {
			actions = append(actions, "applyHunks")
		}
		if answerable(p) && len(p.Questions) > 0 && check == nil {
			actions = append(actions, "answer")
		}
		if recheckable(p, staged) {
			actions = append(actions, "recheck")
		}
		actions = append(actions, "reject")
	}
	if staged == nil {
		staged = []int{}
	}
	return editorProposalView{Proposal: p, Revision: p.Revision, AvailableActions: actions, AcceptBlocked: blocked,
		StagedHunks: staged, Sequence: s.sequence}
}

func recheckable(p *proposal.Proposal, staged []int) bool {
	return p.Primary != nil && (p.CheckState == "failed" || p.StalePrimary != nil) &&
		p.CheckState != "queued" && p.CheckState != "running" && len(staged) == 0 &&
		(p.Decision == nil || len(p.Decision.Applied) == 0)
}

func (s *EditorSession) recheckProposal(ctx context.Context, args editorParams) (any, *EditorError) {
	p, e := s.loadReviewed(args)
	if e != nil {
		return nil, e
	}
	if !recheckable(p, s.stagedOn(p)) {
		return nil, editorError("action_unavailable", "This proposal is not ready to recheck", nil)
	}
	if e := s.checkReady(); e != nil {
		return nil, e
	}
	proj := s.ws.Project
	s.jobs[p.ID] = "proposal.recheck"
	s.event(nil, []string{p.ID})
	s.mu.Unlock()
	checked, failure := s.wf.RecheckPublished(ctx, proj, p.ID, false, nil, nil)
	s.mu.Lock()
	delete(s.jobs, p.ID)
	if s.closed {
		return nil, editorError("session_closed", "The editor closed while rechecking the proposal", nil)
	}
	s.event(nil, []string{p.ID})
	if failure != nil {
		return nil, editorWorkflowError(failure)
	}
	return s.proposalView(checked), nil
}

func (s *EditorSession) loadReviewed(p editorParams) (*proposal.Proposal, *EditorError) {
	loaded, e := s.wf.LoadProposal(s.root, p.ProposalID)
	if e != nil {
		return nil, editorWorkflowError(e)
	}
	if p.ExpectedRevision == nil || *p.ExpectedRevision != uint64(loaded.Revision) {
		return nil, editorError("stale_proposal", "The proposal revision changed", s.proposalView(loaded))
	}
	if loaded.Status != proposal.StatusPending {
		return nil, editorError("action_unavailable", "The proposal has already been decided", s.proposalView(loaded))
	}
	return loaded, nil
}

func (s *EditorSession) changeProposal(ctx context.Context, method string, args editorParams) (any, *EditorError) {
	switch method {
	case "proposal.get":
		p, e := s.wf.LoadProposal(s.root, args.ProposalID)
		if e != nil {
			return nil, editorWorkflowError(e)
		}
		return s.proposalView(p), nil
	case "proposal.answer":
		return s.answer(ctx, args)
	}
	lock, err := project.AcquireLock(s.root, "spec editor "+method)
	if err != nil {
		return nil, editorIOError(err)
	}
	defer func() { _ = lock.Release() }()
	p, e := s.loadReviewed(args)
	if e != nil {
		return nil, e
	}
	if method == "proposal.applyHunks" {
		return s.stageProposal(ctx, lock, p, args)
	}
	if method == "proposal.saveDrafts" {
		return s.saveStagedProposal(lock, p, args)
	}
	reason := strings.TrimSpace(args.Reason)
	if reason == "" {
		reason = "dismissed in spec editor"
	}
	rejected, refusal := s.wf.RejectLocked(lock, s.root, p.ID, reason, proposal.AuthorHuman)
	if refusal != nil {
		return nil, editorWorkflowError(refusal)
	}
	s.staged = slices.DeleteFunc(s.staged, func(a *bufferedApply) bool { return a.seen.ID == p.ID })
	s.event(nil, []string{p.ID})
	return s.proposalView(rejected), nil
}

func (s *EditorSession) stageProposal(ctx context.Context, lock *project.Lock, p *proposal.Proposal, args editorParams) (any, *EditorError) {
	s.pruneStaged()
	s.stagedOn(p)
	hunks := workflow.SortedInts(slices.Clone(args.Hunks))
	available := reviewHunks(p)
	if len(hunks) == 0 {
		return nil, editorError("invalid_params", "Select at least one proposal hunk", nil)
	}
	for _, n := range hunks {
		path, exists := reviewHunkPath(p, n)
		if !exists || !slices.Contains(available, n) {
			return nil, editorError("action_unavailable", fmt.Sprintf("Hunk %d cannot be applied", n), nil)
		}
		if e := s.validateAffectedDraft(path, args.ExpectedDraftRevisions[path]); e != nil {
			return nil, e
		}
	}
	overlay := s.ws.draftOverlay()
	if p.IsModel() {
		if _, e := s.wf.RecheckModel(ctx, s.ws.Project, p, overlay); e != nil {
			return nil, editorWorkflowError(e)
		}
		if warning := workflow.ModelErrorsWarning(p); warning != "" &&
			(args.ModelCheckHash == "" || args.ModelCheckHash != p.Model.Check.Hash) {
			return nil, editorError("confirmation_required", warning, p.Model.Check)
		}
	}
	prepared, e := s.wf.PrepareIntoLocked(lock, s.ws.Project, p, hunks, overlay)
	if e != nil {
		return nil, editorWorkflowError(e)
	}
	type stagedFile struct {
		d             *Doc
		before, after string
		base          uint64
		changes       []editorTextEdit
	}
	var files []stagedFile
	clean := true
	for _, fe := range prepared.Edits {
		if e := s.validateAffectedDraft(fe.Path, args.ExpectedDraftRevisions[fe.Path]); e != nil {
			return nil, e
		}
		d, e := s.open(fe.Path)
		if e != nil {
			return nil, e
		}
		if !bytes.Equal(d.Ed.Buffer().Bytes(), fe.Snapshot) {
			return nil, editorError("disk_conflict", "The proposal destination changed during preparation", fe.Path)
		}
		after, err := edit.Apply(fe.Snapshot, fe.Splices)
		if err != nil {
			return nil, editorIOError(err)
		}
		if string(fe.Snapshot) != string(after) && d.Ed.Buffer().Dirty() {
			clean = false
		}
		files = append(files, stagedFile{d, string(fe.Snapshot), string(after), draftRevision(d),
			editorSpliceChanges(fe, string(after))})
	}
	decision := &proposal.Decision{Accepted: hunks, Applied: prepared.Applied, Failed: prepared.Failed, By: proposal.AuthorHuman}
	// Applying every remaining edit is a whole review only when there are no
	// questions or notes that still need a human decision.
	whole := len(hunks) == len(available) && len(p.Questions) == 0 && len(p.Notes) == 0
	staged := &bufferedApply{seen: p, decision: decision, whole: whole, edits: map[string]uint64{}}
	ids := []string{}
	var drafts []*Doc
	for _, f := range files {
		f.d.Ed.ReplaceAll(f.after, 0)
		path := f.d.Ed.Path()
		if f.before != f.after {
			ids = append(ids, path)
			if f.d.Ed.Buffer().Dirty() {
				staged.edits[path] = f.d.Ed.Buffer().StateID()
				drafts = append(drafts, f.d)
			}
		}
	}
	s.ws.refreshDraftSnapshot(p, ids)
	receipts := []editorReceipt{}
	if len(prepared.Applied) > 0 {
		s.staged = append(s.staged, staged)
		if len(staged.edits) == 0 {
			receipts = append(receipts, s.recordLanded(lock, p.ID, "", []*bufferedApply{staged}))
		}
	}
	var saveError string
	if args.SaveCleanDrafts && clean && len(drafts) > 0 {
		saved, failure := s.saveProposalFiles(lock, drafts)
		if failure != nil {
			saveError = failure.Message
		}
		receipts = append(receipts, saved...)
	}
	s.ws.Reparse()
	s.event(ids, receiptProposalIDs(receipts, p.ID))
	documents := []editorDocumentChange{}
	for _, f := range files {
		if f.before != f.after {
			documents = append(documents, editorDocumentChange{editorDocument: s.document(f.d), Sequence: s.sequence, BaseRevision: f.base, Edits: f.changes})
		}
	}
	fresh, le := s.wf.LoadProposal(s.root, p.ID)
	if le == nil {
		p = fresh
	}
	return map[string]any{"documents": documents, "proposal": s.proposalView(p), "applied": prepared.Applied,
		"failed": prepared.Failed, "decisions": receipts, "saveError": saveError, "sequence": s.sequence}, nil
}

func (s *EditorSession) saveStagedProposal(lock *project.Lock, p *proposal.Proposal, args editorParams) (any, *EditorError) {
	s.pruneStaged()
	var paths []string
	for _, a := range s.staged {
		if a.seen.ID == p.ID && a.seen.Revision == p.Revision && s.ws.inBuffers(a) {
			for path := range a.edits {
				paths = append(paths, path)
			}
		}
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	if len(paths) == 0 {
		return nil, editorError("action_unavailable", "There are no affected drafts to save for this proposal", nil)
	}
	drafts := make([]*Doc, 0, len(paths))
	for _, path := range paths {
		if e := s.validateAffectedDraft(path, args.ExpectedDraftRevisions[path]); e != nil {
			return nil, e
		}
		drafts = append(drafts, s.ws.Docs()[path])
	}
	receipts, e := s.saveProposalFiles(lock, drafts)
	if e != nil {
		return nil, e
	}
	s.event(paths, receiptProposalIDs(receipts, p.ID))
	documents := make([]editorDocument, 0, len(drafts))
	for _, d := range drafts {
		documents = append(documents, s.document(d))
	}
	if fresh, failure := s.wf.LoadProposal(s.root, p.ID); failure == nil {
		p = fresh
	}
	return map[string]any{"documents": documents, "proposal": s.proposalView(p), "applied": []int{},
		"failed": []proposal.Failure{}, "decisions": receipts, "sequence": s.sequence}, nil
}

func (s *EditorSession) saveProposalFiles(lock *project.Lock, drafts []*Doc) ([]editorReceipt, *EditorError) {
	edits := make([]edit.FileEdit, 0, len(drafts))
	for _, d := range drafts {
		if e := s.checkDisk(d); e != nil {
			return nil, e
		}
		edits = append(edits, edit.FileEdit{Path: d.Ed.Path(), Snapshot: d.Disk, Splices: []edit.Splice{{
			Range: pos.Range{End: len(d.Disk)}, Old: string(d.Disk), New: string(d.Ed.Buffer().Bytes()),
		}}})
	}
	plan, err := edit.NewPlan(s.root, edits)
	if err != nil {
		return nil, editorIOError(err)
	}
	if err := plan.Commit(); err != nil {
		return nil, editorIOError(err)
	}
	for _, d := range drafts {
		s.ws.saved(d, bytes.Clone(d.Ed.Buffer().Bytes()))
	}
	receipts := []editorReceipt{}
	for _, d := range drafts {
		receipts = append(receipts, s.recordDraftSave(lock, d.Ed.Path())...)
	}
	return receipts, nil
}

func receiptProposalIDs(receipts []editorReceipt, ids ...string) []string {
	for _, r := range receipts {
		if !slices.Contains(ids, r.ProposalID) {
			ids = append(ids, r.ProposalID)
		}
	}
	return ids
}

func (s *EditorSession) validateAffectedDraft(path string, expected uint64) *EditorError {
	if d := s.ws.Docs()[path]; d != nil {
		if expected != draftRevision(d) {
			return editorError("stale_draft", "The affected draft revision changed", s.document(d))
		}
		return s.checkDisk(d)
	}
	if expected != 0 {
		return editorError("stale_draft", "The affected draft is no longer open", path)
	}
	return nil
}

func editorSpliceChanges(fe edit.FileEdit, after string) []editorTextEdit {
	before := string(fe.Snapshot)
	index := pos.NewIndex(fe.Snapshot)
	out := make([]editorTextEdit, 0, len(fe.Splices))
	for _, sp := range fe.Splices {
		if !editorWireBoundary(before, sp.Range.Start) || !editorWireBoundary(before, sp.Range.End) {
			return editorTextChanges(before, after)
		}
		out = append(out, editorTextEdit{Range: editorWireRange(index, sp.Range), Text: sp.New})
	}
	return out
}

func (s *EditorSession) checkDisk(d *Doc) *EditorError {
	path := d.Ed.Path()
	disk, err := os.ReadFile(filepath.Join(s.root, filepath.FromSlash(path)))
	if err != nil && !os.IsNotExist(err) {
		return editorIOError(err)
	}
	if err != nil || !bytes.Equal(disk, d.Disk) {
		if !s.conflicts[path] {
			s.conflicts[path] = true
			s.event([]string{path}, nil)
		}
		return editorError("disk_conflict", "The file changed on disk", s.document(d))
	}
	delete(s.conflicts, path)
	return nil
}

func (s *EditorSession) save(d *Doc) (any, *EditorError) {
	lock, err := project.AcquireLock(s.root, "spec editor save")
	if err != nil {
		return nil, editorIOError(err)
	}
	defer func() { _ = lock.Release() }()
	if e := s.checkDisk(d); e != nil {
		return nil, e
	}
	dirty := d.Ed.Buffer().Dirty()
	written := dirty && !bytes.Equal(d.Ed.Buffer().Bytes(), d.Disk)
	path := d.Ed.Path()
	receipts := []editorReceipt{}
	if dirty {
		if _, err := s.ws.saveLocked(d, false); err != nil {
			return nil, editorIOError(err)
		}
		receipts = s.recordDraftSave(lock, path)
	}
	s.event([]string{path}, receiptProposalIDs(receipts))
	return struct {
		editorDocument
		Written   bool            `json:"written"`
		Decisions []editorReceipt `json:"decisions"`
		Sequence  uint64          `json:"sequence"`
	}{s.document(d), written, receipts, s.sequence}, nil
}

func (s *EditorSession) recordDraftSave(lock *project.Lock, path string) []editorReceipt {
	s.pruneStaged()
	landed := map[string][]*bufferedApply{}
	var ids []string
	for _, a := range s.ws.landedApplies(path, s.staged) {
		if _, exists := landed[a.seen.ID]; !exists {
			ids = append(ids, a.seen.ID)
		}
		landed[a.seen.ID] = append(landed[a.seen.ID], a)
	}
	receipts := make([]editorReceipt, 0, len(ids))
	for _, id := range ids {
		receipts = append(receipts, s.recordLanded(lock, id, path, landed[id]))
	}
	return receipts
}

func (s *EditorSession) recordLanded(lock *project.Lock, id, path string, landed []*bufferedApply) editorReceipt {
	seen := landed[len(landed)-1].seen
	receipt := editorReceipt{ProposalID: id, Status: proposal.StatusPending}
	for _, a := range landed {
		if a.seen.Revision != seen.Revision {
			s.staged = slices.DeleteFunc(s.staged, func(a *bufferedApply) bool { return a.seen.ID == id })
			receipt.Code, receipt.Message, receipt.ReviewNeeded = "changed", "The saved draft contains hunks staged from different proposal revisions", true
			return receipt
		}
	}
	var d *proposal.Decision
	whole := false
	var complete []*bufferedApply
	for _, a := range landed {
		if len(a.edits) == 0 {
			complete = append(complete, a)
		}
	}
	if len(complete) == len(landed) {
		d, whole = allOf(complete)
		for _, a := range s.staged {
			if a.seen.ID == id && !slices.Contains(complete, a) {
				whole = false
			}
		}
	} else {
		d = landedHunks(landed, path)
	}
	s.staged = slices.DeleteFunc(s.staged, func(a *bufferedApply) bool { return slices.Contains(complete, a) })
	if d == nil {
		return receipt
	}
	recorded, e := recordBufferedDecision(s.wf, lock, s.root, seen, *d, whole)
	if e != nil {
		receipt.Code, receipt.Message, receipt.ReviewNeeded = e.Code, e.Message, true
		if current, le := s.wf.LoadProposal(s.root, id); le == nil {
			receipt.Status = current.Status
			receipt.ReviewNeeded = current.Status == proposal.StatusPending
		}
		if e.Code == "changed" || e.Code == "not_pending" {
			s.staged = slices.DeleteFunc(s.staged, func(a *bufferedApply) bool { return a.seen.ID == id })
		}
		return receipt
	}
	receipt.Status = recorded.Status
	for _, a := range s.staged {
		if a.seen.ID == id && a.seen.Revision == seen.Revision {
			a.seen.Revision = recorded.Revision
		}
	}
	return receipt
}

func (s *EditorSession) answer(ctx context.Context, args editorParams) (any, *EditorError) {
	p, e := s.loadReviewed(args)
	if e != nil {
		return nil, e
	}
	if !answerable(p) || workflow.CheckReady(p) != nil {
		return nil, editorError("action_unavailable", "This proposal cannot be rechecked with an answer", nil)
	}
	if args.Question == nil || *args.Question < 0 || *args.Question >= len(p.Questions) || strings.TrimSpace(args.Answer) == "" {
		return nil, editorError("invalid_params", "Provide a question index and its answer", nil)
	}
	for _, d := range s.ws.Docs() {
		if d.Ed.Buffer().Dirty() {
			return nil, editorError("dirty_drafts", "Save the drafts before answering the proposal", nil)
		}
	}
	if len(s.jobs) != 0 {
		return nil, editorError("busy", "Wait for the running job before answering a proposal", nil)
	}
	note := proposal.RethinkNote{Question: p.Questions[*args.Question], Text: strings.TrimSpace(args.Answer)}
	proj := s.ws.Project
	s.jobs[p.ID] = "proposal.answer"
	s.event(nil, []string{p.ID})
	s.mu.Unlock()
	np, refusal := s.wf.Rethink(ctx, proj, workflow.RethinkRequest{Of: p, Note: note, Author: proposal.AuthorHuman})
	s.mu.Lock()
	delete(s.jobs, p.ID)
	if s.closed {
		return nil, editorError("session_closed", "The editor session closed before the answer was saved", nil)
	}
	success := false
	defer func() {
		if !success {
			s.event(nil, []string{p.ID})
		}
	}()
	if refusal != nil {
		return nil, editorWorkflowError(refusal)
	}
	if ctx.Err() != nil {
		return nil, editorError("cancelled", ctx.Err().Error(), nil)
	}
	lock, err := project.AcquireLock(s.root, "spec editor answer")
	if err != nil {
		return nil, editorIOError(err)
	}
	defer func() { _ = lock.Release() }()
	if _, e := s.loadReviewed(args); e != nil {
		return nil, e
	}
	if refusal := s.wf.FileRethinkLocked(lock, s.root, p.ID, np, proposal.AuthorHuman); refusal != nil {
		return nil, editorWorkflowError(refusal)
	}
	success = true
	s.event(nil, []string{p.ID, np.ID})
	return map[string]any{"proposal": s.proposalView(np), "sequence": s.sequence}, nil
}
