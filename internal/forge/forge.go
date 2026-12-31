// Package forge is the small GitHub surface the bootstrap actions need beyond
// the provenance pen: does this repository exist, and is this workflow run
// finished (orun-bootstrap-engine BE-O5c).
//
// It is deliberately NOT in internal/provenance. That package is the pen — the
// gesture that binds a PR to a task — and creating a repository or watching a
// convergence is neither. Keeping them apart means the pen's surface stays a
// statement about provenance rather than a drawer of GitHub calls.
package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/sourceplane/orun/internal/githubapi"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/sourceplane/orun/internal/githubretry"
)

// Client talks to the GitHub API.
type Client struct {
	// Token is the credential. Empty is refused rather than attempted
	// anonymously: every call here either creates something or reads a private
	// repository, and an anonymous 404 is indistinguishable from "absent".
	Token string
	// TokenFn, when set, supplies the credential for EACH request, and Token is
	// the fallback. A build's convergence watch can outlive a minted token by
	// an hour; asking per request is what keeps it authenticated.
	TokenFn func() string
	// APIBase overrides https://api.github.com (tests).
	APIBase string
	HTTP    *http.Client
}

// do performs one API call; a READ that fails in transit or on a 429/5xx is
// asked again (githubretry).
func (c *Client) do(ctx context.Context, method, path string, body []byte, out any) (int, error) {
	return githubretry.Do(ctx, method, func() (int, error) { return c.once(ctx, method, path, body, out) })
}

func (c *Client) once(ctx context.Context, method, path string, body []byte, out any) (int, error) {
	base := c.APIBase
	if base == "" {
		base = githubapi.Base()
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, reader)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token())
	req.Header.Set("Accept", "application/vnd.github+json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decoding %s: %w", path, err)
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var ghErr struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &ghErr)
		detail := ghErr.Message
		if detail == "" {
			detail = strings.TrimSpace(string(raw))
			if len(detail) > 200 {
				detail = detail[:200] + "…"
			}
		}
		return resp.StatusCode, fmt.Errorf("GitHub answered %d for %s: %s", resp.StatusCode, path, detail)
	}
	return resp.StatusCode, nil
}

// RepoResult reports what EnsureRepo did.
type RepoResult struct {
	FullName string
	CloneURL string
	Created  bool
}

// EnsureRepo finds or creates a repository under an owner.
//
// Find-or-create, for the same reason every other bootstrap write is: phase 01
// is re-run like any other phase, and the second run must find the repository
// the first one made rather than fail on a name collision.
//
// An organization and a user take DIFFERENT endpoints, and the difference is
// not cosmetic: GitHub reads the owner of `POST /user/repos` off the token's
// own identity, so creating in a personal account works only for that account's
// own token. Which endpoint applies is asked of GitHub (createPath); inOrg is
// only the fallback for when GitHub cannot say.
func (c *Client) EnsureRepo(ctx context.Context, owner, name string, private bool, inOrg bool) (*RepoResult, error) {
	if c.token() == "" {
		return nil, fmt.Errorf("forge: a GitHub credential is required (GITHUB_TOKEN / GH_TOKEN)")
	}
	if owner == "" || name == "" {
		return nil, fmt.Errorf("forge: owner and name are required")
	}
	var existing struct {
		FullName string `json:"full_name"`
		CloneURL string `json:"clone_url"`
	}
	status, err := c.do(ctx, http.MethodGet, "/repos/"+owner+"/"+name, nil, &existing)
	if err == nil {
		return &RepoResult{FullName: existing.FullName, CloneURL: existing.CloneURL, Created: false}, nil
	}
	if status != http.StatusNotFound {
		return nil, err
	}

	path, err := c.createPath(ctx, owner, name, private, inOrg)
	if err != nil {
		return nil, err
	}
	payload, _ := json.Marshal(map[string]any{"name": name, "private": private})
	var created struct {
		FullName string `json:"full_name"`
		CloneURL string `json:"clone_url"`
	}
	if _, err := c.do(ctx, http.MethodPost, path, payload, &created); err != nil {
		return nil, err
	}
	return &RepoResult{FullName: created.FullName, CloneURL: created.CloneURL, Created: true}, nil
}

// createPath answers which endpoint creates a repository under owner.
//
// The owner's kind is read off GitHub rather than trusted from the caller: a
// blueprint names its owner as one input (`githuborg`) whether that is an
// organization or someone's personal account, and `POST /orgs/{user}/repos`
// answers a bare 404 that reads like a typo. A personal account takes
// `POST /user/repos`, which GitHub places in the TOKEN's own account — so it is
// used only when the token is that account's, and anything else is refused by
// name rather than creating the repository somewhere the caller did not ask.
func (c *Client) createPath(ctx context.Context, owner, name string, private, inOrg bool) (string, error) {
	var account struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	}
	status, err := c.do(ctx, http.MethodGet, "/users/"+owner, nil, &account)
	if err != nil {
		if status == http.StatusNotFound {
			return "", fmt.Errorf("forge: GitHub has no organization or user named %q to create %s/%s under", owner, owner, name)
		}
		// GitHub could not say; the caller's declaration is what there is.
		return fallbackPath(owner, inOrg), nil
	}
	switch account.Type {
	case "Organization":
		return "/orgs/" + owner + "/repos", nil
	case "User":
	default:
		return fallbackPath(owner, inOrg), nil
	}

	login := account.Login
	if login == "" {
		login = owner
	}
	visibility := "--public"
	if private {
		visibility = "--private"
	}
	create := fmt.Sprintf("gh repo create %s/%s %s", login, name, visibility)
	var me struct {
		Login string `json:"login"`
	}
	_, err = c.do(ctx, http.MethodGet, "/user", nil, &me)
	if err == nil && strings.EqualFold(me.Login, owner) {
		return "/user/repos", nil
	}
	// An installation token has no user behind it, and so no personal account
	// for /user/repos to create in; another user's token would create the
	// repository in THAT user's account.
	whose := "is " + me.Login + "'s"
	if err != nil || me.Login == "" {
		whose = "has no user of its own"
		if err != nil {
			whose += " (" + err.Error() + ")"
		}
	}
	return "", fmt.Errorf("forge: %s is a personal GitHub account, and the credential in use %s — "+
		"GitHub creates a repository in a personal account only for that account's own token; "+
		"create it first with `%s`, or run with %s's credential",
		login, whose, create, login)
}

func fallbackPath(owner string, inOrg bool) string {
	if inOrg {
		return "/orgs/" + owner + "/repos"
	}
	return "/user/repos"
}

// Run is one workflow run.
type Run struct {
	ID         int64  `json:"id"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HeadSHA    string `json:"head_sha"`
	HTMLURL    string `json:"html_url"`
}

// LatestRun returns the newest workflow run on a branch, or nil when there is
// none. No run is a real answer, not an error: a repository whose CI has not
// landed yet has nothing to converge.
func (c *Client) LatestRun(ctx context.Context, owner, repo, branch string) (*Run, error) {
	var payload struct {
		Runs []Run `json:"workflow_runs"`
	}
	path := fmt.Sprintf("/repos/%s/%s/actions/runs?branch=%s&per_page=1", owner, repo, branch)
	if _, err := c.do(ctx, http.MethodGet, path, nil, &payload); err != nil {
		return nil, err
	}
	if len(payload.Runs) == 0 {
		return nil, nil
	}
	return &payload.Runs[0], nil
}

// RunForCommit returns the newest workflow run on a branch for one commit, or
// nil when GitHub has not registered one yet. A push's run appears a few
// seconds after the push, so "none" here means "not yet", not "never".
func (c *Client) RunForCommit(ctx context.Context, owner, repo, branch, sha string) (*Run, error) {
	var payload struct {
		Runs []Run `json:"workflow_runs"`
	}
	path := fmt.Sprintf("/repos/%s/%s/actions/runs?branch=%s&head_sha=%s&per_page=1", owner, repo, branch, sha)
	if _, err := c.do(ctx, http.MethodGet, path, nil, &payload); err != nil {
		return nil, err
	}
	if len(payload.Runs) == 0 {
		return nil, nil
	}
	return &payload.Runs[0], nil
}

// GetRun reads one run by id.
func (c *Client) GetRun(ctx context.Context, owner, repo string, id int64) (*Run, error) {
	var run Run
	path := fmt.Sprintf("/repos/%s/%s/actions/runs/%d", owner, repo, id)
	if _, err := c.do(ctx, http.MethodGet, path, nil, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

// RerunFailed asks GitHub to re-open a run's failed jobs.
//
// Best effort by design: GitHub refuses this for a run with no retriable failed
// jobs, for a token without `actions: write`, and for a run past its retention.
// The caller has already established the run failed; losing the diagnosis
// because the retry could not be issued is the part that costs someone an
// afternoon.
func (c *Client) RerunFailed(ctx context.Context, owner, repo string, id int64) error {
	path := fmt.Sprintf("/repos/%s/%s/actions/runs/%d/rerun-failed-jobs", owner, repo, id)
	_, err := c.do(ctx, http.MethodPost, path, []byte("{}"), nil)
	return err
}

// FailedJob is one job of a run that did not pass: its name (a lane, in the
// product's own CI — `api-edge · prod · Verify deploy`), GitHub's conclusion,
// the job's page, and the first step within it that failed — the link a
// person follows to the log line, and what a console can name as the
// component, the environment and the step.
type FailedJob struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
	URL        string `json:"url,omitempty"`
	Step       string `json:"step,omitempty"`
	StepNumber int    `json:"stepNumber,omitempty"`
	StepURL    string `json:"stepUrl,omitempty"`
}

// String is the job as the diagnosis line has always read it.
func (j FailedJob) String() string { return fmt.Sprintf("%s (%s)", j.Name, j.Conclusion) }

// FailedJobNames renders jobs the way the diagnosis line reads them.
func FailedJobNames(jobs []FailedJob) []string {
	out := make([]string, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, j.String())
	}
	return out
}

// passed is a conclusion that is not a failure: success, or the normal shape
// of a conditional CI, or a step that has not concluded.
func passed(conclusion string) bool {
	switch conclusion {
	case "", "success", "neutral", "skipped":
		return true
	}
	return false
}

// FailedJobs names the jobs that did not pass, for a diagnosis a person can act
// on. "The convergence failed" is not one. Each carries the first failed step,
// so the diagnosis points at the line and not only at the lane.
func (c *Client) FailedJobs(ctx context.Context, owner, repo string, id int64) ([]FailedJob, error) {
	var payload struct {
		Jobs []struct {
			Name       string `json:"name"`
			Conclusion string `json:"conclusion"`
			HTMLURL    string `json:"html_url"`
			Steps      []struct {
				Name       string `json:"name"`
				Conclusion string `json:"conclusion"`
				Number     int    `json:"number"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	path := fmt.Sprintf("/repos/%s/%s/actions/runs/%d/jobs?per_page=100", owner, repo, id)
	if _, err := c.do(ctx, http.MethodGet, path, nil, &payload); err != nil {
		return nil, err
	}
	var failed []FailedJob
	for _, j := range payload.Jobs {
		if passed(j.Conclusion) {
			continue
		}
		fj := FailedJob{Name: j.Name, Conclusion: j.Conclusion, URL: j.HTMLURL}
		for _, s := range j.Steps {
			if passed(s.Conclusion) {
				continue
			}
			fj.Step, fj.StepNumber = s.Name, s.Number
			if j.HTMLURL != "" && s.Number > 0 {
				// GitHub's own anchor grammar for a step's log: the job page,
				// the step number, the first line.
				fj.StepURL = fmt.Sprintf("%s#step:%d:1", j.HTMLURL, s.Number)
			}
			break
		}
		failed = append(failed, fj)
	}
	sort.Slice(failed, func(a, b int) bool { return failed[a].Name < failed[b].Name })
	return failed, nil
}

// token is the credential for one request: TokenFn's answer, else Token.
func (c *Client) token() string {
	if c.TokenFn != nil {
		if t := c.TokenFn(); t != "" {
			return t
		}
	}
	return c.Token
}
