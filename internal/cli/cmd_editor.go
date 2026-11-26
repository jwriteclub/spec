// Copyright 2026 Christopher O'Connell
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"github.com/spf13/cobra"

	"github.com/jwriteclub/spec/internal/editorrpc"
)

func (s *session) editorCommand() *cobra.Command {
	var stdio bool
	cmd := &cobra.Command{
		Use:   "editor",
		Short: "serve the native editor protocol",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !stdio {
				s.result = usageErr("spec editor requires --stdio")
				return nil
			}
			if s.json {
				s.result = usageErr("spec editor speaks JSON-RPC on stdout and has no --json output")
				return nil
			}
			root := s.env.Cwd
			if s.project != "" {
				resolved, o := s.resolveRoot()
				if o != nil {
					s.result = o
					return nil
				}
				root = resolved
			}
			if err := editorrpc.Serve(cmd.Context(), s.env.Stdin, s.env.Stdout, root, s.workflow()); err != nil {
				s.result = internalErr(err)
				return nil
			}
			s.result = &outcome{exit: exitOK}
			return nil
		},
	}
	cmd.Flags().BoolVar(&stdio, "stdio", false, "serve JSON-RPC over stdin and stdout")
	return cmd
}
