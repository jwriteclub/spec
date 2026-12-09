// Copyright 2026 Christopher O'Connell
// SPDX-License-Identifier: Apache-2.0

package tui

import (
	"sort"
	"strings"

	"github.com/jwriteclub/spec/internal/mdspec"
	"github.com/yuin/goldmark/ast"
	gfm "github.com/yuin/goldmark/extension/ast"
)

type readingNode struct {
	Kind     string        `json:"kind"`
	Text     string        `json:"text,omitempty"`
	Level    int           `json:"level,omitempty"`
	Children []readingNode `json:"children,omitempty"`
}

func (s *EditorSession) readDocument(p editorParams) (any, *EditorError) {
	d, e := s.open(p.Path)
	if e != nil {
		return nil, e
	}
	revision := draftRevision(d)
	if p.ExpectedRevision == nil || *p.ExpectedRevision != revision {
		return nil, editorError("stale_draft", "The document changed. Refresh the reading view.", nil)
	}
	var sections []readingNode
	if f := s.ws.File(p.Path); f != nil && f.Document() != nil && f.ValidUTF8 {
		sections = readingChildren(f, f.Document())
	}
	return map[string]any{"revision": revision, "blocks": sections}, nil
}

func readingChildren(f *mdspec.File, node ast.Node) []readingNode {
	var out []readingNode
	for c := node.FirstChild(); c != nil; c = c.NextSibling() {
		out = append(out, readingNodes(f, c)...)
	}
	return out
}

func readingNodes(f *mdspec.File, node ast.Node) []readingNode {
	src := f.Source()
	kind := ""
	level := 0
	switch n := node.(type) {
	case *ast.Text:
		value := string(n.Segment.Value(src))
		parts := []readingNode{}
		// Keep Spec's parsed references distinct from the surrounding prose.
		start := n.Segment.Start
		at := sort.Search(len(f.Occurrences), func(i int) bool { return f.Occurrences[i].Range.Start >= start })
		last := 0
		for _, o := range f.Occurrences[at:] {
			lo, hi := o.Range.Start-start, o.Range.End-start
			if lo >= len(value) {
				break
			}
			if lo < last || hi > len(value) {
				continue
			}
			if lo > last {
				parts = append(parts, readingNode{Kind: "text", Text: value[last:lo]})
			}
			parts = append(parts, readingNode{Kind: "anchor", Text: value[lo:hi]})
			last = hi
		}
		value = value[last:]
		if n.HardLineBreak() {
			value += "\n"
		} else if n.SoftLineBreak() {
			value += " "
		}
		if value != "" {
			parts = append(parts, readingNode{Kind: "text", Text: value})
		}
		return parts
	case *ast.String:
		return []readingNode{{Kind: "text", Text: string(n.Value)}}
	case *ast.Heading:
		kind, level = "heading", n.Level
	case *ast.Paragraph, *ast.TextBlock:
		kind = "paragraph"
	case *ast.Emphasis:
		kind, level = "emphasis", n.Level
	case *ast.CodeSpan:
		kind = "code"
	case *ast.Link:
		kind = "link"
	case *ast.AutoLink:
		return []readingNode{{Kind: "link", Text: string(n.Label(src))}}
	case *ast.ThematicBreak:
		return []readingNode{{Kind: "rule"}}
	case *ast.Blockquote:
		kind = "quote"
	case *ast.List:
		kind = "list"
		if n.IsOrdered() {
			level = n.Start
		}
	case *ast.ListItem:
		kind = "item"
	case *ast.CodeBlock, *ast.FencedCodeBlock, *ast.HTMLBlock:
		lines := node.Lines()
		var b strings.Builder
		for i := 0; i < lines.Len(); i++ {
			segment := lines.At(i)
			b.Write(segment.Value(src))
		}
		return []readingNode{{Kind: "codeBlock", Text: b.String()}}
	case *ast.RawHTML:
		var b strings.Builder
		for i := 0; i < n.Segments.Len(); i++ {
			segment := n.Segments.At(i)
			b.Write(segment.Value(src))
		}
		return []readingNode{{Kind: "text", Text: b.String()}}
	case *gfm.Table:
		kind = "table"
	case *gfm.TableHeader, *gfm.TableRow:
		kind = "row"
	case *gfm.TableCell:
		kind = "cell"
	case *gfm.Strikethrough:
		kind = "strike"
	case *gfm.TaskCheckBox:
		label := "☐ "
		if n.IsChecked {
			label = "☑ "
		}
		return []readingNode{{Kind: "text", Text: label}}
	default:
		return readingChildren(f, node)
	}
	return []readingNode{{Kind: kind, Level: level, Children: readingChildren(f, node)}}
}
