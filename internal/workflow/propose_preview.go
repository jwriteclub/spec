// Copyright 2026 Christopher O'Connell
// SPDX-License-Identifier: Apache-2.0

package workflow

import (
	"encoding/json"

	"github.com/jwriteclub/spec/internal/baseline"
	"github.com/jwriteclub/spec/internal/mdspec"
	"github.com/jwriteclub/spec/internal/project"
	"github.com/jwriteclub/spec/internal/proposal"
)

type ProposePreview struct {
	Revision string             `json:"revision"`
	Anchors  []ProposeAnchor    `json:"anchors"`
	Skipped  []baseline.Skipped `json:"skipped"`
}

type ProposeAnchor struct {
	baseline.Entry
	Before string `json:"before"`
	After  string `json:"after"`
}

func proposeAnchor(base *baseline.Baseline, work *mdspec.Spec, entry baseline.Entry) ProposeAnchor {
	body := func(spec *mdspec.Spec, anchor *mdspec.Anchor) string {
		if anchor == nil {
			return ""
		}
		return string(spec.File(anchor.File).Source()[anchor.BodyRange.Start:anchor.BodyRange.End])
	}
	return ProposeAnchor{
		Entry: entry, Before: body(base.Spec, entry.Old), After: body(work, entry.New),
	}
}

func proposalPreviewRevision(base *baseline.Baseline, work *mdspec.Spec, diff *baseline.Diff) string {
	anchors := make([]ProposeAnchor, 0, len(diff.Entries))
	for _, entry := range diff.Entries {
		anchors = append(anchors, proposeAnchor(base, work, entry))
	}
	data, _ := json.Marshal(struct {
		Commit  string
		Anchors []ProposeAnchor
		Skipped []baseline.Skipped
	}{base.Commit, anchors, diff.Skipped})
	return proposal.FileHash(data)
}

// PreviewPropose lists saved anchor changes that can be selected for review.
// Propose revalidates the comparison before checking or restoring any text.
func (w *Workflow) PreviewPropose(proj *project.Project) (*ProposePreview, *Error) {
	loaded, err := proj.Load(nil)
	if err != nil {
		return nil, internalErr(err)
	}
	base, e := w.LoadBaseline(proj, baseline.Source{}, false)
	if e != nil {
		return nil, e
	}
	if base.State == baseline.StateUnavailable {
		return nil, NoBaseline(base)
	}
	diff := baseline.Compare(base.Spec, loaded.Spec)
	evidence, err := w.Store(proj.Root).Applied()
	if err != nil {
		return nil, fail(ExitFail, "proposals_unreadable", "cannot read the proposal store: %v", err)
	}
	result := &ProposePreview{Revision: proposalPreviewRevision(base, loaded.Spec, diff), Anchors: []ProposeAnchor{}, Skipped: diff.Skipped}
	for _, entry := range diff.Entries {
		if !entry.NeedsChangeTrailer() || entry.Status == baseline.Renamed {
			continue
		}
		if acc := AccountFor(entry, base.Spec, loaded.Spec, evidence); len(acc.IDs) > 0 || acc.Whole {
			continue
		}
		result.Anchors = append(result.Anchors, proposeAnchor(base, loaded.Spec, entry))
	}
	return result, nil
}
