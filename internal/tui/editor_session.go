// Copyright 2026 Christopher O'Connell
// SPDX-License-Identifier: Apache-2.0

package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/jwriteclub/spec/internal/diag"
	"github.com/jwriteclub/spec/internal/edit"
	"github.com/jwriteclub/spec/internal/pos"
	"github.com/jwriteclub/spec/internal/project"
	"github.com/jwriteclub/spec/internal/proposal"
	"github.com/jwriteclub/spec/internal/tui/editor"
	"github.com/jwriteclub/spec/internal/workflow"
)

type EditorError struct {
	Code    string
	Message string
	Data    any
}

func editorError(code, message string, data any) *EditorError {
	return &EditorError{Code: code, Message: message, Data: data}
}

func editorIOError(err error) *EditorError {
	var held *project.LockHeldError
	switch {
	case errors.As(err, &held):
		return editorError("lock_contention", err.Error(), held.Record)
	case errors.Is(err, ErrConflict):
		return editorError("disk_conflict", err.Error(), nil)
	default:
		return editorError("internal", err.Error(), nil)
	}
}

// EditorEvent identifies state that may have changed since a client's last
// snapshot. A skipped sequence requires a fresh snapshot.
type EditorEvent struct {
	Sequence          uint64            `json:"sequence"`
	DocumentIDs       []string          `json:"documentIds,omitempty"`
	ProposalIDs       []string          `json:"proposalIds,omitempty"`
	DocumentRevisions map[string]uint64 `json:"documentRevisions,omitempty"`
	ProposalRevisions map[string]int    `json:"proposalRevisions,omitempty"`
}

type editorRange struct {
	Start pos.LSPPosition `json:"start"`
	End   pos.LSPPosition `json:"end"`
}

type editorTextEdit struct {
	Range editorRange `json:"range"`
	Text  string      `json:"text"`
}

type editorOutlineRow struct {
	Text     string          `json:"text"`
	Depth    int             `json:"depth"`
	Kind     string          `json:"kind"`
	Position pos.LSPPosition `json:"position"`
}

type editorDocument struct {
	ID         string             `json:"id"`
	Path       string             `json:"path"`
	Text       string             `json:"text"`
	Revision   uint64             `json:"revision"`
	Outline    []editorOutlineRow `json:"outline"`
	Highlights []editorHighlight  `json:"highlights"`
	Dirty      bool               `json:"dirty"`
	Conflict   bool               `json:"conflict"`
	CanUndo    bool               `json:"canUndo"`
	CanRedo    bool               `json:"canRedo"`
}

type editorDiagnostic struct {
	Code           string        `json:"code"`
	Severity       diag.Severity `json:"severity"`
	File           string        `json:"file"`
	Range          editorRange   `json:"range"`
	Message        string        `json:"message"`
	SourceRevision uint64        `json:"sourceRevision"`
}

type editorDocumentChange struct {
	editorDocument
	Sequence     uint64           `json:"sequence"`
	BaseRevision uint64           `json:"baseRevision"`
	Edits        []editorTextEdit `json:"edits"`
}

// EditorSession is the workspace, draft history and review state for a
// headless editor. The protocol and local UI are responsible for presentation.
type EditorSession struct {
	root             string
	lock             *project.Lock
	ws               *Workspace
	wf               *workflow.Workflow
	watch            *watcher
	props            *propWatcher
	head             *headWatcher
	mu               sync.Mutex
	closed           bool
	done             chan struct{}
	watchDone        chan struct{}
	changes          chan EditorEvent
	sequence         uint64
	conflicts        map[string]bool
	staged           []*bufferedApply
	jobs             map[string]string
	proposalVersions map[string]int
	activeCheck      *editorCheckRun
	lastCheck        *editorCheckResult
	commitPlan       *editorCommitPlan
}

func OpenEditorSession(start string, wf *workflow.Workflow) (*EditorSession, error) {
	return openEditorSession(start, wf, false)
}

func openEditorSession(start string, wf *workflow.Workflow, poll bool) (*EditorSession, error) {
	start, err := filepath.EvalSymlinks(start)
	if err != nil {
		return nil, err
	}
	root, err := project.Discover(start)
	if err != nil {
		return nil, err
	}
	lock, err := project.AcquireUILock(root, "spec editor")
	if err != nil {
		return nil, err
	}
	ws, err := OpenWorkspace(root, editor.Options{})
	if err != nil {
		_ = lock.Release()
		return nil, err
	}
	if wf == nil {
		wf = &workflow.Workflow{}
	}
	s := &EditorSession{
		root: root, ws: ws, wf: wf, lock: lock, done: make(chan struct{}),
		watchDone: make(chan struct{}), changes: make(chan EditorEvent, 64),
		conflicts: map[string]bool{}, jobs: map[string]string{},
	}
	s.watch = openWatcher(watchConfig{root: root, paths: ws.WatchPaths(), base: ws.Project, poll: poll})
	s.props = openPropWatcher(root, poll)
	s.head = newHeadWatcher(root, pollEvery)
	s.proposalVersions, _ = s.currentProposalVersions()
	go s.watchChanges()
	return s, nil
}

func (s *EditorSession) Root() string { return s.root }

func (s *EditorSession) Changes() <-chan EditorEvent { return s.changes }

func (s *EditorSession) Sequence() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sequence
}

func (s *EditorSession) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.done)
	s.mu.Unlock()
	<-s.watchDone
	s.watch.Close()
	s.props.Close()
	s.head.Close()
	_ = s.lock.Release()
	close(s.changes)
}

func (s *EditorSession) event(documents, proposals []string) {
	s.sequence++
	event := EditorEvent{Sequence: s.sequence, DocumentIDs: documents, ProposalIDs: proposals}
	for _, id := range documents {
		if d := s.ws.Docs()[id]; d != nil {
			if event.DocumentRevisions == nil {
				event.DocumentRevisions = make(map[string]uint64)
			}
			event.DocumentRevisions[id] = draftRevision(d)
		}
	}
	for _, id := range proposals {
		if p, e := s.wf.LoadProposal(s.root, id); e == nil {
			if event.ProposalRevisions == nil {
				event.ProposalRevisions = make(map[string]int)
			}
			event.ProposalRevisions[id] = p.Revision
		}
	}
	select {
	case s.changes <- event:
	default:
		// Retain the newest invalidation, including the resulting sequence gap.
		select {
		case <-s.changes:
		default:
		}
		s.changes <- event
	}
}

func (s *EditorSession) watchChanges() {
	defer close(s.watchDone)
	for {
		select {
		case <-s.done:
			return
		case m := <-s.watch.ch:
			s.mu.Lock()
			if !s.closed {
				s.refresh(m)
			}
			s.mu.Unlock()
		case <-s.props.ch:
			s.mu.Lock()
			if !s.closed {
				s.refreshProposals()
			}
			s.mu.Unlock()
		case <-s.head.ch:
			ctx, cancel := context.WithTimeout(context.Background(), baselineTimeout)
			s.mu.Lock()
			p := s.ws.Project
			s.mu.Unlock()
			base := loadBaseline(ctx, p)
			cancel()
			s.mu.Lock()
			if !s.closed && p == s.ws.Project {
				s.ws.Base = base
				s.event(nil, nil)
			}
			s.mu.Unlock()
		}
	}
}

func (s *EditorSession) currentProposalVersions() (map[string]int, error) {
	ps, err := s.wf.Store(s.root).List()
	if err != nil {
		return nil, err
	}
	versions := make(map[string]int, len(ps))
	for _, p := range ps {
		versions[p.ID] = p.Revision
	}
	return versions, nil
}

func (s *EditorSession) refreshProposals() {
	versions, err := s.currentProposalVersions()
	if err != nil {
		s.event(nil, nil)
		return
	}
	ids := []string{}
	for id, rev := range versions {
		if prev, ok := s.proposalVersions[id]; !ok || prev != rev {
			ids = append(ids, id)
		}
	}
	for id := range s.proposalVersions {
		if _, ok := versions[id]; !ok {
			ids = append(ids, id)
		}
	}
	s.proposalVersions = versions
	if len(ids) != 0 {
		slices.Sort(ids)
		s.event(nil, ids)
	}
}

func (s *EditorSession) refresh(m fileChangedMsg) {
	paths := slices.Clone(m.paths)
	if scan := m.scan; scan != nil && scan.project != nil && !sameProject(s.ws.Project, scan.project) {
		different, _ := s.ws.adopt(scan.project, scan.loaded, false)
		paths = append(paths, different...)
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	var changed []string
	for _, path := range paths {
		if path == project.ConfigFile {
			continue
		}
		result, _ := s.ws.Refresh(path)
		conflict := result == DiskConflict || result == DiskGone
		if result != DiskSame || s.conflicts[path] != conflict {
			changed = append(changed, path)
		}
		if d := s.ws.Docs()[path]; d != nil {
			s.conflicts[path] = conflict
		}
	}
	s.pruneStaged()
	if len(changed) > 0 || m.scan != nil {
		s.event(changed, nil)
	}
}

func (s *EditorSession) open(path string) (*Doc, *EditorError) {
	path = filepath.ToSlash(path)
	if path == "" || !filepath.IsLocal(path) || path != filepath.ToSlash(filepath.Clean(path)) || path == "." {
		return nil, editorError("invalid_params", "Expected a project-relative document path", nil)
	}
	opened := s.ws.Docs()[path] != nil
	d, err := s.ws.Doc(path)
	if err != nil {
		return nil, editorError("document_unavailable", err.Error(), nil)
	}
	if !opened {
		paths := make(map[string]bool, len(s.ws.Docs()))
		for p := range s.ws.Docs() {
			paths[p] = true
		}
		s.watch.setOpen(paths)
	}
	return d, nil
}

func draftRevision(d *Doc) uint64 { return d.Ed.Buffer().Version() + 1 }

func (s *EditorSession) document(d *Doc) editorDocument {
	path, b := d.Ed.Path(), d.Ed.Buffer()
	rows := []editorOutlineRow{}
	o := newOutline()
	o.rebuild(s.ws)
	for _, e := range o.entries {
		if e.loc.Path != path || e.kind == entryFile || e.stale {
			continue
		}
		kind := map[entryKind]string{entrySection: "section", entryAnchor: "anchor", entryDecl: "declaration"}[e.kind]
		rows = append(rows, editorOutlineRow{Text: e.text, Depth: e.depth, Kind: kind, Position: b.Index().LSP(e.loc.Off)})
	}
	return editorDocument{ID: path, Path: path, Text: string(b.Bytes()), Revision: draftRevision(d), Outline: rows,
		Highlights: documentHighlights(d),
		Dirty:      b.Dirty(), Conflict: s.conflicts[path], CanUndo: b.CanUndo(), CanRedo: b.CanRedo()}
}

func editorWireRange(index *pos.Index, r pos.Range) editorRange {
	// A diagnostic offset may fall on a CRLF terminator. Only the content
	// boundary before the terminator is addressable.
	clip := func(off int) pos.LSPPosition {
		line := index.Line(off)
		return index.LSP(min(off, index.LineRange(line).End))
	}
	return editorRange{Start: clip(r.Start), End: clip(r.End)}
}

func (s *EditorSession) snapshot() (any, *EditorError) {
	ps, err := s.wf.Store(s.root).List()
	if err != nil {
		return nil, editorIOError(err)
	}
	documents := []editorDocument{}
	for _, path := range s.ws.OpenPaths() {
		if d := s.ws.Docs()[path]; d != nil {
			documents = append(documents, s.document(d))
		}
	}
	diagnostics := []editorDiagnostic{}
	for _, d := range s.ws.Diags {
		var revision uint64
		if opened := s.ws.Docs()[d.File]; opened != nil {
			revision = draftRevision(opened)
		}
		diagnostics = append(diagnostics, editorDiagnostic{Code: d.Code, Severity: d.Severity, File: d.File,
			Range: editorWireRange(pos.NewIndex(s.ws.Source(d.File)), d.Range), Message: d.Message, SourceRevision: revision})
	}
	proposals := []editorProposalSummary{}
	jobs := []map[string]string{}
	for _, p := range ps {
		if p.Status == proposal.StatusPending {
			proposals = append(proposals, editorProposalSummary{p.ID, p.Revision, p.Summary, p.Kind, p.Status, p.SourceKind})
			if p.CheckState == "queued" || p.CheckState == "running" {
				jobs = append(jobs, map[string]string{"proposalId": p.ID, "method": "check", "state": p.CheckState})
			}
		}
	}
	for id, method := range s.jobs {
		jobs = append(jobs, map[string]string{"proposalId": id, "method": method})
	}
	paths := append(slices.Clone(s.ws.Paths()), s.ws.ModelPaths()...)
	if paths == nil {
		paths = []string{}
	}
	return map[string]any{
		"root": s.root, "paths": paths, "documents": documents, "diagnostics": diagnostics,
		"proposals": proposals, "jobs": jobs, "sequence": s.sequence,
		"activeCheck": s.checkRunSnapshot(), "lastCheck": s.lastCheck,
	}, nil
}

type editorParams struct {
	Path                   string            `json:"path"`
	DocumentID             string            `json:"documentId"`
	ProposalID             string            `json:"proposalId"`
	ExpectedRevision       *uint64           `json:"expectedRevision"`
	ExpectedDraftRevisions map[string]uint64 `json:"expectedDraftRevisions"`
	SaveCleanDrafts        bool              `json:"saveCleanDrafts"`
	Edits                  []editorTextEdit  `json:"edits"`
	Hunks                  []int             `json:"hunks"`
	Question               *int              `json:"question"`
	Answer                 string            `json:"answer"`
	Reason                 string            `json:"reason"`
	ModelCheckHash         string            `json:"modelCheckHash"`
	Mode                   string            `json:"mode"`
	Names                  []string          `json:"names"`
	PreviewRevision        string            `json:"previewRevision"`
	ChangeIDs              []string          `json:"changeIds"`
	Message                string            `json:"message"`
}

func (s *EditorSession) Call(ctx context.Context, method string, raw json.RawMessage) (any, *EditorError) {
	var p editorParams
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, editorError("invalid_params", err.Error(), nil)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, editorError("session_closed", "The editor session is closed", nil)
	}
	switch method {
	case "session.snapshot":
		return s.snapshot()
	case "session.close":
		for path, d := range s.ws.Docs() {
			if d.Ed.Buffer().Dirty() {
				return nil, editorError("dirty_drafts", "Save or discard the open drafts before closing", path)
			}
		}
		if len(s.jobs) > 0 {
			return nil, editorError("busy", "Wait for the running job before closing", nil)
		}
		return map[string]any{"closed": true, "sequence": s.sequence}, nil
	case "document.open":
		d, e := s.open(p.Path)
		if e != nil {
			return nil, e
		}
		return s.document(d), nil
	case "document.reading":
		return s.readDocument(p)
	case "document.edit", "document.undo", "document.redo", "document.save", "document.discard":
		return s.changeDocument(method, p)
	case "proposal.get", "proposal.applyHunks", "proposal.saveDrafts", "proposal.answer", "proposal.reject":
		return s.changeProposal(ctx, method, p)
	case "proposal.preview":
		return s.previewProposal(p)
	case "proposal.recheck":
		return s.recheckProposal(ctx, p)
	case "commit.preview":
		return s.previewCommit(p)
	case "commit.draft":
		return s.draftCommitMessage(ctx, p)
	case "commit.create":
		return s.commitReviewed(p)
	case "check.preview":
		if e := s.checkReady(); e != nil {
			return nil, e
		}
		preview, e := s.wf.PreviewPropose(s.ws.Project)
		if e != nil {
			return nil, editorWorkflowError(e)
		}
		return preview, nil
	case "check.run":
		return s.runEditorCheck(ctx, p)
	default:
		return nil, editorError("method_not_found", fmt.Sprintf("Unknown editor method %q", method), nil)
	}
}

func (s *EditorSession) changeDocument(method string, p editorParams) (any, *EditorError) {
	d := s.ws.Docs()[p.DocumentID]
	if d == nil {
		return nil, editorError("document_unavailable", "Open the document before changing it", nil)
	}
	base := draftRevision(d)
	if p.ExpectedRevision == nil || *p.ExpectedRevision != base {
		return nil, editorError("stale_draft", "The draft revision changed", s.document(d))
	}
	b := d.Ed.Buffer()
	before := string(b.Bytes())
	changes := []editorTextEdit{}
	staged := s.proposalsStagedIn(d.Ed.Path())
	switch method {
	case "document.edit":
		after, e := applyEditorEdits(b.Index(), before, p.Edits)
		if e != nil {
			return nil, e
		}
		d.Ed.ReplaceAll(after, 0)
		if after != before {
			changes = editorTextChanges(before, after)
		}
	case "document.undo":
		if !d.Ed.Undo() {
			return nil, editorError("action_unavailable", "The draft has no change to undo", nil)
		}
	case "document.redo":
		if !d.Ed.Redo() {
			return nil, editorError("action_unavailable", "The draft has no change to redo", nil)
		}
	case "document.save":
		return s.save(d)
	case "document.discard":
		disk, err := os.ReadFile(filepath.Join(s.root, filepath.FromSlash(d.Ed.Path())))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				s.ws.TakeDisk(d, d.Disk)
				s.conflicts[d.Ed.Path()] = true
				break
			}
			return nil, editorIOError(err)
		}
		s.ws.TakeDisk(d, disk)
		delete(s.conflicts, d.Ed.Path())
	}
	if method != "document.edit" {
		changes = editorTextChanges(before, string(d.Ed.Buffer().Bytes()))
	}
	s.ws.Reparse()
	s.pruneStaged()
	s.event([]string{d.Ed.Path()}, staged)
	return editorDocumentChange{editorDocument: s.document(d), Sequence: s.sequence, BaseRevision: base, Edits: changes}, nil
}

func applyEditorEdits(index *pos.Index, before string, changes []editorTextEdit) (string, *EditorError) {
	splices := make([]edit.Splice, 0, len(changes))
	newline := strings.IndexByte(before, '\n')
	crlf := newline > 0 && before[newline-1] == '\r'
	for _, change := range changes {
		l, r := change.Range.Start, change.Range.End
		start, end := index.FromLSP(l), index.FromLSP(r)
		if index.LSP(start) != l || index.LSP(end) != r || start > end {
			return "", editorError("invalid_range", "The range is outside the document or splits a UTF-16 character", change.Range)
		}
		text := change.Text
		if crlf {
			text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n")
		}
		splices = append(splices, edit.Splice{Range: pos.Range{Start: start, End: end}, Old: before[start:end], New: text})
	}
	after, err := edit.Apply([]byte(before), splices)
	if err != nil {
		return "", editorError("invalid_range", err.Error(), nil)
	}
	return string(after), nil
}

func editorTextChanges(before, after string) []editorTextEdit {
	if before == after {
		return []editorTextEdit{}
	}
	index := pos.NewIndex([]byte(before))
	start, end, newEnd := editorChangeBounds(before, after)
	return []editorTextEdit{{Range: editorWireRange(index, pos.Range{Start: start, End: end}), Text: after[start:newEnd]}}
}

func editorChangeBounds(before, after string) (start, end, newEnd int) {
	for start < min(len(before), len(after)) && before[start] == after[start] {
		start++
	}
	end = len(before)
	newEnd = len(after)
	for end > start && newEnd > start && before[end-1] == after[newEnd-1] {
		end--
		newEnd--
	}
	for start > 0 && (!editorWireBoundary(before, start) || !editorWireBoundary(after, start)) {
		start--
	}
	for !editorWireBoundary(before, end) || !editorWireBoundary(after, newEnd) {
		end++
		newEnd++
	}
	return start, end, newEnd
}

func editorWireBoundary(text string, off int) bool {
	return off == 0 || off == len(text) ||
		(text[off]&0xC0 != 0x80 && !(text[off-1] == '\r' && text[off] == '\n'))
}
