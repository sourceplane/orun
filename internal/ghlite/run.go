package ghlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func (c *client) runCommand() *cobra.Command {
	run := group("run", "Read workflow runs, and start one again")
	run.AddCommand(c.runList(), c.runView(), c.runRerun(), c.runWatch(),
		unavailable("cancel", "a session can't cancel a workflow run"),
		unavailable("delete", "a session can't delete a workflow run"))
	return run
}

func runFields(r map[string]any) map[string]func() (any, error) {
	val := func(v any) func() (any, error) { return func() (any, error) { return v, nil } }
	return map[string]func() (any, error){
		"databaseId": val(num(r, "id")), "number": val(num(r, "run_number")), "attempt": val(num(r, "run_attempt")),
		"name": val(str(r, "name")), "workflowName": val(str(r, "name")), "workflowDatabaseId": val(num(r, "workflow_id")), "displayTitle": val(str(r, "display_title")),
		"status": val(str(r, "status")), "conclusion": val(str(r, "conclusion")), "event": val(str(r, "event")),
		"headBranch": val(str(r, "head_branch")), "headSha": val(str(r, "head_sha")), "url": val(str(r, "html_url")),
		"createdAt": val(r["created_at"]), "updatedAt": val(r["updated_at"]), "startedAt": val(r["run_started_at"]),
	}
}

func (c *client) runList() *cobra.Command {
	var o output
	var branch, workflow, status, event, commit string
	var limit int
	cmd := &cobra.Command{Use: "list", Aliases: []string{"ls"}, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		ctx := cmd.Context()
		if err := o.check(); err != nil {
			return err
		}
		where := "actions/runs"
		if workflow != "" {
			id, err := c.workflow(ctx, workflow)
			if err != nil {
				return err
			}
			where = "actions/workflows/" + segment(id) + "/runs"
		}
		path, err := c.at(ctx, "%s", where)
		if err != nil {
			return err
		}
		runs, err := c.all(ctx, path+query("branch", branch, "status", status, "event", event, "head_sha", commit), "workflow_runs", limit)
		if err != nil {
			return err
		}
		rows := make([]any, 0, len(runs))
		for _, r := range runs {
			if len(o.fields) == 0 {
				fmt.Fprintf(c.Stdout, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\n", str(r, "status"), str(r, "conclusion"), str(r, "display_title"), str(r, "name"), str(r, "head_branch"), str(r, "event"), num(r, "id"), str(r, "created_at"))
				continue
			}
			v, err := pick(o.fields, runFields(r))
			if err != nil {
				return err
			}
			rows = append(rows, v)
		}
		if len(o.fields) == 0 {
			return nil
		}
		return c.print(ctx, o, rows)
	}}
	outputFlags(cmd, &o)
	f := cmd.Flags()
	f.StringVarP(&branch, "branch", "b", "", "of this branch")
	f.StringVarP(&workflow, "workflow", "w", "", "of this workflow: its name, file or id")
	f.StringVarP(&status, "status", "s", "", "with this status or conclusion")
	f.StringVarP(&event, "event", "e", "", "started by this event")
	f.StringVarP(&commit, "commit", "c", "", "of this commit")
	f.IntVarP(&limit, "limit", "L", 20, "how many at most")
	return cmd
}

// workflow is what names a workflow in a path: its file or id as given, or the
// id of the one with that name.
func (c *client) workflow(ctx context.Context, named string) (string, error) {
	if _, err := strconv.Atoi(named); err == nil || strings.HasSuffix(named, ".yml") || strings.HasSuffix(named, ".yaml") {
		return named[strings.LastIndex(named, "/")+1:], nil
	}
	path, err := c.at(ctx, "actions/workflows")
	if err != nil {
		return "", err
	}
	list, err := c.all(ctx, path, "workflows", 500)
	if err != nil {
		return "", err
	}
	for _, w := range list {
		if strings.EqualFold(str(w, "name"), named) {
			return strconv.FormatInt(num(w, "id"), 10), nil
		}
	}
	return "", fmt.Errorf("could not find any workflows named %s", named)
}

func (c *client) run(ctx context.Context, id string) (map[string]any, error) {
	if _, err := strconv.ParseInt(id, 10, 64); err != nil {
		return nil, fmt.Errorf("a run is named by its id, a number: see `gh run list`, got %q", id)
	}
	path, err := c.at(ctx, "actions/runs/%s", id)
	if err != nil {
		return nil, err
	}
	var r map[string]any
	err = c.get(ctx, path, &r)
	return r, err
}

func (c *client) jobs(ctx context.Context, run string) ([]map[string]any, error) {
	path, err := c.at(ctx, "actions/runs/%s/jobs?filter=latest", run)
	if err != nil {
		return nil, err
	}
	return c.all(ctx, path, "jobs", 1000)
}

func jobFailed(j map[string]any) bool {
	switch str(j, "conclusion") {
	case "failure", "timed_out", "startup_failure":
		return true
	}
	return false
}

func (c *client) runView() *cobra.Command {
	var o output
	var job string
	var log, logFailed, exit, verbose bool
	cmd := &cobra.Command{Use: "view [run-id]", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		if err := o.check(); err != nil {
			return err
		}
		if job != "" && len(o.fields) == 0 {
			if _, err := strconv.ParseInt(job, 10, 64); err != nil {
				return fmt.Errorf("a job is named by its id, a number, got %q", job)
			}
			path, err := c.at(ctx, "actions/jobs/%s", job)
			if err != nil {
				return err
			}
			var j map[string]any
			if err := c.get(ctx, path, &j); err != nil {
				return err
			}
			if log || logFailed {
				return c.jobLog(ctx, j)
			}
			c.showJob(j)
			return nil
		}
		if len(args) == 0 {
			return errors.New("run or job ID required when not running interactively")
		}
		r, err := c.run(ctx, args[0])
		if err != nil {
			return err
		}
		if len(o.fields) > 0 {
			known := runFields(r)
			known["jobs"] = func() (any, error) {
				jobs, err := c.jobs(ctx, args[0])
				out := make([]any, 0, len(jobs))
				for _, j := range jobs {
					out = append(out, map[string]any{"databaseId": num(j, "id"), "name": str(j, "name"), "status": str(j, "status"), "conclusion": str(j, "conclusion"), "url": str(j, "html_url"), "startedAt": j["started_at"], "completedAt": j["completed_at"], "steps": j["steps"]})
				}
				return out, err
			}
			v, err := pick(o.fields, known)
			if err != nil {
				return err
			}
			return c.print(ctx, o, v)
		}
		jobs, err := c.jobs(ctx, args[0])
		if err != nil {
			return err
		}
		if log || logFailed {
			shown := 0
			for _, j := range jobs {
				if logFailed && !jobFailed(j) {
					continue
				}
				shown++
				if err := c.jobLog(ctx, j); err != nil {
					// The others' logs are still worth reading.
					fmt.Fprintf(c.Stderr, "%s: no log: %v\n", str(j, "name"), err)
				}
			}
			if shown == 0 {
				fmt.Fprintln(c.Stderr, "no job of this run has failed")
			}
		} else {
			fmt.Fprintf(c.Stdout, "%s · %s · %s %s\n%s\n\nJOBS\n", str(r, "display_title"), str(r, "head_branch"), str(r, "status"), str(r, "conclusion"), str(r, "html_url"))
			for _, j := range jobs {
				c.showJob(j)
			}
		}
		if exit && str(r, "conclusion") != "success" && str(r, "status") == "completed" {
			return &ExitError{Code: 1}
		}
		return nil
	}}
	outputFlags(cmd, &o)
	f := cmd.Flags()
	f.StringVarP(&job, "job", "j", "", "one job, by its id")
	f.BoolVar(&log, "log", false, "print the whole log")
	f.BoolVar(&logFailed, "log-failed", false, "print the logs of the jobs that failed")
	f.BoolVar(&exit, "exit-status", false, "exit with 1 when the run failed")
	f.BoolVarP(&verbose, "verbose", "v", false, "show the steps (always on here)")
	return cmd
}

func (c *client) showJob(j map[string]any) {
	fmt.Fprintf(c.Stdout, "%s\t%s %s\t(ID %d)\n", str(j, "name"), str(j, "status"), str(j, "conclusion"), num(j, "id"))
	steps, _ := j["steps"].([]any)
	for _, s := range steps {
		if k := str(s, "conclusion"); k != "success" && k != "skipped" {
			fmt.Fprintf(c.Stdout, "  %s\t%s %s\n", str(s, "name"), str(s, "status"), k)
		}
	}
}

// jobLog prints a job's log, each line under the job's name as gh does. A
// failed job's is whole: GitHub serves it by the job, not by the step.
func (c *client) jobLog(ctx context.Context, j map[string]any) error {
	path, err := c.at(ctx, "actions/jobs/%d/logs", num(j, "id"))
	if err != nil {
		return err
	}
	raw, _, err := c.send(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		fmt.Fprintf(c.Stdout, "%s\t%s\n", str(j, "name"), strings.TrimRight(line, "\r"))
	}
	return nil
}

func (c *client) runRerun() *cobra.Command {
	var failed bool
	cmd := &cobra.Command{Use: "rerun <run-id>", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		if _, err := strconv.ParseInt(args[0], 10, 64); err != nil {
			return fmt.Errorf("a run is named by its id, a number, got %q", args[0])
		}
		which := "rerun"
		if failed {
			which = "rerun-failed-jobs"
		}
		path, err := c.at(ctx, "actions/runs/%s/%s", args[0], which)
		if err != nil {
			return err
		}
		if err := c.write(ctx, http.MethodPost, path, nil, nil); err != nil {
			return err
		}
		fmt.Fprintf(c.Stderr, "✓ Requested rerun of run %s\n", args[0])
		return nil
	}}
	cmd.Flags().BoolVar(&failed, "failed", false, "only the jobs that failed")
	return cmd
}

func (c *client) runWatch() *cobra.Command {
	var exit bool
	var interval int
	cmd := &cobra.Command{Use: "watch <run-id>", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		if interval < 1 {
			return errors.New("--interval is one second or more")
		}
		for {
			r, err := c.run(ctx, args[0])
			if err != nil {
				return err
			}
			if str(r, "status") == "completed" {
				fmt.Fprintf(c.Stdout, "Run %s (%s) completed with '%s'\n", str(r, "name"), args[0], str(r, "conclusion"))
				if exit && str(r, "conclusion") != "success" {
					return &ExitError{Code: 1}
				}
				return nil
			}
			if err := c.Sleep(ctx, time.Duration(interval)*time.Second); err != nil {
				return err
			}
		}
	}}
	cmd.Flags().BoolVar(&exit, "exit-status", false, "exit with 1 when the run failed")
	cmd.Flags().IntVarP(&interval, "interval", "i", 10, "seconds between looks")
	return cmd
}

func (c *client) repoCommand() *cobra.Command {
	repo := group("repo", "Read a repository")
	var o output
	view := &cobra.Command{Use: "view [owner/name]", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		if err := o.check(); err != nil {
			return err
		}
		if len(args) > 0 {
			c.repo, c.repoFlag = "", args[0]
		}
		name, err := c.repository(ctx)
		if err != nil {
			return err
		}
		var r map[string]any
		if err := c.get(ctx, "repos/"+name, &r); err != nil {
			return err
		}
		if len(o.fields) == 0 {
			fmt.Fprintf(c.Stdout, "name:\t%s\ndescription:\t%s\ndefault branch:\t%s\nurl:\t%s\n", str(r, "full_name"), str(r, "description"), str(r, "default_branch"), str(r, "html_url"))
			return nil
		}
		val := func(v any) func() (any, error) { return func() (any, error) { return v, nil } }
		v, err := pick(o.fields, map[string]func() (any, error){
			"name": val(str(r, "name")), "nameWithOwner": val(str(r, "full_name")), "owner": val(login(r, "owner")), "description": val(str(r, "description")),
			"url": val(str(r, "html_url")), "sshUrl": val(str(r, "ssh_url")), "visibility": val(strings.ToUpper(str(r, "visibility"))), "isPrivate": val(dig(r, "private") == true),
			"isArchived": val(dig(r, "archived") == true), "isFork": val(dig(r, "fork") == true),
			"defaultBranchRef": val(map[string]any{"name": str(r, "default_branch")}), "createdAt": val(r["created_at"]), "pushedAt": val(r["pushed_at"]),
		})
		if err != nil {
			return err
		}
		return c.print(ctx, o, v)
	}}
	outputFlags(view, &o)
	clone := &cobra.Command{Use: "clone <owner/name> [directory]", Args: cobra.RangeArgs(1, 2), RunE: func(cmd *cobra.Command, args []string) error {
		c.repo, c.repoFlag = "", args[0]
		name, err := c.repository(cmd.Context())
		if err != nil {
			return err
		}
		_, err = c.Git(cmd.Context(), append([]string{"clone", "https://github.com/" + name + ".git"}, args[1:]...)...)
		return err
	}}
	repo.AddCommand(view, clone,
		unavailable("create", "a session can't create a repository"),
		unavailable("delete", "a session can't delete a repository"),
		unavailable("edit", "a session can't change a repository's settings"))
	return repo
}

func (c *client) authCommand() *cobra.Command {
	auth := group("auth", "How this session is signed in")
	auth.AddCommand(
		&cobra.Command{Use: "status", RunE: func(cmd *cobra.Command, _ []string) error {
			fmt.Fprintln(c.Stdout, "github.com\n  ✓ Signed in through this session. It holds no token: git and gh work without one.")
			return nil
		}},
		unavailable("token", "this session holds no GitHub token: git and gh work without one"),
		unavailable("login", "this session is signed in already, and holds no GitHub token"),
		unavailable("setup-git", "git already works in this session"))
	return auth
}

// apiCommand is `gh api`, over REST.
func (c *client) apiCommand() *cobra.Command {
	var method, jq, input string
	var raw, typed, headers []string
	var paginate, silent bool
	cmd := &cobra.Command{Use: "api <endpoint>", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		path := args[0]
		if strings.Trim(path, "/") == "graphql" {
			return errors.New("GitHub's GraphQL API isn't available in a session: use a REST address")
		}
		if strings.Contains(path, "{owner}") || strings.Contains(path, "{repo}") || strings.Contains(path, ":owner") || strings.Contains(path, ":repo") {
			repo, err := c.repository(ctx)
			if err != nil {
				return err
			}
			owner, name, _ := strings.Cut(repo, "/")
			path = strings.NewReplacer("{owner}", owner, "{repo}", name, ":owner", owner, ":repo", name).Replace(path)
		}
		if strings.Contains(path, "{branch}") {
			branch, err := c.currentBranch(ctx)
			if err != nil {
				return err
			}
			path = strings.ReplaceAll(path, "{branch}", branch)
		}
		fields := map[string]any{}
		for _, kv := range raw {
			if err := setField(fields, kv, func(v string) (any, error) { return v, nil }); err != nil {
				return err
			}
		}
		for _, kv := range typed {
			if err := setField(fields, kv, c.typedValue); err != nil {
				return err
			}
		}
		if method == "" {
			method = http.MethodGet
			if len(fields) > 0 || input != "" {
				method = http.MethodPost
			}
		}
		method = strings.ToUpper(method)
		var body []byte
		if input != "" {
			said, err := c.text("", input)
			if err != nil {
				return err
			}
			body = []byte(said)
		} else if len(fields) > 0 && method != http.MethodGet {
			b, err := jsonBytes(fields)
			if err != nil {
				return err
			}
			body = b
		}
		if method == http.MethodGet && len(fields) > 0 {
			pairs := []string{}
			for _, k := range sortedKeys(fields) {
				pairs = append(pairs, k, fmt.Sprint(fields[k]))
			}
			q := query(pairs...)
			if strings.Contains(path, "?") {
				q = "&" + strings.TrimPrefix(q, "?")
			}
			path += q
		}
		sent := map[string]string{}
		for _, h := range headers {
			k, v, ok := strings.Cut(h, ":")
			if !ok {
				return fmt.Errorf("header %q requires a value separated by ':'", h)
			}
			if strings.EqualFold(strings.TrimSpace(k), "authorization") {
				return errors.New("a session's calls carry its own access: leave the Authorization header out")
			}
			sent[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
		if paginate && method != http.MethodGet {
			return errors.New("the `--paginate` option is not supported for non-GET requests")
		}
		if paginate && !strings.Contains(path, "per_page=") {
			sep := "?"
			if strings.Contains(path, "?") {
				sep = "&"
			}
			path += sep + "per_page=100"
		}
		// Pages that are lists are printed as one list, as gh does. Through jq
		// each is filtered by itself, also as gh does.
		var joined []json.RawMessage
		lists := paginate && jq == ""
		for path != "" {
			got, head, err := c.send(ctx, method, path, sent, body)
			if err != nil {
				var refused *apiError
				if errors.As(err, &refused) && !silent && len(got) > 0 {
					fmt.Fprintln(c.Stdout, strings.TrimRight(string(got), "\n"))
				}
				return err
			}
			var page []json.RawMessage
			if lists && json.Unmarshal(got, &page) == nil {
				joined = append(joined, page...)
			} else if !silent && len(got) > 0 {
				lists = false
				if err := c.printRaw(ctx, jq, got); err != nil {
					return err
				}
			}
			path = ""
			if paginate {
				path = nextPage(head)
			}
		}
		if lists && !silent {
			if joined == nil {
				joined = []json.RawMessage{}
			}
			return c.print(ctx, output{}, joined)
		}
		return nil
	}}
	f := cmd.Flags()
	f.StringVarP(&method, "method", "X", "", "the HTTP method")
	f.StringArrayVarP(&raw, "raw-field", "f", nil, "a text field, key=value")
	f.StringArrayVarP(&typed, "field", "F", nil, "a typed field, key=value")
	f.StringArrayVarP(&headers, "header", "H", nil, "a request header, key:value")
	f.StringVar(&input, "input", "", "the file to send as the body, - for stdin")
	f.StringVarP(&jq, "jq", "q", "", "filter the answer with a jq expression")
	f.BoolVar(&paginate, "paginate", false, "read every page")
	f.BoolVar(&silent, "silent", false, "don't print the answer")
	return cmd
}

// setField is gh's key syntax: a, a[b], a[].
func setField(into map[string]any, kv string, read func(string) (any, error)) error {
	key, value, ok := strings.Cut(kv, "=")
	if !ok || key == "" {
		return fmt.Errorf("field %q requires a value separated by an '=' sign", kv)
	}
	v, err := read(value)
	if err != nil {
		return err
	}
	name, rest, nested := strings.Cut(key, "[")
	if !nested {
		into[key] = v
		return nil
	}
	inner := strings.TrimSuffix(rest, "]")
	if strings.ContainsAny(inner, "[]") || !strings.HasSuffix(rest, "]") {
		return fmt.Errorf("field %q goes deeper than this gh reads: send the body with --input", key)
	}
	if inner == "" {
		list, _ := into[name].([]any)
		into[name] = append(list, v)
		return nil
	}
	m, _ := into[name].(map[string]any)
	if m == nil {
		m = map[string]any{}
		into[name] = m
	}
	m[inner] = v
	return nil
}

func (c *client) typedValue(v string) (any, error) {
	switch v {
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "null":
		return nil, nil
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return n, nil
	}
	if file, ok := strings.CutPrefix(v, "@"); ok {
		if file == "-" {
			return c.text("", "-")
		}
		b, err := os.ReadFile(file)
		return string(b), err
	}
	return v, nil
}
