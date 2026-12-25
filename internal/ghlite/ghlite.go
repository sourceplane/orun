package ghlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"
)

func jsonBytes(v any) ([]byte, error) { return json.Marshal(v) }

// Sleep waits, or ends with the context.
func Sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// Run is one gh command line. It answers the exit code, having said on stderr
// what went wrong.
func Run(ctx context.Context, args []string, deps Deps) int {
	if deps.Sleep == nil {
		deps.Sleep = Sleep
	}
	c := &client{Deps: deps}
	root := &cobra.Command{
		Use:           "gh",
		Short:         "GitHub in this session: pull requests, checks, runs and the REST API",
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       "2.0.0 (orun: the part that a session uses, with no token)",
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.PersistentFlags().StringVarP(&c.repoFlag, "repo", "R", "", "another repository, OWNER/REPO")
	root.AddCommand(c.prCommand(), c.runCommand(), c.repoCommand(), c.apiCommand(), c.authCommand(),
		unavailable("workflow", "a session can't start or change workflows. Push to its branch, or `gh run rerun` a run of it"),
		unavailable("secret", "a session can't read or change GitHub secrets"),
		unavailable("variable", "a session can't read or change GitHub variables"),
		unavailable("issue", "use the REST API: gh api repos/{owner}/{repo}/issues"),
		unavailable("release", "use the REST API to read: gh api repos/{owner}/{repo}/releases"),
		unavailable("search", "GitHub's search isn't available in a session"),
		unavailable("extension", "gh extensions aren't available in a session"))
	root.SetArgs(args)
	root.SetIn(deps.Stdin)
	root.SetOut(deps.Stdout)
	root.SetErr(deps.Stderr)
	err := root.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	var exit *ExitError
	if errors.As(err, &exit) {
		return exit.Code
	}
	fmt.Fprintf(deps.Stderr, "gh: %v\n", err)
	return 1
}
