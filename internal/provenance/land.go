package provenance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/sourceplane/orun/internal/githubapi"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/sourceplane/orun/internal/githubretry"
)

// Landing a PR the pen opened (orun-bootstrap-engine BE-O1b).
//
// Open() is the gesture that starts a landing; this is the one that finishes
// it: wait for the checks to settle, merge, and return the working tree to a
// pulled base. A baseline's phase does exactly this between "apply" and
// "converge", and did it in ~250 lines of shell because the binary offered the
// first half and not the second.
//
// Three behaviours are load-bearing and are the reason this is not three lines
// of API calls:
//
//   - A repository with NO CI passes — but only once CI has had time to
//     appear. GitHub registers a pull request's workflow runs and check runs
//     seconds AFTER the PR exists, so "none yet" read the moment it opens is
//     not "none": that reading merged every PR a bootstrap opened without
//     waiting for a single lane. And a PR that adds its own workflow (a
//     bootstrap's first) DOES run it — pull_request workflows come from the
//     PR's head. So nothing counts as "no CI" until CIGrace has passed with
//     nothing registered; waiting forever on a repo that has no CI at all is
//     still the way an unattended bootstrap hangs, which the grace bounds.
//   - A workflow is done when its RUN is, not when the checks that exist so
//     far are. A plan-then-matrix workflow creates its lane jobs only after
//     the plan job finishes, so for a moment the only check run is a green
//     `plan`, and "every check concluded" merged a PR whose lanes had not
//     started. The workflow run stays in progress until its last job ends.
//   - A check that is merely QUEUED is not a passing check. Polling stops when
//     every run has a conclusion, not when none has failed yet.
//   - A refused merge reports WHY. "422" is not an answer an operator can act
//     on; "not mergeable: behind base" and "blocked by required review" are.

// LandRequest is one landing.
type LandRequest struct {
	// Number is the pull request to land.
	Number int
	// Base is the branch to return to afterwards. Default "main".
	Base string
	// CheckTimeout bounds the wait for checks to settle. Zero means do not
	// wait at all — the caller has decided the convergence it watches later is
	// the real gate.
	CheckTimeout time.Duration
	// PollInterval between check polls. Zero means the default schedule:
	// every 5s for a wait's first three minutes (and again after a re-run),
	// every 15s after that (pollGap).
	PollInterval time.Duration
	// CIGrace is how long to wait for any CI to register before concluding
	// the repository has none. Default 2m, never longer than CheckTimeout.
	CIGrace time.Duration
	// MergeMethod is squash | merge | rebase. Default squash.
	MergeMethod string
	// RerunBudget is how many times the head's failed CI jobs are re-run
	// before the landing refuses. A lane that died on something transient —
	// a runner lost, a connection reset on its claim — heals in place; a real
	// failure fails every re-run and surfaces after the budget, which is what
	// the budget is for. Zero never re-runs. Each re-run gets a fresh
	// CheckTimeout.
	RerunBudget int
	// RequiredCheckTimeout is for a landing that does not wait for CI
	// (CheckTimeout zero — `checks: local` checked the commit before it was
	// pushed): when the base branch refuses the merge because a status check
	// is REQUIRED, the PR's checks are waited for this long, as CheckTimeout
	// would, and the merge is asked for again. Zero refuses as before.
	RequiredCheckTimeout time.Duration
}

// LandResult is what the landing did.
type LandResult struct {
	Merged bool
	// SHA is the head commit the checks were read from.
	SHA string
	// ChecksSeen is how many check runs were observed. Zero is a real and
	// expected answer on a repository whose CI has not landed yet.
	ChecksSeen int
	// Reruns is how many times the head's failed jobs were re-run.
	Reruns int
	// MergeSHA is the resulting commit on the base branch.
	MergeSHA string
	// BranchDeleted: the merged head branch is gone from the remote.
	BranchDeleted bool
	// WaitedForRequired: the merge did not wait for CI, the base branch
	// required a check, and the landing waited for it (RequiredCheckTimeout).
	WaitedForRequired bool
}

// checkRun is the subset of a GitHub check run this cares about.
type checkRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

// Land waits for the PR's checks, merges it, and returns to a pulled base.
func (p *Pen) Land(ctx context.Context, req LandRequest) (*LandResult, error) {
	if req.Number <= 0 {
		return nil, fmt.Errorf("provenance: land needs the pull request number")
	}
	base := req.Base
	if base == "" {
		base = "main"
	}
	method := req.MergeMethod
	if method == "" {
		method = "squash"
	}
	switch method {
	case "squash", "merge", "rebase":
	default:
		return nil, fmt.Errorf("provenance: merge method %q is not squash, merge or rebase", method)
	}

	owner, repo, err := p.originRepo(ctx)
	if err != nil {
		return nil, err
	}
	token := ""
	if p.Token != nil {
		token = p.Token()
	}
	if token == "" {
		return nil, fmt.Errorf("provenance: landing needs a GitHub credential (GITHUB_TOKEN / GH_TOKEN / gh auth)")
	}

	head, headRef, err := p.prHead(ctx, owner, repo, req.Number, token)
	if err != nil {
		return nil, err
	}
	out := &LandResult{SHA: head}

	if req.CheckTimeout > 0 {
		seen, reruns, err := p.waitForChecks(ctx, owner, repo, head, token, req)
		out.ChecksSeen = seen
		out.Reruns = reruns
		if err != nil {
			return out, err
		}
	}

	mergeSHA, err := p.mergeWhenReady(ctx, owner, repo, req.Number, head, method, token)
	if err != nil && req.CheckTimeout == 0 && req.RequiredCheckTimeout > 0 && RequiresChecks(err) {
		// The commit was checked before it was pushed, but this repository's
		// base will not take a merge its own checks have not passed. It is the
		// owner's rule, so the landing keeps it: wait as a `checks: ci` landing
		// would, then merge.
		wait := req
		wait.CheckTimeout = req.RequiredCheckTimeout
		seen, reruns, werr := p.waitForChecks(ctx, owner, repo, head, token, wait)
		out.ChecksSeen, out.Reruns, out.WaitedForRequired = seen, reruns, true
		if werr != nil {
			return out, werr
		}
		mergeSHA, err = p.mergeWhenReady(ctx, owner, repo, req.Number, head, method, token)
	}
	if err != nil {
		return out, err
	}
	out.Merged = true
	out.MergeSHA = mergeSHA

	// Back to a pulled base, so the next phase applies onto the landing it just
	// made rather than onto the tree as it was before.
	if _, err := p.git(ctx, "checkout", base); err != nil {
		return out, fmt.Errorf("provenance: merged, but returning to %s failed: %w", base, err)
	}
	if _, err := p.git(ctx, "pull", "--ff-only", "origin", base); err != nil {
		return out, fmt.Errorf("provenance: merged, but pulling %s failed: %w", base, err)
	}

	// THE MERGED BRANCH GOES, as it did in the shell this replaced
	// (`gh pr merge --squash --delete-branch`). It is not tidiness. The branch
	// name is derived from the task, so a task landed a second time (a phase
	// re-run after a fix) computes the SAME name. After a squash merge, the
	// old branch's head is no ancestor of the new commit, so the push was
	// refused as non-fast-forward, and a phase could land exactly once. Best
	// effort: a repository whose settings already delete merged branches has
	// nothing left to delete, and failing a landing that merged over the
	// cleanup would report the wrong thing.
	if headRef != "" && headRef != base {
		if err := p.apiJSON(ctx, http.MethodDelete, fmt.Sprintf("/repos/%s/%s/git/refs/heads/%s", owner, repo, headRef), token, nil, nil); err == nil {
			out.BranchDeleted = true
		}
		_, _ = p.git(ctx, "branch", "-D", headRef)
	}
	return out, nil
}

// waitForChecks polls until every check run on the head commit has a
// conclusion, and reports how many were seen and how many times the head's
// failed jobs were re-run.
//
// A FAILED LANE IS RE-RUN BEFORE THE LANDING IS REFUSED, while the budget
// lasts. The convergence watch after a merge has always resumed failed lanes
// (`orun.run/watch@v1`, resumeBudget); the landing before it refused on the
// first red check, so a lane that died on its claim — a connection reset
// before a step had run — failed the phase and stopped an unattended build
// with nothing wrong in the product. Now the failed workflow runs on the head
// get `rerun-failed-jobs`, the wait starts over with a fresh timeout, and
// only a failure that outlasts the budget refuses the landing. The product's
// own CI passes `--retry` on a re-run attempt, so the lane re-opens its job.
func (p *Pen) waitForChecks(ctx context.Context, owner, repo, sha, token string, req LandRequest) (int, int, error) {
	start := time.Now()
	// quickSince is when the current stretch of CI began: the wait's start,
	// or the last re-run, whose fresh attempt is young CI again.
	quickSince := start
	deadline := start.Add(req.CheckTimeout)
	grace := req.CIGrace
	if grace <= 0 {
		grace = 2 * time.Minute
	}
	if grace > req.CheckTimeout {
		grace = req.CheckTimeout
	}
	wait := func(seen int) (int, int, error) {
		interval := req.PollInterval
		if interval <= 0 {
			interval = pollGap(time.Since(quickSince))
		}
		select {
		case <-ctx.Done():
			return seen, 0, ctx.Err()
		case <-time.After(interval):
			return 0, 0, nil
		}
	}
	reruns := 0
	// After a re-run is issued, GitHub answers with the previous attempt for a
	// moment: the workflow run still reads completed and failed, and the check
	// runs are still the old attempt's. Until a workflow run reports an
	// attempt past this floor, the head is pending, not failed — or the
	// re-run just issued would be read as its own failure and spend the budget
	// on the same attempt.
	attemptFloor := 0
	for {
		runs, err := p.checkRuns(ctx, owner, repo, sha, token)
		// Workflow runs are best effort: a token that cannot read Actions
		// still waits on the check runs it can see.
		workflows, werr := p.workflowRuns(ctx, owner, repo, sha, token)
		// And the other way round. A GitHub App token cut to a repository's
		// write tier reads Actions but not Checks (`checks` is a separate App
		// permission), so the check-runs listing refuses it — and a product
		// whose CI is GitHub Actions is fully described by its workflow runs.
		// Only when NEITHER can be read is there nothing to wait on honestly.
		if err != nil && werr != nil {
			return 0, reruns, err
		}
		// Nothing registered: a wait until the grace has passed, a pass after.
		if len(runs) == 0 && len(workflows) == 0 {
			if time.Since(start) >= grace {
				return 0, reruns, nil
			}
			if seen, r, werr := wait(0); werr != nil {
				return seen, r, werr
			}
			continue
		}
		if attemptFloor > 0 {
			advanced := false
			for _, w := range workflows {
				if w.RunAttempt > attemptFloor {
					advanced = true
				}
			}
			if !advanced {
				if time.Now().After(deadline) {
					return len(runs), reruns, fmt.Errorf("provenance: checks still running after %s: the re-run of %s has not started", req.CheckTimeout, shortSHA(sha))
				}
				if seen, r, werr := wait(len(runs)); werr != nil {
					return seen, r, werr
				}
				continue
			}
			attemptFloor = 0
		}
		for _, w := range workflows {
			runs = append(runs, checkRun{Name: "workflow " + w.Name, Status: w.Status, Conclusion: w.Conclusion})
		}
		var pending, failed []string
		for _, r := range runs {
			if r.Status != "completed" {
				pending = append(pending, r.Name)
				continue
			}
			switch r.Conclusion {
			case "success", "neutral", "skipped":
			default:
				failed = append(failed, fmt.Sprintf("%s (%s)", r.Name, r.Conclusion))
			}
		}
		if len(failed) > 0 {
			sort.Strings(failed)
			if reruns < req.RerunBudget && werr == nil {
				issued, floor := p.rerunFailedRuns(ctx, owner, repo, token, workflows)
				if issued > 0 {
					reruns++
					attemptFloor = floor
					deadline = time.Now().Add(req.CheckTimeout)
					quickSince = time.Now()
					if seen, r, werr := wait(len(runs)); werr != nil {
						return seen, r, werr
					}
					continue
				}
			}
			after := ""
			if reruns > 0 {
				after = fmt.Sprintf(" after %d re-run(s)", reruns)
			}
			return len(runs), reruns, fmt.Errorf("provenance: checks failed on %s%s: %s", shortSHA(sha), after, strings.Join(failed, ", "))
		}
		if len(pending) == 0 {
			return len(runs), reruns, nil
		}
		if time.Now().After(deadline) {
			sort.Strings(pending)
			return len(runs), reruns, fmt.Errorf("provenance: checks still running after %s: %s", req.CheckTimeout, strings.Join(pending, ", "))
		}
		if seen, r, werr := wait(len(runs)); werr != nil {
			return seen, r, werr
		}
	}
}

// The check-wait's schedule. A bootstrap landing's CI is a `plan` that is
// green well inside a minute, and at a fixed 15s the merge came up to 15s
// after it — on every landing of every build. So the wait reads every 5s
// while CI is young, and every 15s once it has run past three minutes: a
// product's full CI can take most of an hour, and a quick poll for all of it
// would spend three times the GitHub requests on a wait nobody is watching
// closely. A re-run starts the quick stretch again.
const (
	quickPollGap    = 5 * time.Second
	quickPollWindow = 3 * time.Minute
	slowPollGap     = 15 * time.Second
)

// pollGap is the pause before the next read, given how long the current
// stretch of CI has been running.
func pollGap(elapsed time.Duration) time.Duration {
	if elapsed < quickPollWindow {
		return quickPollGap
	}
	return slowPollGap
}

// rerunFailedRuns asks GitHub to re-run the failed jobs of every completed,
// failed workflow run on the head, and reports how many re-runs were issued
// and the highest attempt those runs were on — the floor the next read has
// to pass. Best effort per run: GitHub refuses a re-run for a token without
// `actions: write` or a run past its retention, and a re-run that could not
// be issued leaves the failure to be reported as it was.
func (p *Pen) rerunFailedRuns(ctx context.Context, owner, repo, token string, workflows []workflowRun) (int, int) {
	issued, floor := 0, 0
	for _, w := range workflows {
		if w.Status != "completed" || w.ID == 0 {
			continue
		}
		switch w.Conclusion {
		case "success", "neutral", "skipped":
			continue
		}
		path := fmt.Sprintf("/repos/%s/%s/actions/runs/%d/rerun-failed-jobs", owner, repo, w.ID)
		if err := p.apiJSON(ctx, http.MethodPost, path, token, []byte("{}"), nil); err != nil {
			continue
		}
		issued++
		if w.RunAttempt > floor {
			floor = w.RunAttempt
		}
	}
	if issued > 0 && floor == 0 {
		floor = 1
	}
	return issued, floor
}

func (p *Pen) checkRuns(ctx context.Context, owner, repo, sha, token string) ([]checkRun, error) {
	var payload struct {
		CheckRuns []checkRun `json:"check_runs"`
	}
	path := fmt.Sprintf("/repos/%s/%s/commits/%s/check-runs?per_page=100", owner, repo, sha)
	if err := p.apiJSON(ctx, http.MethodGet, path, token, nil, &payload); err != nil {
		return nil, err
	}
	return payload.CheckRuns, nil
}

// workflowRun is the subset of a GitHub Actions workflow run this cares about.
type workflowRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	// RunAttempt counts re-runs; the first run is attempt 1.
	RunAttempt int `json:"run_attempt"`
}

func (p *Pen) workflowRuns(ctx context.Context, owner, repo, sha, token string) ([]workflowRun, error) {
	var payload struct {
		Runs []workflowRun `json:"workflow_runs"`
	}
	path := fmt.Sprintf("/repos/%s/%s/actions/runs?head_sha=%s&per_page=100", owner, repo, sha)
	if err := p.apiJSON(ctx, http.MethodGet, path, token, nil, &payload); err != nil {
		return nil, err
	}
	return payload.Runs, nil
}

func (p *Pen) prHead(ctx context.Context, owner, repo string, number int, token string) (string, string, error) {
	var payload struct {
		Head struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"head"`
	}
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repo, number)
	if err := p.apiJSON(ctx, http.MethodGet, path, token, nil, &payload); err != nil {
		return "", "", err
	}
	if payload.Head.SHA == "" {
		return "", "", fmt.Errorf("provenance: pull request #%d has no head commit", number)
	}
	return payload.Head.SHA, payload.Head.Ref, nil
}

// A MERGE ASKED FOR SECONDS AFTER ITS PULL REQUEST OPENED can be refused for
// a PR that will merge: GitHub works out whether a pull request is mergeable
// in the background, and asked before it has, or while the base moves, it
// answers 405 "not mergeable" or 409 "base branch was modified". A landing
// that waited for CI never asked that early; one that checked its commit in
// the box (`checks: local`) always does. So such a refusal is asked again over
// about ten seconds before it is reported. A refusal that names a rule — a
// required status check, a required review — is the rule, and is not.
var mergeRetryGaps = []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 4 * time.Second}

func (p *Pen) mergeWhenReady(ctx context.Context, owner, repo string, number int, sha, method, token string) (string, error) {
	for attempt := 0; ; attempt++ {
		mergeSHA, err := p.merge(ctx, owner, repo, number, sha, method, token)
		if err == nil || attempt >= len(mergeRetryGaps) || !notMergeableYet(err) {
			return mergeSHA, err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(mergeRetryGaps[attempt]):
		}
	}
}

// notMergeableYet is a refusal that may clear by itself.
func notMergeableYet(err error) bool {
	var api *APIError
	if !errors.As(err, &api) {
		return false
	}
	switch api.Status {
	case http.StatusConflict:
		return true
	case http.StatusMethodNotAllowed:
		return !RequiresChecks(err) && !strings.Contains(strings.ToLower(api.Message), "review")
	}
	return false
}

// RequiresChecks reports a merge the base branch refused because a status
// check it requires has not passed — branch protection's "Required status
// check \"plan\" is expected", or a ruleset's "2 of 2 required status checks
// are expected".
func RequiresChecks(err error) bool {
	var api *APIError
	if !errors.As(err, &api) || api.Status != http.StatusMethodNotAllowed {
		return false
	}
	return strings.Contains(strings.ToLower(api.Message), "status check")
}

func (p *Pen) merge(ctx context.Context, owner, repo string, number int, sha, method, token string) (string, error) {
	body, _ := json.Marshal(map[string]any{"merge_method": method, "sha": sha})
	var payload struct {
		Merged  bool   `json:"merged"`
		SHA     string `json:"sha"`
		Message string `json:"message"`
	}
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/merge", owner, repo, number)
	if err := p.apiJSON(ctx, http.MethodPut, path, token, body, &payload); err != nil {
		return "", err
	}
	if !payload.Merged {
		msg := payload.Message
		if msg == "" {
			msg = "GitHub reported the merge did not happen"
		}
		return "", fmt.Errorf("provenance: #%d was not merged: %s", number, msg)
	}
	return payload.SHA, nil
}

// APIError is GitHub refusing a call, with its status and its own message —
// a landing reads both to tell a rule from a moment (mergeWhenReady).
type APIError struct {
	Status  int
	Path    string
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("provenance: GitHub answered %d for %s: %s", e.Status, e.Path, e.Message)
}

// apiJSON performs one GitHub API call and decodes its body. A non-2xx carries
// GitHub's own message through, because "422" alone is not something an
// operator can act on.
func (p *Pen) apiJSON(ctx context.Context, method, path, token string, body []byte, out any) error {
	// A READ that fails in transit or on a 429/5xx is asked again: the check
	// wait polls for up to an hour, and one dropped connection must not end a
	// landing whose CI is fine (githubretry).
	_, err := githubretry.Do(ctx, method, func() (int, error) {
		return p.apiOnce(ctx, method, path, token, body, out)
	})
	return err
}

func (p *Pen) apiOnce(ctx context.Context, method, path, token string, body []byte, out any) (int, error) {
	apiBase := p.APIBase
	if apiBase == "" {
		apiBase = githubapi.Base()
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, apiBase+path, reader)
	if err != nil {
		return 0, err
	}
	// Asked again for EVERY request, with the one the landing started with as
	// the fallback: the check wait below runs up to an hour, and a minted
	// credential (a build in a platform sandbox) can expire inside it.
	if p.Token != nil {
		if fresh := p.Token(); fresh != "" {
			token = fresh
		}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := p.HTTP
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("provenance: %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var ghErr struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &ghErr)
		detail := ghErr.Message
		if detail == "" {
			detail = truncate(string(raw))
		}
		return resp.StatusCode, &APIError{Status: resp.StatusCode, Path: path, Message: detail}
	}
	if out == nil {
		return resp.StatusCode, nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return resp.StatusCode, fmt.Errorf("provenance: decoding %s: %w", path, err)
	}
	return resp.StatusCode, nil
}

// originRepo resolves owner/repo from the origin remote.
func (p *Pen) originRepo(ctx context.Context) (string, string, error) {
	remote, err := p.git(ctx, githubapi.OriginURLArgs()...)
	if err != nil {
		return "", "", err
	}
	m := githubRemoteRe.FindStringSubmatch(remote)
	if m == nil {
		return "", "", fmt.Errorf("provenance: origin %q is not a github.com repository", remote)
	}
	return m[1], m[2], nil
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
