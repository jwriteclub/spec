// Copyright 2026 Christopher O'Connell
// SPDX-License-Identifier: Apache-2.0

package workflow

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/jwriteclub/spec/internal/formal"
)

func TestNewModelErrorsIgnoresMovedPlaces(t *testing.T) {
	diag := func(msg string) formal.Diagnostic {
		return formal.Diagnostic{Path: "M.tla", Severity: formal.SeverityError, Message: msg}
	}
	tests := []struct {
		name          string
		before, after string
	}{
		{"line and column", "Unknown operator at line 3, column 5.", "Unknown operator at line 7, column 9."},
		{"line only", "Error at line 3.", "Error at line 8."},
		{"col span", "Multiply-defined symbol 'x': this definition or declaration conflicts \nwith the one at line 2, col 1 to line 2, col 6 of module M.",
			"Multiply-defined symbol 'x': this definition or declaration conflicts \nwith the one at line 4, col 3 to line 4, col 8 of module M."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := NewModelErrors([]formal.Diagnostic{diag(tc.after)}, []formal.Diagnostic{diag(tc.before)})
			assert.Empty(t, got)
		})
	}
	got := NewModelErrors([]formal.Diagnostic{diag("Unknown operator `y' at line 3, column 5.")},
		[]formal.Diagnostic{diag("Unknown operator `x' at line 3, column 5.")})
	assert.Len(t, got, 1, "a different message is a new error")
}
