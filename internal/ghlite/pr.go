package ghlite

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func sortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

var pullURLRe = regexp.MustCompile(`^https://github\.com/([^/]+/[^/]+)/pull/(\d+)`)

// pull is the pull request an argument names: a number, an address, a branch,
// or with none, the current branch's.
func (c *client) pull(ctx context.Context, args []string) (map[string]any, error) {
	arg := ""
	if len(args) > 0 {
		arg = args[0]
	}
	if m := pullURLRe.FindStringSubmatch(arg); m != nil {
		c.repo, arg, c.elsewhere = m[1], m[2], true
	}
	if n, err := strconv.Atoi(strings.TrimPrefix(arg, "#")); err == nil && arg != "" {
		return c.pullByNumber(ctx, int64(n))
	}
	branch := arg
	if branch == "" {
		b, err := c.currentBranch(ctx)
		if err != nil {
			return nil, fmt.Errorf("%w: name the pull request", err)
		}
		branch = b
	}
	repo, err := c.repository(ctx)
	if err != nil {
		return nil, err
	}
	owner, _, _ := strings.Cut(repo, "/")
	found, err := c.all(ctx, "repos/"+repo+"/pulls"+query("head", owner+":"+branch, "state", "all"), "", 30)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("no pull requests found for branch %q", branch)
	}
	// The open one, else the newest.
	best := found[0]
	for _, p := range found {
		if str(p, "state") == "open" {
			best = p
			break
		}
	}
	return c.pullByNumber(ctx, num(best, "number"))
}

func (c *client) pullByNumber(ctx context.Context, n int64) (map[string]any, error) {
	path, err := c.at(ctx, "pulls/%d", n)
	if err != nil {
		return nil, err
	}
	var p map[string]any
	err = c.get(ctx, path, &p)
	return p, err
}

func prState(p map[string]any) string {
	if str(p, "merged_at") != "" {
		return "MERGED"
	}
	return strings.ToUpper(str(p, "state"))
}

func login(v any, path ...string) any {
	return map[string]any{"login": str(v, append(path, "login")...)}
}

func labels(v any) any {
	out := []any{}
	list, _ := dig(v, "labels").([]any)
	for _, l := range list {
		out = append(out, map[string]any{"name": str(l, "name"), "color": str(l, "color"), "description": str(l, "description")})
	}
	return out
}

// prFields is gh's `pr view --json`.
func (c *client) prFields(ctx context.Context, p map[string]any) map[string]func() (any, error) {
	val := func(v any) func() (any, error) { return func() (any, error) { return v, nil } }
	n := num(p, "number")
	list := func(format string, shape func(map[string]any) any) func() (any, error) {
		return func() (any, error) {
			path, err := c.at(ctx, format, n)
			if err != nil {
				return nil, err
			}
			items, err := c.all(ctx, path, "", 1000)
			if err != nil {
				return nil, err
			}
			out := make([]any, 0, len(items))
			for _, it := range items {
				out = append(out, shape(it))
			}
			return out, nil
		}
	}
	mergeable := "UNKNOWN"
	if ok, known := p["mergeable"].(bool); known {
		mergeable = map[bool]string{true: "MERGEABLE", false: "CONFLICTING"}[ok]
	}
	var mergeCommit any
	if prState(p) == "MERGED" {
		mergeCommit = map[string]any{"oid": str(p, "merge_commit_sha")}
	}
	known := map[string]func() (any, error){
		"number": val(n), "title": val(str(p, "title")), "body": val(str(p, "body")), "url": val(str(p, "html_url")),
		"id": val(str(p, "node_id")), "state": val(prState(p)), "closed": val(str(p, "state") == "closed"),
		"isDraft": val(dig(p, "draft") == true), "author": val(login(p, "user")), "labels": val(labels(p)),
		"headRefName": val(str(p, "head", "ref")), "headRefOid": val(str(p, "head", "sha")),
		"baseRefName": val(str(p, "base", "ref")), "baseRefOid": val(str(p, "base", "sha")),
		"createdAt": val(p["created_at"]), "updatedAt": val(p["updated_at"]), "closedAt": val(p["closed_at"]), "mergedAt": val(p["merged_at"]),
		"mergeable": val(mergeable), "mergeStateStatus": val(strings.ToUpper(str(p, "mergeable_state"))), "mergeCommit": val(mergeCommit),
		"additions": val(num(p, "additions")), "deletions": val(num(p, "deletions")), "changedFiles": val(num(p, "changed_files")),
		"files": list("pulls/%d/files", func(f map[string]any) any {
			return map[string]any{"path": str(f, "filename"), "additions": num(f, "additions"), "deletions": num(f, "deletions")}
		}),
		"commits": list("pulls/%d/commits", func(m map[string]any) any {
			headline, body, _ := strings.Cut(str(m, "commit", "message"), "\n")
			return map[string]any{"oid": str(m, "sha"), "messageHeadline": headline, "messageBody": strings.TrimSpace(body), "committedDate": str(m, "commit", "committer", "date")}
		}),
		"comments": list("issues/%d/comments", func(m map[string]any) any {
			return map[string]any{"id": str(m, "node_id"), "author": login(m, "user"), "body": str(m, "body"), "createdAt": str(m, "created_at"), "url": str(m, "html_url")}
		}),
		"reviews": list("pulls/%d/reviews", func(m map[string]any) any {
			return map[string]any{"id": str(m, "node_id"), "author": login(m, "user"), "body": str(m, "body"), "state": str(m, "state"), "submittedAt": str(m, "submitted_at"), "commit": map[string]any{"oid": str(m, "commit_id")}}
		}),
	}
	known["statusCheckRollup"] = func() (any, error) {
		checks, err := c.checks(ctx, str(p, "head", "sha"))
		if err != nil {
			return nil, err
		}
		out := make([]any, 0, len(checks))
		for _, k := range checks {
			out = append(out, map[string]any{"__typename": "CheckRun", "name": k.Name, "status": strings.ToUpper(k.status), "conclusion": strings.ToUpper(k.conclusion), "workflowName": k.Workflow, "detailsUrl": k.Link, "startedAt": k.StartedAt, "completedAt": k.CompletedAt})
		}
		return out, nil
	}
	return known
}

// check is one of a commit's checks, as `gh pr checks` shows it.
type check struct {
	Name        string
	Workflow    string
	Link        string
	StartedAt   any
	CompletedAt any
	event       string
	status      string
	conclusion  string
}

// Bucket is gh's word for how it stands.
func (k check) Bucket() string {
	if k.status != "completed" {
		return "pending"
	}
	switch k.conclusion {
	case "success", "neutral":
		return "pass"
	case "skipped":
		return "skipping"
	case "cancelled":
		return "cancel"
	}
	return "fail"
}

func (k check) state() string {
	if k.status != "completed" {
		return strings.ToUpper(k.status)
	}
	return strings.ToUpper(k.conclusion)
}

// newest leaves out a check that a newer one has replaced, as gh does. Two
// workflows may each have a job of one name; where a check's workflow isn't
// known, only a cancelled one is taken as replaced, so no failure is hidden.
func newest(checks []check) []check {
	latest := map[string]string{}
	key := func(k check) string { return k.Name + "\x00" + k.Workflow + "\x00" + k.event }
	started := func(k check) string { s, _ := k.StartedAt.(string); return s }
	for _, k := range checks {
		latest[key(k)] = max(latest[key(k)], started(k))
	}
	out := checks[:0:0]
	for _, k := range checks {
		if started(k) < latest[key(k)] && (k.event != "" || k.conclusion == "cancelled") {
			continue
		}
		out = append(out, k)
	}
	return out
}

// checks is every check of a commit: check runs, and the older statuses.
func (c *client) checks(ctx context.Context, sha string) ([]check, error) {
	path, err := c.at(ctx, "commits/%s/", sha)
	if err != nil {
		return nil, err
	}
	runs, err := c.all(ctx, path+"check-runs?filter=latest", "check_runs", 1000)
	var refused *apiError
	if err != nil && !(errors.As(err, &refused) && refused.Status == http.StatusForbidden) {
		return nil, err
	}
	// The workflow each belongs to, by its suite.
	where, werr := c.at(ctx, "actions/runs?head_sha=%s", sha)
	if werr != nil {
		return nil, werr
	}
	workflows, werr := c.all(ctx, where, "workflow_runs", 1000)
	if err != nil && werr != nil {
		return nil, err
	}
	bySuite := map[int64]map[string]any{}
	for _, w := range workflows {
		bySuite[num(w, "check_suite_id")] = w
	}
	out := make([]check, 0, len(runs))
	for _, r := range runs {
		w := bySuite[num(r, "check_suite", "id")]
		out = append(out, check{Name: str(r, "name"), Workflow: str(w, "name"), event: str(w, "event"), Link: str(r, "details_url"), StartedAt: r["started_at"], CompletedAt: r["completed_at"], status: str(r, "status"), conclusion: str(r, "conclusion")})
	}
	if err != nil {
		// A token that may not read checks can read the runs behind them.
		for _, w := range workflows {
			out = append(out, check{Name: str(w, "name"), Workflow: str(w, "name"), event: str(w, "event"), Link: str(w, "html_url"), StartedAt: w["run_started_at"], CompletedAt: w["updated_at"], status: str(w, "status"), conclusion: str(w, "conclusion")})
		}
	}
	out = newest(out)
	// Best effort: a token may not read them, and few repositories have any.
	if statuses, err := c.all(ctx, path+"status", "statuses", 100); err == nil {
		for _, s := range statuses {
			k := check{Name: str(s, "context"), Link: str(s, "target_url"), StartedAt: s["created_at"], CompletedAt: s["updated_at"], status: "completed", conclusion: str(s, "state")}
			if k.conclusion == "pending" {
				k.status, k.conclusion = "in_progress", ""
			}
			out = append(out, k)
		}
	}
	return out, nil
}

func (c *client) prCommand() *cobra.Command {
	pr := group("pr", "Work with pull requests")
	pr.AddCommand(c.prCheckout(), c.prView(), c.prList(), c.prCreate(), c.prChecks(), c.prMerge(), c.prComment(), c.prEdit(), c.prDiff(),
		c.prSetState("close", "closed"), c.prSetState("reopen", "open"),
		unavailable("ready", "GitHub marks a draft ready through GraphQL alone, which a session can't reach. Open the pull request without --draft, or ask a person to mark it ready"),
		unavailable("review", "a session doesn't review pull requests. Comment on its own with gh pr comment"))
	return pr
}

// unavailable is a gh command that ends with the reason, whatever its flags.
func unavailable(name, reason string) *cobra.Command {
	return &cobra.Command{Use: name, Hidden: true, DisableFlagParsing: true, RunE: func(*cobra.Command, []string) error { return errors.New(reason) }}
}

// group is a command that holds others. One it doesn't know is an error, so
// `gh pr something && next` never goes on as if it had worked.
func group(use, short string) *cobra.Command {
	return &cobra.Command{Use: use, Short: short, RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) > 0 {
			return fmt.Errorf("`gh %s %s` isn't available in a session. See `gh %s --help`, or use the REST API with `gh api`", use, args[0], use)
		}
		return cmd.Help()
	}, FParseErrWhitelist: cobra.FParseErrWhitelist{UnknownFlags: true}}
}

func outputFlags(cmd *cobra.Command, o *output) {
	cmd.Flags().StringSliceVar(&o.fields, "json", nil, "print these fields as JSON")
	cmd.Flags().StringVarP(&o.jq, "jq", "q", "", "filter the JSON with a jq expression")
}

func (o output) check() error {
	if o.jq != "" && len(o.fields) == 0 {
		return errors.New("cannot use --jq without specifying --json")
	}
	return nil
}

func (c *client) prView() *cobra.Command {
	var o output
	var comments bool
	cmd := &cobra.Command{Use: "view [number|url|branch]", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		if err := o.check(); err != nil {
			return err
		}
		p, err := c.pull(ctx, args)
		if err != nil {
			return err
		}
		known := c.prFields(ctx, p)
		if len(o.fields) > 0 {
			v, err := pick(o.fields, known)
			if err != nil {
				return err
			}
			return c.print(ctx, o, v)
		}
		fmt.Fprintf(c.Stdout, "title:\t%s\nstate:\t%s\nauthor:\t%s\nnumber:\t%d\nurl:\t%s\nhead:\t%s\nbase:\t%s\nadditions:\t%d\ndeletions:\t%d\n--\n%s\n",
			str(p, "title"), shownState(p), str(p, "user", "login"), num(p, "number"), str(p, "html_url"), str(p, "head", "ref"), str(p, "base", "ref"), num(p, "additions"), num(p, "deletions"), str(p, "body"))
		if comments {
			said, err := known["comments"]()
			if err != nil {
				return err
			}
			for _, m := range said.([]any) {
				fmt.Fprintf(c.Stdout, "--\nauthor:\t%s\ncreated:\t%s\n%s\n", str(m, "author", "login"), str(m, "createdAt"), str(m, "body"))
			}
		}
		return nil
	}}
	outputFlags(cmd, &o)
	cmd.Flags().BoolVarP(&comments, "comments", "c", false, "show its comments")
	return cmd
}

func shownState(p map[string]any) string {
	if prState(p) == "OPEN" && dig(p, "draft") == true {
		return "DRAFT"
	}
	return prState(p)
}

func (c *client) prList() *cobra.Command {
	var o output
	var state, head, base string
	var limit int
	cmd := &cobra.Command{Use: "list", Aliases: []string{"ls"}, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		ctx := cmd.Context()
		if err := o.check(); err != nil {
			return err
		}
		ask := state
		switch state {
		case "open", "closed", "all":
		case "merged":
			ask = "closed"
		default:
			return fmt.Errorf("invalid --state %q: open, closed, merged or all", state)
		}
		repo, err := c.repository(ctx)
		if err != nil {
			return err
		}
		if head != "" && !strings.Contains(head, ":") {
			owner, _, _ := strings.Cut(repo, "/")
			head = owner + ":" + head
		}
		read := limit
		if state == "merged" {
			read = max(limit*5, 100) // closed ones that were not merged fall out
		}
		found, err := c.all(ctx, "repos/"+repo+"/pulls"+query("state", ask, "head", head, "base", base), "", read)
		if err != nil {
			return err
		}
		shown := make([]any, 0, len(found))
		for _, p := range found {
			if (state == "merged" && prState(p) != "MERGED") || len(shown) >= limit {
				continue
			}
			if len(o.fields) == 0 {
				fmt.Fprintf(c.Stdout, "%d\t%s\t%s\t%s\n", num(p, "number"), str(p, "title"), str(p, "head", "ref"), shownState(p))
				shown = append(shown, nil)
				continue
			}
			for _, f := range o.fields {
				// A list leaves these out, and a wrong zero would be believed.
				switch f {
				case "additions", "deletions", "changedFiles", "mergeable", "mergeStateStatus":
					if _, whole := p["additions"]; !whole {
						if p, err = c.pullByNumber(ctx, num(p, "number")); err != nil {
							return err
						}
					}
				}
			}
			v, err := pick(o.fields, c.prFields(ctx, p))
			if err != nil {
				return err
			}
			shown = append(shown, v)
		}
		if len(o.fields) == 0 {
			return nil
		}
		return c.print(ctx, o, shown)
	}}
	outputFlags(cmd, &o)
	cmd.Flags().StringVarP(&state, "state", "s", "open", "open, closed, merged or all")
	cmd.Flags().StringVarP(&head, "head", "H", "", "from this branch")
	cmd.Flags().StringVarP(&base, "base", "B", "", "into this branch")
	cmd.Flags().IntVarP(&limit, "limit", "L", 30, "how many at most")
	return cmd
}

// text is a flag's value, or the file another names, "-" for stdin.
func (c *client) text(value, file string) (string, error) {
	switch file {
	case "":
		return value, nil
	case "-":
		b, err := io.ReadAll(c.Stdin)
		return string(b), err
	}
	b, err := os.ReadFile(file)
	return string(b), err
}

func (c *client) prCreate() *cobra.Command {
	var title, body, bodyFile, base, head string
	var draft, fill bool
	var addLabels []string
	cmd := &cobra.Command{Use: "create", Aliases: []string{"new"}, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		ctx := cmd.Context()
		said, err := c.text(body, bodyFile)
		if err != nil {
			return err
		}
		if head == "" {
			if head, err = c.currentBranch(ctx); err != nil {
				return fmt.Errorf("%w: name the branch with --head", err)
			}
		}
		if fill {
			if title == "" {
				if title, err = c.Git(ctx, "log", "-1", "--format=%s", head); err != nil {
					return err
				}
			}
			if said == "" {
				if said, err = c.Git(ctx, "log", "-1", "--format=%b", head); err != nil {
					return err
				}
			}
		}
		if title == "" {
			return errors.New("must provide `--title` and `--body` (or `--fill`)")
		}
		repo, err := c.repository(ctx)
		if err != nil {
			return err
		}
		if base == "" {
			var r map[string]any
			if err := c.get(ctx, "repos/"+repo, &r); err != nil {
				return err
			}
			base = str(r, "default_branch")
		}
		var made map[string]any
		if err := c.write(ctx, http.MethodPost, "repos/"+repo+"/pulls", map[string]any{"title": title, "body": said, "head": head, "base": base, "draft": draft}, &made); err != nil {
			var refused *apiError
			if errors.As(err, &refused) && refused.Status == http.StatusUnprocessableEntity {
				return fmt.Errorf("pull request create failed: %w. Is %s pushed, with commits that %s doesn't have?", err, head, base)
			}
			return fmt.Errorf("pull request create failed: %w", err)
		}
		fmt.Fprintln(c.Stdout, str(made, "html_url"))
		if len(addLabels) > 0 {
			if err := c.write(ctx, http.MethodPost, fmt.Sprintf("repos/%s/issues/%d/labels", repo, num(made, "number")), map[string]any{"labels": addLabels}, nil); err != nil {
				return fmt.Errorf("the pull request is open, but its labels were not added: %w", err)
			}
		}
		return nil
	}}
	f := cmd.Flags()
	f.StringVarP(&title, "title", "t", "", "its title")
	f.StringVarP(&body, "body", "b", "", "its description")
	f.StringVarP(&bodyFile, "body-file", "F", "", "read the description from a file, - for stdin")
	f.StringVarP(&base, "base", "B", "", "the branch it goes into")
	f.StringVarP(&head, "head", "H", "", "the branch it comes from")
	f.BoolVarP(&draft, "draft", "d", false, "open it as a draft")
	f.BoolVarP(&fill, "fill", "f", false, "take the title and description from the last commit")
	f.StringSliceVarP(&addLabels, "label", "l", nil, "add a label")
	return cmd
}

func (c *client) prChecks() *cobra.Command {
	var o output
	var watch, failFast, required bool
	var interval int
	cmd := &cobra.Command{Use: "checks [number|url|branch]", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		if err := o.check(); err != nil {
			return err
		}
		if required {
			return errors.New("which checks are required isn't something a session can read: leave --required out")
		}
		if interval < 1 {
			return errors.New("--interval is one second or more")
		}
		for {
			p, err := c.pull(ctx, args)
			if err != nil {
				return err
			}
			checks, err := c.checks(ctx, str(p, "head", "sha"))
			if err != nil {
				return err
			}
			if len(checks) == 0 {
				// As gh does. A push's checks take some seconds to be listed.
				return fmt.Errorf("no checks reported on the %q branch", str(p, "head", "ref"))
			}
			failed, pending := 0, 0
			for _, k := range checks {
				switch k.Bucket() {
				case "fail":
					failed++
				case "pending":
					pending++
				}
			}
			if watch && pending > 0 && !(failFast && failed > 0) {
				if err := c.Sleep(ctx, time.Duration(interval)*time.Second); err != nil {
					return err
				}
				continue
			}
			if err := c.showChecks(ctx, o, checks); err != nil || len(o.fields) > 0 {
				return err
			}
			// gh's own codes: 1 for a failed check, 8 for one still running.
			switch {
			case failed > 0:
				return &ExitError{Code: 1}
			case pending > 0:
				return &ExitError{Code: 8}
			}
			return nil
		}
	}}
	outputFlags(cmd, &o)
	cmd.Flags().BoolVar(&watch, "watch", false, "wait until they finish")
	cmd.Flags().BoolVar(&failFast, "fail-fast", false, "with --watch, stop at the first that fails")
	cmd.Flags().BoolVar(&required, "required", false, "only the required ones")
	cmd.Flags().IntVarP(&interval, "interval", "i", 10, "with --watch, seconds between looks")
	return cmd
}

func (c *client) showChecks(ctx context.Context, o output, checks []check) error {
	rows := make([]any, 0, len(checks))
	for _, k := range checks {
		if len(o.fields) == 0 {
			fmt.Fprintf(c.Stdout, "%s\t%s\t%s\n", k.Name, k.Bucket(), k.Link)
			continue
		}
		val := func(v any) func() (any, error) { return func() (any, error) { return v, nil } }
		row, err := pick(o.fields, map[string]func() (any, error){
			"name": val(k.Name), "bucket": val(k.Bucket()), "state": val(k.state()), "link": val(k.Link), "workflow": val(k.Workflow),
			"startedAt": val(k.StartedAt), "completedAt": val(k.CompletedAt), "description": val(""), "event": val(k.event),
		})
		if err != nil {
			return err
		}
		rows = append(rows, row)
	}
	if len(o.fields) == 0 {
		return nil
	}
	return c.print(ctx, o, rows)
}

func (c *client) prMerge() *cobra.Command {
	var merge, squash, rebase, deleteBranch, auto, admin bool
	var subject, body, bodyFile, match string
	cmd := &cobra.Command{Use: "merge [number|url|branch]", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		if auto {
			return errors.New("a session can't set auto-merge: wait with `gh pr checks --watch`, then merge without --auto")
		}
		if admin {
			return errors.New("a session can't merge past the repository's rules: leave --admin out")
		}
		method := ""
		for name, on := range map[string]bool{"merge": merge, "squash": squash, "rebase": rebase} {
			if on && method != "" {
				return errors.New("only one of --merge, --rebase, or --squash can be enabled")
			}
			if on {
				method = name
			}
		}
		if method == "" {
			return errors.New("--merge, --rebase, or --squash required when not running interactively")
		}
		said, err := c.text(body, bodyFile)
		if err != nil {
			return err
		}
		p, err := c.pull(ctx, args)
		if err != nil {
			return err
		}
		n, branch := num(p, "number"), str(p, "head", "ref")
		if prState(p) == "MERGED" {
			fmt.Fprintf(c.Stderr, "! Pull request #%d was already merged\n", n)
		} else {
			fields := map[string]any{"merge_method": method}
			if subject != "" {
				fields["commit_title"] = subject
			}
			if said != "" {
				fields["commit_message"] = said
			}
			if match != "" {
				fields["sha"] = match
			}
			path, err := c.at(ctx, "pulls/%d/merge", n)
			if err != nil {
				return err
			}
			if err := c.write(ctx, http.MethodPut, path, fields, nil); err != nil {
				return fmt.Errorf("pull request #%d was not merged: %w", n, err)
			}
			fmt.Fprintf(c.Stderr, "✓ Merged pull request #%d (%s)\n", n, str(p, "title"))
		}
		if !deleteBranch {
			return nil
		}
		path, err := c.at(ctx, "git/refs/heads/%s", branch)
		if err != nil {
			return err
		}
		var refused *apiError
		if err := c.write(ctx, http.MethodDelete, path, nil, nil); err != nil && !(errors.As(err, &refused) && refused.Status == http.StatusUnprocessableEntity) {
			return fmt.Errorf("the pull request is merged, but its branch was not deleted: %w", err)
		}
		// Gone already is what was asked for (GitHub answers 422).
		fmt.Fprintf(c.Stderr, "✓ Deleted remote branch %s\n", branch)
		if c.repoFlag == "" && !c.elsewhere {
			c.leaveBranch(ctx, branch, str(p, "base", "ref"))
		}
		return nil
	}}
	f := cmd.Flags()
	f.BoolVarP(&merge, "merge", "m", false, "with a merge commit")
	f.BoolVarP(&squash, "squash", "s", false, "as one commit")
	f.BoolVarP(&rebase, "rebase", "r", false, "commit by commit")
	f.BoolVarP(&deleteBranch, "delete-branch", "d", false, "delete the remote branch afterwards")
	f.StringVarP(&subject, "subject", "t", "", "the merge commit's subject")
	f.StringVarP(&body, "body", "b", "", "the merge commit's text")
	f.StringVarP(&bodyFile, "body-file", "F", "", "read that text from a file, - for stdin")
	f.StringVar(&match, "match-head-commit", "", "merge only if the branch is at this commit")
	f.BoolVar(&auto, "auto", false, "")
	f.BoolVar(&admin, "admin", false, "")
	_ = f.MarkHidden("auto")
	_ = f.MarkHidden("admin")
	return cmd
}

// leaveBranch deletes the merged branch here too, from the updated base when it
// is the one checked out. The merge stands whatever happens, so a step that
// fails is only said.
func (c *client) leaveBranch(ctx context.Context, branch, base string) {
	if _, err := c.Git(ctx, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err != nil {
		return
	}
	if current, _ := c.currentBranch(ctx); current == branch {
		if _, err := c.Git(ctx, "checkout", "--quiet", base); err != nil {
			fmt.Fprintf(c.Stderr, "! Still on %s, which is merged: %s could not be checked out\n", branch, base)
			return
		}
		if _, err := c.Git(ctx, "pull", "--quiet", "--ff-only", "origin", base); err != nil {
			fmt.Fprintf(c.Stderr, "! Switched to %s, but it could not be brought up to date\n", base)
		}
	}
	if _, err := c.Git(ctx, "branch", "--quiet", "-D", "--", branch); err != nil {
		fmt.Fprintf(c.Stderr, "! Local branch %s was not deleted\n", branch)
		return
	}
	fmt.Fprintf(c.Stderr, "✓ Deleted local branch %s\n", branch)
}

func (c *client) prCheckout() *cobra.Command {
	return &cobra.Command{Use: "checkout <number|url|branch>", Aliases: []string{"co"}, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		p, err := c.pull(ctx, args)
		if err != nil {
			return err
		}
		branch := str(p, "head", "ref")
		if from, to := str(p, "head", "repo", "full_name"), str(p, "base", "repo", "full_name"); from != to {
			return fmt.Errorf("pull request #%d comes from another repository, %s: this gh checks out branches of its own", num(p, "number"), from)
		}
		if branch == "" || strings.HasPrefix(branch, "-") {
			return fmt.Errorf("the branch %q can't be checked out", branch)
		}
		if _, err := c.Git(ctx, "fetch", "--quiet", "origin", "+refs/heads/"+branch+":refs/remotes/origin/"+branch); err != nil {
			return fmt.Errorf("fetching %s: %w", branch, err)
		}
		if _, err := c.Git(ctx, "checkout", "--quiet", branch); err != nil {
			return fmt.Errorf("checking out %s: %w", branch, err)
		}
		if _, err := c.Git(ctx, "merge", "--quiet", "--ff-only", "refs/remotes/origin/"+branch); err != nil {
			return fmt.Errorf("on %s, but it could not be brought up to date: %w", branch, err)
		}
		fmt.Fprintf(c.Stderr, "✓ On branch %s\n", branch)
		return nil
	}}
}

func (c *client) prComment() *cobra.Command {
	var body, bodyFile string
	cmd := &cobra.Command{Use: "comment [number|url|branch]", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		said, err := c.text(body, bodyFile)
		if err != nil {
			return err
		}
		if strings.TrimSpace(said) == "" {
			return errors.New("flags required when not running interactively: --body or --body-file")
		}
		p, err := c.pull(ctx, args)
		if err != nil {
			return err
		}
		path, err := c.at(ctx, "issues/%d/comments", num(p, "number"))
		if err != nil {
			return err
		}
		var made map[string]any
		if err := c.write(ctx, http.MethodPost, path, map[string]any{"body": said}, &made); err != nil {
			return err
		}
		fmt.Fprintln(c.Stdout, str(made, "html_url"))
		return nil
	}}
	cmd.Flags().StringVarP(&body, "body", "b", "", "what it says")
	cmd.Flags().StringVarP(&bodyFile, "body-file", "F", "", "read it from a file, - for stdin")
	return cmd
}

func (c *client) prEdit() *cobra.Command {
	var title, body, bodyFile, base string
	var addLabels []string
	cmd := &cobra.Command{Use: "edit [number|url|branch]", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		fields := map[string]any{}
		if cmd.Flags().Changed("title") {
			fields["title"] = title
		}
		if cmd.Flags().Changed("base") {
			fields["base"] = base
		}
		if cmd.Flags().Changed("body") || cmd.Flags().Changed("body-file") {
			said, err := c.text(body, bodyFile)
			if err != nil {
				return err
			}
			fields["body"] = said
		}
		if len(fields) == 0 && len(addLabels) == 0 {
			return errors.New("nothing to change: give --title, --body, --body-file, --base or --add-label")
		}
		p, err := c.pull(ctx, args)
		if err != nil {
			return err
		}
		n := num(p, "number")
		if len(fields) > 0 {
			path, err := c.at(ctx, "pulls/%d", n)
			if err != nil {
				return err
			}
			if err := c.write(ctx, http.MethodPatch, path, fields, nil); err != nil {
				return err
			}
		}
		if len(addLabels) > 0 {
			path, err := c.at(ctx, "issues/%d/labels", n)
			if err != nil {
				return err
			}
			if err := c.write(ctx, http.MethodPost, path, map[string]any{"labels": addLabels}, nil); err != nil {
				return err
			}
		}
		fmt.Fprintln(c.Stdout, str(p, "html_url"))
		return nil
	}}
	f := cmd.Flags()
	f.StringVarP(&title, "title", "t", "", "its new title")
	f.StringVarP(&body, "body", "b", "", "its new description")
	f.StringVarP(&bodyFile, "body-file", "F", "", "read the description from a file, - for stdin")
	f.StringVarP(&base, "base", "B", "", "the branch it goes into")
	f.StringSliceVar(&addLabels, "add-label", nil, "add a label")
	return cmd
}

func (c *client) prSetState(use, state string) *cobra.Command {
	return &cobra.Command{Use: use + " <number|url|branch>", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		p, err := c.pull(cmd.Context(), args)
		if err != nil {
			return err
		}
		path, err := c.at(cmd.Context(), "pulls/%d", num(p, "number"))
		if err != nil {
			return err
		}
		if err := c.write(cmd.Context(), http.MethodPatch, path, map[string]any{"state": state}, nil); err != nil {
			return err
		}
		fmt.Fprintf(c.Stderr, "✓ Pull request #%d is %s\n", num(p, "number"), state)
		return nil
	}}
}

func (c *client) prDiff() *cobra.Command {
	var names bool
	cmd := &cobra.Command{Use: "diff [number|url|branch]", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		p, err := c.pull(ctx, args)
		if err != nil {
			return err
		}
		path, err := c.at(ctx, "pulls/%d", num(p, "number"))
		if err != nil {
			return err
		}
		if names {
			files, err := c.all(ctx, path+"/files", "", 3000)
			for _, f := range files {
				fmt.Fprintln(c.Stdout, str(f, "filename"))
			}
			return err
		}
		raw, _, err := c.send(ctx, http.MethodGet, path, map[string]string{"Accept": "application/vnd.github.diff"}, nil)
		if err != nil {
			return err
		}
		_, err = c.Stdout.Write(raw)
		return err
	}}
	cmd.Flags().BoolVar(&names, "name-only", false, "only the names of the files")
	return cmd
}

// segment is one part of a path.
func segment(s string) string { return url.PathEscape(s) }
