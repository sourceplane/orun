package main

import (
	"context"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sourceplane/orun/internal/cliauth"
	"github.com/sourceplane/orun/internal/ghlite"
)

// registerGhCommand adds `orun gh`: what `gh` runs in a sandbox that holds no
// GitHub token. Hidden: anywhere else the real gh does more.
func registerGhCommand(root *cobra.Command) {
	root.AddCommand(&cobra.Command{
		Use:                "gh",
		Short:              "GitHub from an agent session that holds no token (internal)",
		Hidden:             true,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			code := ghlite.Run(cmd.Context(), args, ghlite.Deps{
				Stdin:  cmd.InOrStdin(),
				Stdout: cmd.OutOrStdout(),
				Stderr: cmd.ErrOrStderr(),
				Getenv: os.Getenv,
				Token:  func(context.Context) string { return cliauth.GitHubTokenFromEnv() },
				Git: func(ctx context.Context, args ...string) (string, error) {
					git := exec.CommandContext(ctx, "git", args...)
					git.Stderr = cmd.ErrOrStderr()
					out, err := git.Output()
					return strings.TrimSpace(string(out)), err
				},
			})
			if code != 0 {
				os.Exit(code)
			}
			return nil
		},
	})
}
