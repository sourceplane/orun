// Package ghlite is the part of the `gh` command that a coding session uses,
// over GitHub's REST API alone.
//
// In a sandbox that holds no GitHub token, the API is reached through the
// platform's gateway (internal/githubapi). The real gh can't go there: it asks
// GraphQL for most of what it does, and one GraphQL address carries every
// operation, so the gateway refuses it. The commands, their flags, their
// `--json` fields and their exit codes follow gh's, because agents know those.
package ghlite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/sourceplane/orun/internal/githubapi"
	"github.com/sourceplane/orun/internal/githubretry"
)

// Deps is what a command reaches outside itself.
type Deps struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	Getenv func(string) string
	// Token opens the API.
	Token func(ctx context.Context) string
	// Git runs git here and answers its trimmed output.
	Git   func(ctx context.Context, args ...string) (string, error)
	HTTP  *http.Client
	Sleep func(ctx context.Context, d time.Duration) error
}

// ExitError ends the command with a code of its own, its words already said.
type ExitError struct{ Code int }

func (e *ExitError) Error() string { return fmt.Sprintf("exit status %d", e.Code) }

// apiError is GitHub's refusal, or the gateway's, in its own words.
type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status) }

type client struct {
	Deps
	repoFlag  string
	elsewhere bool   // the pull request was named by its address
	repo      string // owner/name, once asked for
}

const maxBody = 64 << 20

// send performs one call. path is under the API's address, or a whole address
// under it (a next page).
func (c *client) send(ctx context.Context, method, path string, headers map[string]string, body []byte) ([]byte, http.Header, error) {
	base := githubapi.Base()
	// An address from GitHub's own answers names GitHub, not the gateway.
	path = strings.TrimPrefix(path, githubapi.DefaultBase+"/")
	target := path
	if strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://") {
		if !strings.HasPrefix(path, base+"/") {
			return nil, nil, fmt.Errorf("%s isn't under GitHub's API", path)
		}
	} else {
		target = base + "/" + strings.TrimLeft(path, "/")
	}
	var out []byte
	var head http.Header
	_, err := githubretry.Do(ctx, method, func() (int, error) {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, reader)
		if err != nil {
			return http.StatusBadRequest, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "orun")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		if token := c.Token(ctx); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		hc := c.HTTP
		if hc == nil {
			hc = &http.Client{Timeout: 60 * time.Second}
		}
		resp, err := hc.Do(req)
		if err != nil {
			return 0, err
		}
		defer func() { _ = resp.Body.Close() }()
		out, err = io.ReadAll(io.LimitReader(resp.Body, maxBody))
		if err != nil {
			return 0, err
		}
		head = resp.Header
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return resp.StatusCode, &apiError{Status: resp.StatusCode, Message: refusal(out, resp.StatusCode)}
		}
		return resp.StatusCode, nil
	})
	return out, head, err
}

// refusal is what GitHub says went wrong, the fields of a 422 included.
func refusal(body []byte, status int) string {
	var e struct {
		Message string            `json:"message"`
		Errors  []json.RawMessage `json:"errors"`
	}
	if json.Unmarshal(body, &e) != nil || e.Message == "" {
		return http.StatusText(status)
	}
	said := []string{e.Message}
	for _, raw := range e.Errors {
		var one struct {
			Message string `json:"message"`
			Field   string `json:"field"`
			Code    string `json:"code"`
		}
		var text string
		switch {
		case json.Unmarshal(raw, &one) == nil && one.Message != "":
			said = append(said, one.Message)
		case one.Field != "":
			said = append(said, one.Field+" "+one.Code)
		case json.Unmarshal(raw, &text) == nil && text != "":
			said = append(said, text)
		}
	}
	return strings.Join(said, ": ")
}

func (c *client) get(ctx context.Context, path string, into any) error {
	raw, _, err := c.send(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}

func (c *client) write(ctx context.Context, method, path string, fields map[string]any, into any) error {
	var body []byte
	if fields != nil {
		b, err := json.Marshal(fields)
		if err != nil {
			return err
		}
		body = b
	}
	raw, _, err := c.send(ctx, method, path, nil, body)
	if err != nil || into == nil || len(raw) == 0 {
		return err
	}
	return json.Unmarshal(raw, into)
}

// all reads up to limit items, page by page. field is where a page keeps them,
// "" when the page is the list.
func (c *client) all(ctx context.Context, path, field string, limit int) ([]map[string]any, error) {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	next := fmt.Sprintf("%s%sper_page=%d", path, sep, min(max(limit, 1), 100))
	var out []map[string]any
	for next != "" && len(out) < limit {
		raw, head, err := c.send(ctx, http.MethodGet, next, nil, nil)
		if err != nil {
			return nil, err
		}
		page := raw
		if field != "" {
			var wrapped map[string]json.RawMessage
			if err := json.Unmarshal(raw, &wrapped); err != nil {
				return nil, err
			}
			page = wrapped[field]
		}
		var items []map[string]any
		if err := json.Unmarshal(page, &items); err != nil {
			return nil, err
		}
		out = append(out, items...)
		next = nextPage(head)
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

var nextRe = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

func nextPage(head http.Header) string {
	if m := nextRe.FindStringSubmatch(head.Get("Link")); m != nil {
		return m[1]
	}
	return ""
}

var (
	remoteRe = regexp.MustCompile(`github\.com[:/]+([^/\s]+/[^/\s]+?)(?:\.git)?/?$`)
	nameRe   = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)
)

// repository is owner/name: the flag, GH_REPO, origin, then the session's own.
func (c *client) repository(ctx context.Context) (string, error) {
	if c.repo != "" {
		return c.repo, nil
	}
	named := c.repoFlag
	if named == "" {
		named = c.Getenv("GH_REPO")
	}
	if named != "" {
		named = strings.TrimSuffix(named, ".git")
		for _, p := range []string{"https://github.com/", "git@github.com:", "github.com/"} {
			named = strings.TrimPrefix(named, p)
		}
		if !nameRe.MatchString(named) {
			return "", fmt.Errorf("expected the repository as OWNER/REPO, got %q", named)
		}
		c.repo = named
		return named, nil
	}
	if origin, err := c.Git(ctx, githubapi.OriginURLArgs()...); err == nil {
		if m := remoteRe.FindStringSubmatch(origin); m != nil {
			c.repo = m[1]
			return m[1], nil
		}
	}
	if own := strings.TrimSpace(c.Getenv("ORUN_REPO_FULL_NAME")); nameRe.MatchString(own) {
		c.repo = own
		return own, nil
	}
	return "", errors.New("no GitHub repository here: run this inside one, or name it with -R OWNER/REPO")
}

// at is a path in the repository.
func (c *client) at(ctx context.Context, format string, args ...any) (string, error) {
	repo, err := c.repository(ctx)
	if err != nil {
		return "", err
	}
	return "repos/" + repo + "/" + fmt.Sprintf(format, args...), nil
}

func (c *client) currentBranch(ctx context.Context) (string, error) {
	branch, err := c.Git(ctx, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil || branch == "" || branch == "HEAD" {
		return "", errors.New("not on a branch")
	}
	return branch, nil
}

// output is gh's --json and --jq.
type output struct {
	fields []string
	jq     string
}

// print writes v, narrowed to the fields asked for, through jq when an
// expression was given.
func (c *client) print(ctx context.Context, o output, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.printRaw(ctx, o.jq, raw)
}

func (c *client) printRaw(ctx context.Context, jq string, raw []byte) error {
	if jq == "" {
		_, err := fmt.Fprintln(c.Stdout, strings.TrimRight(string(raw), "\n"))
		return err
	}
	bin, err := exec.LookPath("jq")
	if err != nil {
		return errors.New("--jq needs the jq command, which isn't installed here: read the output of --json another way")
	}
	// As gh prints it: a line for each value, text bare, null empty. It starts
	// with a bracket, so an expression that starts with a dash is no option.
	cmd := exec.CommandContext(ctx, bin, "-rc", "(("+jq+"\n) | if . == null then \"\" else . end)")
	cmd.Stdin = bytes.NewReader(raw)
	cmd.Stdout = c.Stdout
	cmd.Stderr = c.Stderr
	return cmd.Run()
}

// pick is one item narrowed to the fields asked for. Each field is made only
// when it is asked for, since some cost a call.
func pick(fields []string, known map[string]func() (any, error)) (map[string]any, error) {
	out := make(map[string]any, len(fields))
	for _, f := range fields {
		make, ok := known[f]
		if !ok {
			return nil, unknownField(f, known)
		}
		v, err := make()
		if err != nil {
			return nil, err
		}
		out[f] = v
	}
	return out, nil
}

func unknownField[T any](f string, known map[string]T) error {
	return fmt.Errorf("unknown JSON field: %q\nAvailable fields:\n  %s", f, strings.Join(sortedKeys(known), "\n  "))
}

func query(pairs ...string) string {
	q := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			q.Set(pairs[i], pairs[i+1])
		}
	}
	if len(q) == 0 {
		return ""
	}
	return "?" + q.Encode()
}

// Reading a decoded answer.

func str(v any, path ...string) string {
	s, _ := dig(v, path...).(string)
	return s
}

func num(v any, path ...string) int64 {
	f, _ := dig(v, path...).(float64)
	return int64(f)
}

func dig(v any, path ...string) any {
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}
