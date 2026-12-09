// Copyright 2026 Christopher O'Connell
// SPDX-License-Identifier: Apache-2.0

package tui

import (
	"bytes"
	"slices"
	"unicode"
	"unicode/utf8"

	"github.com/jwriteclub/spec/internal/edit"
	"github.com/jwriteclub/spec/internal/pos"
	"github.com/jwriteclub/spec/internal/proposal"
	"github.com/jwriteclub/spec/internal/tui/editor"
)

type editorHighlight struct {
	Range editorRange `json:"range"`
	Kind  string      `json:"kind"`
}

func documentHighlights(d *Doc) []editorHighlight {
	index := d.Ed.Buffer().Index()
	spans := d.Ed.Spans()
	out := make([]editorHighlight, 0, len(spans))
	for _, span := range spans {
		kind := ""
		switch span.Flags {
		case editor.FInv, editor.FInvSite:
			kind = "invariant"
		case editor.FDef, editor.FDefSite:
			kind = "definition"
		case editor.FSection, editor.FLabel, editor.FModelDecl:
			kind = "heading"
		case editor.FBadRef, editor.FDiagError:
			kind = "error"
		case editor.FCode, editor.FModelComment:
			kind = "muted"
		case editor.FModelKeyword, editor.FModelOperator, editor.FModelTagKey, editor.FModelLink:
			kind = "keyword"
		case editor.FModelNumber, editor.FModelString:
			kind = "literal"
		case editor.FDiagWarn, editor.FDiagHint, editor.FSpell:
			kind = "warning"
		}
		if kind != "" {
			out = append(out, editorHighlight{Range: editorWireRange(index, pos.Range{Start: span.Start, End: span.End}), Kind: kind})
		}
	}
	return out
}

// previewProposal locates the proposal against the current draft. It can show
// an unchecked proposal since previewing has no decision or file side effects.
func (s *EditorSession) previewProposal(args editorParams) (any, *EditorError) {
	p, e := s.loadReviewed(args)
	if e != nil {
		return nil, e
	}
	s.stagedOn(p)
	d, e := s.open(args.Path)
	if e != nil {
		return nil, e
	}
	s.ws.Reparse()
	selected := make(map[int]bool, len(args.Hunks))
	for _, n := range args.Hunks {
		if !slices.Contains(reviewHunks(p), n) {
			return nil, editorError("action_unavailable", "That edit is already staged or applied", nil)
		}
		selected[n] = true
	}
	if len(selected) == 0 {
		return nil, editorError("invalid_params", "Select a proposal edit to preview", nil)
	}
	var prepared *proposal.Prepared
	var err error
	if p.IsModel() {
		prepared, err = p.PrepareModel(s.ws.Source(p.Model.File), selected)
	} else {
		prepared, err = p.Prepare(s.ws.Spec, selected)
	}
	if err != nil {
		return nil, editorError("preview_unavailable", err.Error(), nil)
	}
	for _, file := range prepared.Edits {
		if file.Path != d.Ed.Path() || !bytes.Equal(file.Snapshot, d.Ed.Buffer().Bytes()) {
			continue
		}
		after, err := edit.Apply(file.Snapshot, file.Splices)
		if err != nil {
			return nil, editorError("preview_unavailable", err.Error(), nil)
		}
		return map[string]any{"document": s.document(d), "edits": inlineChanges(file, string(after)), "failed": prepared.Failed}, nil
	}
	if len(prepared.Failed) > 0 {
		return nil, editorError("preview_unavailable", prepared.Failed[0].Reason, prepared.Failed)
	}
	return nil, editorError("preview_unavailable", "There are no unapplied text changes in this file", nil)
}

func inlineChanges(file edit.FileEdit, after string) []editorTextEdit {
	before := string(file.Snapshot)
	index := pos.NewIndex(file.Snapshot)
	changes := make([]editorTextEdit, 0, len(file.Splices))
	for _, sp := range file.Splices {
		if sp.Old == sp.New {
			continue
		}
		lo, hi, newEnd := editorChangeBounds(sp.Old, sp.New)
		lo, hi, newEnd = expandInlineWords(sp.Old, sp.New, lo, hi, newEnd)
		r := pos.Range{Start: sp.Range.Start + lo, End: sp.Range.Start + hi}
		if !editorWireBoundary(before, r.Start) || !editorWireBoundary(before, r.End) {
			return editorTextChanges(before, after)
		}
		changes = append(changes, editorTextEdit{Range: editorWireRange(index, r), Text: sp.New[lo:newEnd]})
	}
	return changes
}

// Keep a shared prefix or suffix from splitting a visible word in two, as
// in changing "twice" to "three times". Only shared bytes are expanded.
func expandInlineWords(old, newText string, lo, hi, newEnd int) (int, int, int) {
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' }
	at := func(s string, offset int) bool {
		r, _ := utf8.DecodeRuneInString(s[offset:])
		return word(r)
	}
	before := func(s string, offset int) bool {
		r, _ := utf8.DecodeLastRuneInString(s[:offset])
		return word(r)
	}
	if at(old, lo) || at(newText, lo) {
		for lo > 0 && before(old, lo) {
			_, n := utf8.DecodeLastRuneInString(old[:lo])
			lo -= n
		}
	}
	if before(old, hi) || before(newText, newEnd) {
		for hi < len(old) && newEnd < len(newText) && at(old, hi) {
			_, n := utf8.DecodeRuneInString(old[hi:])
			hi += n
			newEnd += n
		}
	}
	return lo, hi, newEnd
}
