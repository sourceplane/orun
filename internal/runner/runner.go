package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sourceplane/orun/internal/execmodel"
	"github.com/sourceplane/orun/internal/executor"
	"github.com/sourceplane/orun/internal/materialize"
	"github.com/sourceplane/orun/internal/model"
	"github.com/sourceplane/orun/internal/outtee"
	"github.com/sourceplane/orun/internal/redact"
	"github.com/sourceplane/orun/internal/secretref"
	"github.com/sourceplane/orun/internal/ui"
)

// IsolationMode controls how each job's working tree is materialized.
//   - IsolationAuto: stage per-job when effective concurrency > 1 (default)
//   - IsolationWorkspace: always stage the whole tree per job
//   - IsolationComponent: always stage, but copy only the job's own directory
//     and link everything else to the source tree
//     (specs/orun-runner-efficiency §5.3)
//   - IsolationNone: share the source tree across all jobs (legacy behavior)
type IsolationMode string

const (
	IsolationAuto      IsolationMode = "auto"
	IsolationWorkspace IsolationMode = "workspace"
	IsolationComponent IsolationMode = "component"
	IsolationNone      IsolationMode = "none"
)

// ValidIsolationMode reports whether s names an isolation mode.
func ValidIsolationMode(s string) bool {
	switch IsolationMode(s) {
	case IsolationAuto, IsolationWorkspace, IsolationComponent, IsolationNone:
		return true
	}
	return false
}

// StepRecord is a step's identity and outcome, as the runner knows them at the
// moment it hands over the step's output.
//
// Kept in the runner's own vocabulary — no transport type crosses this seam.
// The caller that uploads translates it; the cockpit, which only renders, can
// ignore everything but the id.
type StepRecord struct {
	// ID is the runner's step identity (stepIdentifier): id, else name, else
	// use, else "unnamed-step". Anything matching a step across systems must
	// use this, not the display name.
	ID string
	// Index is 0-BASED, matching the plan's own ordering. OnStepStart reports a
	// 1-based index because it is rendering "step 3 of 7"; this one is an
	// address, and the two are deliberately different numbers.
	Index int
	// Total is the job's step count.
	Total int
	// Status is "succeeded" or "failed" — the step's outcome, known by the time
	// its output is handed over.
	Status string
	// ExitCode is the command's exit status when it returned one. Nil is "none
	// to report" (a timeout, a cancellation, a substitution error), which is
	// not the same as zero — and zero is a real outcome a sink must be able to
	// record.
	ExitCode *int
}

// Step outcome vocabulary for StepRecord.Status.
const (
	StepSucceeded = "succeeded"
	StepFailed    = "failed"
)

// RunnerHooks allow external code to observe step and job lifecycle events
// without coupling the runner to a specific backend implementation.
type RunnerHooks struct {
	// AfterStepLog is called after each step completes with the step output
	// and the step's own record — its identity, its 0-based position in the
	// job, and how it ended.
	//
	// The record is what lets a log sink ATTRIBUTE the block rather than just
	// carry it (orun-cloud saas-step-logs). It used to pass `stepID` alone,
	// which meant the one sink that uploads logs knew the step and dropped it
	// on the way to the wire, and the console could not answer "which step
	// broke" about a job whose every step it had just watched run.
	//
	// Called synchronously; implementations should be non-blocking or fast to
	// avoid delaying execution.
	AfterStepLog func(jobID string, step StepRecord, output string)
	// OnStepStart is called when a step begins executing, with its 1-based
	// index and the job's step count. Advisory and rendering-oriented: live
	// views (the cockpit, status --watch) key step progress off these
	// events instead of re-reading the working tree (specs/orun-tui-v2 §8).
	// Synchronous; implementations must be fast and non-blocking.
	OnStepStart func(jobID, stepID string, index, total int)
	// StepOutput is asked, as a step begins executing, for a writer that
	// reads the step's output as it arrives (saas-live-runs LR8): a remote
	// log streams it while the step runs. A nil hook or a nil writer streams
	// nothing. What AfterStepLog receives is unchanged. The executor writes
	// from its own goroutines, so the writer must be safe for that; secrets
	// are NOT masked on the way in — the writer redacts before anything
	// leaves it.
	StepOutput func(jobID string, step StepRecord) io.Writer
	// AfterStepTerminal is called when a step reaches a terminal state.
	// Status is the step-state vocabulary the runner already persists:
	// "completed" or "failed" (dry-run and resume-skipped steps complete
	// immediately). Advisory, synchronous, must be fast. The sealed run
	// record remains the source of truth — these events only feed live
	// rendering.
	AfterStepTerminal func(jobID, stepID, status string)
	// AfterJobTerminal is called when a job reaches a terminal state.
	AfterJobTerminal func(jobID string, success bool, errText string)
	// BeforeJob is called before a job starts. If it returns (true, nil) the job
	// is treated as already complete and execution is skipped. An error cancels
	// the run.
	BeforeJob func(jobID string) (skipExec bool, err error)
	// AwaitUpstream blocks until a lane job's upstreams in other lanes have
	// succeeded (remote state), and errors when one failed or the wait timed
	// out. It is called before the job takes a concurrency slot. Nil means
	// local state: those upstreams must already be completed.
	AwaitUpstream func(jobID string, upstreams []string) error
	// OnJobStart is called once a job begins executing, with the per-job
	// execution context and its cancel func. Remote state uses this to drive a
	// heartbeat keyed to the job's lifetime and to abort the job (cancel) when
	// the server reports the lease was lost — stopping work another runner has
	// taken over. jobCtx is cancelled automatically when the job finishes.
	OnJobStart func(jobID string, jobCtx context.Context, jobCancel context.CancelFunc)
	// AfterStateUpdate is called after the runner updates its in-memory
	// ExecState on a job/step tick. The object-model working tree uses it to
	// project live state into the content-addressed graph (objrun). The hook
	// runs synchronously but OUTSIDE r.stateMu (so it may call back into
	// the runner, e.g. SnapshotState); implementations MUST be fast and
	// non-blocking.
	AfterStateUpdate func()
	// ResolveJobSecrets resolves a job's secret:// references to plaintext env
	// values, called after the job is claimed (BeforeJob) and before its first
	// step. Fail closed: an error fails the job without starting any step. The
	// returned map is injected as the highest-precedence, non-persisted env
	// layer for this job only, and every value is registered with the
	// redactor first (specs/orun-secrets/runner-integration.md §1).
	ResolveJobSecrets func(jobID string, refs []model.PlanSecretRef) (map[string]string, error)
	// PublishJobOutputs posts a successful job's declared output secrets over
	// the run's lease-bound channel (SEC-JOB). Wired by cmd/orun on remote
	// runs; nil on local runs (produced outputs are then reported + skipped).
	PublishJobOutputs func(jobID string, secrets map[string]string) error
}

type Runner struct {
	WorkDir            string
	UseWorkDirOverride bool
	Stdout             io.Writer
	Stderr             io.Writer
	DryRun             bool
	JobID              string
	Retry              bool
	Verbose            bool
	Color              bool
	Executor           executor.Executor
	Runtime            executor.RuntimeContext
	ExecID             string
	// PlanID is the plan checksum short-form, injected as ORUN_PLAN_ID into
	// every step environment. Also used to build ORUN_JOB_RUN_ID.
	PlanID           string
	Concurrency      int
	FilterComponents []string
	FilterEnv        string
	Isolation        IsolationMode
	KeepWorkspaces   bool
	// DeclaredCacheRoot is where the caches steps declare (`caches:`) are
	// kept; empty means the machine's (cachehome.Declared).
	DeclaredCacheRoot string
	// SkipLocalDepsForJob disables the local dependency-completion check when
	// running a single --job in remote mode. The remote backend's claim API
	// already enforces dependency ordering.
	SkipLocalDepsForJob bool
	// LaneID and LaneJobs select one lane of the plan (`orun run --lane`,
	// specs/orun-lanes §8). LaneJobs nil means no lane selection.
	LaneID   string
	LaneJobs []string
	// Checks posts per-job check runs from a multi-job lane; nil posts none.
	Checks CheckReporter
	// ghaHoldSteps holds a job's GitHub step groups until the job ends, so
	// concurrent jobs of a lane never interleave their step groups.
	ghaHoldSteps bool
	// Hooks wires external lifecycle callbacks (remote state, log upload, etc.).
	Hooks *RunnerHooks

	// memoized records the jobs the BeforeJob hook adopted from a prior
	// result (a memoized hit, by result digest), so the run reports them as
	// memoized rather than resumed (specs/orun-cache-efficiency CE6).
	memoized   map[string]string
	memoizedMu sync.Mutex
	// DefaultTimeout bounds a step whose job and step set none: the plan's
	// execution.timeout, else model.DefaultStepTimeout. Empty disables the
	// bound (tests). Set by cmd/orun from the plan.
	DefaultTimeout string
	// Context is the run's root context. Cancelling it (a SIGTERM on a spot
	// runner, Ctrl-C) stops every running step, admits no further job, and
	// reports the jobs it cut as failed with an "interrupted" error, so a
	// dependent lane stops waiting and `--retry` re-opens them
	// (specs/orun-runner-efficiency §5.6). Nil is Background.
	Context context.Context

	// Redactor masks resolved secret values in step output before it reaches
	// ANY sink — view analysis, the AfterStepLog hook (remote log upload +
	// objrun blob write), the GHA emitter, and the console. Nil-safe; seeded
	// with every value ResolveJobSecrets returns.
	Redactor *redact.Redactor

	// MaterializeAdapters resolves a materialize target id → adapter for the
	// deploy-time last mile (specs/orun-secrets/runner-integration.md §6). It is
	// injected by cmd/orun with credentials the deploy job already has, so the
	// runner stays decoupled from cloud specifics. Nil-safe: a run whose jobs
	// declare no materialize, or one without a cloud, is unaffected.
	MaterializeAdapters *materialize.Registry
	// MaterializeSyncRecorder records materialization provenance to the backend
	// (the SM5 …/config/secrets/syncs route, Invariant 10). Best-effort: a
	// record failure warns but never undoes a written value. Nil-safe.
	MaterializeSyncRecorder materialize.SyncRecorder

	// TfBackendEnv provides the terraform HTTP state-backend env (TF_HTTP_*)
	// for a job's (component, environment) — the address on the platform state
	// plane plus the run token as the backend password (SB1, de-AWS). Injected
	// by cmd/orun on remote runs; the closure re-mints via the token source so
	// long runs never hand terraform an expired token. Nil-safe: local runs and
	// non-component jobs get no TF_HTTP_* vars.
	TfBackendEnv func(ctx context.Context, component, environment string) map[string]string

	// ResumeJobs seeds the run with jobs that already succeeded in a prior run
	// of the same execution (read from the object graph). Seeded jobs are
	// skipped — the run re-executes only the jobs that did not succeed, and
	// counts the seeded ones as "cached". nil disables cross-run resume.
	ResumeJobs map[string]*execmodel.JobState

	printMu sync.Mutex
	stateMu sync.Mutex

	// laneSetup runs each distinct lane-scoped step once per process
	// (lane_setup.go). Set at the start of Run.
	laneSetup *laneSetup

	// secretProvenance holds value-free resolve provenance keyed by jobID,
	// recorded by the resolver (RecordSecretProvenance) and sealed onto the
	// job's ExecState record after a successful resolve (Invariant 6).
	secretMu         sync.Mutex
	secretProvenance map[string][]execmodel.SecretResolution

	// liveState points at the in-memory ExecState the run mutates, so observers
	// (the object-model working tree) can snapshot live job/step progress without
	// reading the legacy on-disk state.json. Set at the start of Run.
	liveState *execmodel.ExecState

	live *ui.LiveRegion
	// forceLiveTTY draws the live region on a writer that is not a terminal,
	// so a test can replay the escape sequences it emits.
	forceLiveTTY  bool
	gha           *ui.GHARenderer
	groupMu       sync.Mutex
	currentGroup  string
	finishedAny   bool
	groupMultiEnv bool

	componentJobTotal map[string]int
	componentFinished map[string][]finishedJobEntry

	// ComponentConcurrency caps the distinct components in flight at once;
	// 0 (the default) is no cap. See componentGate.
	ComponentConcurrency int
}

type finishedJobEntry struct {
	job      model.PlanJob
	report   *jobReport
	success  bool
	duration time.Duration
	resumed  bool
	// label replaces "cached" on a resumed entry: "memoized <digest>" for a
	// job the backend served from a prior result.
	label string
}

// inGHA reports whether output should be rendered for the GitHub Actions log
// viewer (collapsible groups, workflow-command annotations, per-job buffering).
func (r *Runner) inGHA() bool { return r.gha != nil }

// emitStepStart fires the OnStepStart hook, nil-safe.
func (r *Runner) emitStepStart(jobID, stepID string, index, total int) {
	if r.Hooks != nil && r.Hooks.OnStepStart != nil {
		r.Hooks.OnStepStart(jobID, stepID, index, total)
	}
}

// emitStepTerminal fires the AfterStepTerminal hook, nil-safe.
func (r *Runner) emitStepTerminal(jobID, stepID, status string) {
	if r.Hooks != nil && r.Hooks.AfterStepTerminal != nil {
		r.Hooks.AfterStepTerminal(jobID, stepID, status)
	}
}

// State is kept for backwards compat with tests referencing old types.
type State = execmodel.ExecState
type JobState = execmodel.JobState

type runSummary struct {
	mu        sync.Mutex
	startedAt time.Time
	completed int
	resumed   int
	memoized  int
	failed    int
	waiting   int
	cacheHits int
	links     []execmodel.ExecutionLink
	linkIndex map[string]struct{}
}

type runSummarySnapshot struct {
	duration  time.Duration
	completed int
	resumed   int
	memoized  int
	failed    int
	waiting   int
	cacheHits int
	links     []execmodel.ExecutionLink
}

func newRunSummary() *runSummary {
	return &runSummary{
		startedAt: time.Now(),
		linkIndex: map[string]struct{}{},
	}
}

func (s *runSummary) addCompleted() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.completed++
}

func (s *runSummary) addResumed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resumed++
}

// addMemoized counts a job the backend served from a prior result: not run
// here, not resumed from this execution's own state.
func (s *runSummary) addMemoized() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.memoized++
}

func (s *runSummary) addFailed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed++
}

func (s *runSummary) addWaiting(n int) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waiting += n
}

func (s *runSummary) addCacheHits(n int) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cacheHits += n
}

func (s *runSummary) addLinks(links []execmodel.ExecutionLink) {
	if len(links) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, link := range links {
		if strings.TrimSpace(link.URL) == "" {
			continue
		}
		key := strings.TrimSpace(link.URL) + "|" + strings.TrimSpace(link.Label)
		if _, exists := s.linkIndex[key]; exists {
			continue
		}
		s.linkIndex[key] = struct{}{}
		s.links = append(s.links, link)
	}
}

func (s *runSummary) snapshot() runSummarySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return runSummarySnapshot{
		duration:  time.Since(s.startedAt),
		completed: s.completed,
		resumed:   s.resumed,
		memoized:  s.memoized,
		failed:    s.failed,
		waiting:   s.waiting,
		cacheHits: s.cacheHits,
		links:     append([]execmodel.ExecutionLink{}, s.links...),
	}
}

func NewRunner(
	workDir string,
	useWorkDirOverride bool,
	stdout, stderr io.Writer,
	dryRun bool,
	jobID string,
	retry bool,
	verbose bool,
	exec executor.Executor,
	runtime executor.RuntimeContext,
	execID string,
	concurrency int,
	filterComponents []string,
	filterEnv string,
) *Runner {
	return &Runner{
		WorkDir:              workDir,
		UseWorkDirOverride:   useWorkDirOverride,
		Stdout:               stdout,
		Stderr:               stderr,
		DryRun:               dryRun,
		JobID:                jobID,
		Retry:                retry,
		Verbose:              verbose,
		Color:                ui.ColorEnabledForWriter(stdout),
		Executor:             exec,
		Runtime:              runtime,
		ExecID:               execID,
		Concurrency:          concurrency,
		FilterComponents:     filterComponents,
		FilterEnv:            filterEnv,
		ComponentConcurrency: 0,
	}
}

func (r *Runner) Run(plan *model.Plan) (runErr error) {
	if plan == nil {
		return fmt.Errorf("plan cannot be nil")
	}
	if len(plan.Jobs) == 0 {
		return fmt.Errorf("plan has no jobs")
	}
	if r.Executor == nil {
		return fmt.Errorf("runner executor cannot be nil")
	}

	workspaceDir, err := r.resolveWorkspaceDir()
	if err != nil {
		return err
	}
	// Deferred so every path out of Run (the lane scheduler returns early for
	// a whole plan at concurrency > 1) removes the run's staging directory
	// after the jobs' own cleanups, which run inside the call.
	defer r.removeRunDir(workspaceDir)

	rootCtx := r.Context
	if rootCtx == nil {
		rootCtx = context.Background()
	}
	baseExecContext := executor.ExecContext{
		Context:            rootCtx,
		WorkspaceDir:       workspaceDir,
		UseWorkDirOverride: r.UseWorkDirOverride,
		BaseEnv: executor.MergeEnvironment(
			executor.EnvironmentFromList(os.Environ()),
			map[string]string{
				"ORUN_CONTEXT": r.Runtime.Environment,
				"ORUN_RUNNER":  r.Runtime.Runner,
				"ORUN_EXEC_ID": r.ExecID,
				"ORUN_PLAN_ID": r.PlanID,
			},
		),
		Runtime: r.Runtime,
		Stdout:  r.Stdout,
		Stderr:  r.Stderr,
		DryRun:  r.DryRun,
	}
	if githubEnv := baseExecContext.BaseEnv["GITHUB_ENV"]; githubEnv != "" {
		baseExecContext.BaseEnv["ORUN_ENV"] = githubEnv
	}
	baseExecContext.Env = executor.MergeEnvironment(baseExecContext.BaseEnv)

	// The runner keeps execution state in memory; persistence is the object
	// model's job (the working tree, driven via the lifecycle hooks).
	persistState := !r.DryRun
	execState := &execmodel.ExecState{
		ExecID:       r.ExecID,
		PlanChecksum: plan.Metadata.Checksum,
		Jobs:         map[string]*execmodel.JobState{},
	}

	// Cross-run resume: seed jobs that already succeeded in a prior run so the
	// execution loop skips them (the existing "completed" → resumed path). Done
	// before the retry override below so an explicit --job retry still re-runs.
	for jobID, js := range r.ResumeJobs {
		if js != nil {
			execState.Jobs[jobID] = js
		}
	}

	if r.JobID != "" && r.Retry {
		execState.Jobs[r.JobID] = nil
	}

	// Expose the live state to observers (object-model working tree).
	r.stateMu.Lock()
	r.liveState = execState
	r.laneSetup = newLaneSetup()
	r.stateMu.Unlock()

	orderedJobs, err := topologicalOrder(plan.Jobs)
	if err != nil {
		return err
	}

	// Apply component/env filters
	orderedJobs = r.filterJobs(orderedJobs)

	if r.JobID != "" {
		if _, err := findJobByID(orderedJobs, r.JobID); err != nil {
			return err
		}
	}
	laneMode := r.LaneJobs != nil
	if laneMode {
		orderedJobs = r.laneJobs(orderedJobs)
		if len(orderedJobs) == 0 {
			return fmt.Errorf("lane %s has no jobs to run", r.LaneID)
		}
		if !r.DryRun && (r.Hooks == nil || r.Hooks.AwaitUpstream == nil) {
			if err := r.checkLocalUpstreams(plan, orderedJobs, execState); err != nil {
				return err
			}
		}
	}

	r.groupMultiEnv = singleEnvironment(orderedJobs) == ""
	r.initComponentCounts(orderedJobs)
	r.live = ui.NewLiveRegion(r.Stdout, r.forceLiveTTY || ui.IsInteractiveWriter(r.Stdout), r.Color)
	if ui.IsGitHubActions() {
		r.gha = ui.NewGHARenderer(r.Stdout)
	}

	if r.shouldPrintPreflight(orderedJobs) {
		r.printRunHeader(plan, orderedJobs)
		if r.Verbose {
			r.printReadinessSnapshot(orderedJobs, execState)
		}
	}
	totalJobs := len(orderedJobs)
	summary := newRunSummary()
	r.live.SetHeaderFunc(func(activeRows int) []string {
		return r.dashboardHeaderLines(totalJobs, activeRows, summary)
	})
	r.live.Start()
	defer r.live.Stop()

	if !r.DryRun {
		if err := r.Executor.Prepare(baseExecContext); err != nil {
			return fmt.Errorf("prepare runner %s: %w", r.Executor.Name(), err)
		}
		defer func() {
			if cleanupErr := r.Executor.Cleanup(baseExecContext); cleanupErr != nil && runErr == nil {
				runErr = fmt.Errorf("cleanup runner %s: %w", r.Executor.Name(), cleanupErr)
			}
		}()
	}

	failFast := plan.Execution.FailFast
	executedTarget := false

	// Determine concurrency
	concurrency := r.Concurrency
	if concurrency <= 0 {
		concurrency = plan.Execution.Concurrency
	}
	if concurrency <= 0 {
		concurrency = 1
	}
	r.Concurrency = concurrency

	if laneMode {
		return r.runScheduled(plan.Jobs, orderedJobs, execState, baseExecContext, persistState, false, summary, concurrency)
	}

	if concurrency > 1 && !r.DryRun {
		// A whole plan at concurrency > 1 runs on the lane scheduler: every
		// selected job starts as soon as its upstreams finish (RE1).
		return r.runScheduled(plan.Jobs, r.targetJobs(orderedJobs), execState, baseExecContext, persistState, failFast, summary, concurrency)
	}

	for _, job := range orderedJobs {
		if r.JobID != "" && job.ID != r.JobID {
			continue
		}
		if rootCtx.Err() != nil {
			break
		}

		unmet := unresolvedDependencies(job, execState)
		if len(unmet) > 0 {
			summary.addWaiting(1)
			if !r.inGHA() && (r.Verbose || r.JobID != "") {
				r.printWaiting(job, unmet, execState)
			}
			if r.JobID != "" && !r.SkipLocalDepsForJob {
				return fmt.Errorf("cannot run %s: dependencies not completed (%s)", job.ID, strings.Join(unmet, ", "))
			}
			if r.JobID == "" {
				continue
			}
		}

		executedTarget = true

		jobState := ensureJobState(execState, job)
		if jobState.Status == "completed" {
			summary.addResumed()
			r.printJobResumed(job)
			continue
		}

		// BeforeJob hook: allow external code (e.g. remote claim) to decide
		// whether to skip this job.
		if r.Hooks != nil && r.Hooks.BeforeJob != nil {
			skip, hookErr := r.Hooks.BeforeJob(job.ID)
			if hookErr != nil {
				return hookErr
			}
			if skip {
				jobState.Status = "completed"
				if digest, memoized := r.memoizedDigest(job.ID); memoized {
					summary.addMemoized()
					r.printJobMemoized(job, digest)
				} else {
					summary.addResumed()
					r.printJobResumed(job)
				}
				continue
			}
		}

		failed := r.executeJob(job, jobState, execState, baseExecContext, persistState, failFast, summary)
		if failed && failFast {
			return fmt.Errorf("job %s failed (fail-fast enabled)", job.ID)
		}

		if r.JobID != "" {
			break
		}
	}

	if r.JobID != "" && !executedTarget && rootCtx.Err() == nil {
		return fmt.Errorf("job not found in runnable set: %s", r.JobID)
	}

	snap := summary.snapshot()
	finalStatus := "completed"
	if snap.failed > 0 || rootCtx.Err() != nil {
		finalStatus = "failed"
	}
	r.printRunSummary(summary, finalStatus)

	return r.interruptedError(rootCtx, execState, orderedJobs)
}

// removeRunDir removes the run's staging directory, .orun/runs/<exec-id>,
// once every job has cleaned up its own tree: what is left is what the jobs'
// tools wrote beside the trees (the per-run turbo cache), which no later run
// reads, so a checkout would otherwise keep one such directory per run
// (specs/orun-cache-efficiency F9). Only a run that covered the whole plan
// removes it: a --job or --lane process shares the exec id with other
// processes on the same checkout, whose trees may still be in use.
// --keep-workspaces keeps it, as it keeps the trees.
func (r *Runner) removeRunDir(workspaceDir string) {
	if r.DryRun || r.KeepWorkspaces || r.UseWorkDirOverride || r.ExecID == "" {
		return
	}
	if r.JobID != "" || r.LaneJobs != nil {
		return
	}
	src, err := filepath.Abs(workspaceDir)
	if err != nil {
		return
	}
	_ = os.RemoveAll(filepath.Join(src, ".orun", "runs", r.ExecID))
}

// interruptedError is the run's error after its context was cancelled: how
// many jobs were cut or never started, and how to pick them up.
func (r *Runner) interruptedError(ctx context.Context, execState *execmodel.ExecState, jobs []model.PlanJob) error {
	if ctx.Err() == nil {
		return nil
	}
	r.stateMu.Lock()
	left := 0
	for _, job := range jobs {
		if js := execState.Jobs[job.ID]; js == nil || js.Status != "completed" {
			left++
		}
	}
	r.stateMu.Unlock()
	return fmt.Errorf("interrupted: %d job(s) failed or did not run; rerun with --retry to pick them up", left)
}

func (r *Runner) executeJob(job model.PlanJob, jobState *execmodel.JobState, execState *execmodel.ExecState, baseExecContext executor.ExecContext, persistState, failFast bool, summary *runSummary) bool {
	// Per-job cancellable context: steps run under it, and OnJobStart hands the
	// cancel to remote state so a lost lease aborts just this job (not the run).
	// Cancelled on return so the job's heartbeat goroutine stops (no leak).
	jobCtx, jobCancel := context.WithCancel(baseExecContext.Context)
	defer jobCancel()
	baseExecContext.Context = jobCtx
	if r.Hooks != nil && r.Hooks.OnJobStart != nil {
		r.Hooks.OnJobStart(job.ID, jobCtx, jobCancel)
	}

	r.updateState(persistState, execState, func() {
		jobState.Status = "running"
		jobState.FinishedAt = ""
		jobState.LastError = ""
		if jobState.StartedAt == "" {
			jobState.StartedAt = time.Now().UTC().Format(time.RFC3339)
		}
	})

	r.printJobHeader(job, execState)

	jobFailed := false
	jobStartedAt := time.Now()
	jobReport := newJobReport(job, r.DryRun)

	// Resolve secret references before any step runs (fail-closed). Values are
	// registered with the redactor FIRST, live only in this job's memory, and
	// are merged as the top env layer per step — never into job.Env or state.
	var jobSecretEnv map[string]string
	if len(job.SecretRefs) > 0 && !r.DryRun {
		resolved, resolveErr := r.resolveJobSecrets(job)
		if resolveErr != nil {
			r.updateState(persistState, execState, func() {
				jobState.Status = "failed"
				jobState.LastError = fmt.Sprintf("secret resolution: %v", resolveErr)
				jobState.FinishedAt = time.Now().UTC().Format(time.RFC3339)
			})
			fmt.Fprintf(r.Stderr, "  %s %s: secret resolution failed: %v\n", ui.Red(r.Color, "✗"), job.ID, resolveErr)
			summary.addFailed()
			if r.Hooks != nil && r.Hooks.AfterJobTerminal != nil {
				r.Hooks.AfterJobTerminal(job.ID, false, jobState.LastError)
			}
			r.ghaFinishFailedJob(job, jobReport, time.Since(jobStartedAt))
			return true
		}
		jobSecretEnv = resolved
		// Seal value-free provenance onto the job's ExecState record: which
		// secret versions/decisions this job resolved (Invariant 6). Recorded by
		// the resolver during the hook call above.
		if prov := r.secretProvenanceFor(job.ID); prov != nil {
			r.updateState(persistState, execState, func() {
				jobState.SecretProvenance = prov
			})
		}
	}

	// Per-job workspace isolation. We stage the source tree into a job-private
	// directory so concurrent jobs don't race on node_modules / .turbo / dist
	// rewrites. UseWorkDirOverride means the user pinned a workdir explicitly —
	// honor that and skip staging. Staging is lazy: a job's lane-scoped steps
	// (its leading `scope: lane` steps) run first, in the shared tree, and
	// the private tree is staged after them so it sees what they installed
	// (specs/orun-runner-efficiency §5.3).
	jobWorkingDir := r.resolveWorkingDir(job.Path)
	prelude := leadingLaneSteps(job)
	var cleanups []func()
	defer func() {
		for _, c := range cleanups {
			c()
		}
	}()
	staged := false
	stage := func() {
		if staged {
			return
		}
		staged = true
		if !r.shouldIsolate() || r.DryRun || r.UseWorkDirOverride {
			return
		}
		policy := stagePolicy{mode: r.stagingMode(), jobPath: job.Path, sharedDeps: prelude > 0}
		ws, err := stageJobWorkspace(baseExecContext.WorkspaceDir, r.ExecID, job.ID, r.KeepWorkspaces, policy)
		if err != nil {
			fmt.Fprintf(r.Stderr, "warning: workspace isolation failed for %s, falling back to shared tree: %v\n", job.ID, err)
			return
		}
		cleanups = append(cleanups, ws.Cleanup)
		stagedRoot := ws.Path()
		baseExecContext.WorkspaceDir = stagedRoot
		baseExecContext.WorkDir = stagedRoot
		// A new map: BaseEnv is shared by every job of the run.
		baseExecContext.BaseEnv = executor.MergeEnvironment(baseExecContext.BaseEnv, ws.Env())
		baseExecContext.Env = executor.MergeEnvironment(baseExecContext.BaseEnv)
		jobWorkingDir = resolveWorkingDirAt(stagedRoot, job.Path)
	}
	currentPhase := ""
	// wfOutputs records each workflow step's declared outputs (by step id and
	// name) for ${{ steps.X.outputs.Y }} substitution in later steps of this
	// job (orun-workflows-v2 §5). Values are run facts: they live here and in
	// the sealed step record, never in the plan.
	wfOutputs := map[string]map[string]any{}
	for idx, step := range job.Steps {
		stepID := stepIdentifier(step)
		if idx == prelude {
			stage()
			if !r.DryRun {
				r.restoreDeclaredCaches(job, jobWorkingDir)
			}
		}
		stepPhase := normalizeStepPhase(step.Phase)
		if stepPhase != currentPhase {
			if stepPhase != "main" {
				if r.inGHA() {
					r.ghaPrintPhaseHeader(job, stepPhase)
				} else {
					r.printPhaseHeader(stepPhase)
				}
			}
			currentPhase = stepPhase
		}
		if jobState.Steps[stepID] == "completed" {
			if r.inGHA() {
				r.ghaPrintStepSkipped(job, stepID, idx+1, len(job.Steps))
			} else {
				r.printStepSkipped(stepID, idx+1, len(job.Steps))
			}
			jobReport.observeStepDone(stepID, true, true, 0)
			r.emitStepTerminal(job.ID, stepID, "completed")
			continue
		}

		r.updateState(persistState, execState, func() {
			jobState.Steps[stepID] = "running"
		})
		r.emitStepStart(job.ID, stepID, idx+1, len(job.Steps))

		workingDir := r.resolveStepWorkingDir(jobWorkingDir, step.WorkingDirectory)
		retryCount := r.resolveRetryCount(job, step)
		timeoutValue := r.resolveTimeout(job, step)
		stepStartedAt := time.Now()
		r.updateLiveStep(job, stepID, idx+1, len(job.Steps))
		r.printStepStart(stepID, idx+1, len(job.Steps))
		r.printStepContext(step, workingDir, timeoutValue, retryCount)
		if r.DryRun {
			r.updateState(persistState, execState, func() {
				jobState.Steps[stepID] = "completed"
			})
			r.emitStepTerminal(job.ID, stepID, "completed")
			r.printStepDryRun()
			if r.inGHA() {
				r.ghaPrintStepDryRun(job, stepID, idx+1)
			}
			continue
		}

		// A lane-scoped step: the first job to reach it runs it (below, in the
		// shared tree); every other job with the same step waits for that run
		// and reuses its result. A setup action in the prelude is shared the
		// same way when the executor can hand its exports across jobs: a
		// waiter imports what the owner's action exported, or runs the action
		// itself when the exports are the owner's alone.
		var laneRun *laneSetupRun
		sharer, canShareExports := r.Executor.(executor.ExportSharer)
		sharedSetupAction := idx < prelude && step.Use != "" && step.Scope != model.StepScopeLane && canShareExports
		if idx < prelude && r.laneSetup != nil && (step.Scope == model.StepScopeLane || sharedSetupAction) {
			key := laneStepKey(step, workingDir, executor.MergeEnvironment(executor.JobEnvironment(job.Env), executor.JobEnvironment(step.Env)))
			run, own := r.laneSetup.claim(key, job.ID)
			if own {
				laneRun = run
			} else {
				<-run.done
			}
			// The owner's exports point into its own temporary directory:
			// this job runs the action for itself, after the owner's run.
			privateExports := !own && run.err == nil && sharedSetupAction && !run.shareable
			if !own && !privateExports {
				if run.err == nil && sharedSetupAction {
					if importErr := r.importStepExports(sharer, baseExecContext, job, step, workingDir, jobSecretEnv, run.exports); importErr != nil {
						run = &laneSetupRun{owner: run.owner, done: run.done, err: fmt.Errorf("import its exports: %w", importErr)}
					}
				}
				if run.err != nil {
					r.updateState(persistState, execState, func() {
						jobState.Steps[stepID] = "failed"
						jobState.Status = "failed"
						jobState.LastError = fmt.Sprintf("step %s: lane step failed in %s: %v", stepID, run.owner, run.err)
						jobState.FinishedAt = time.Now().UTC().Format(time.RFC3339)
					})
					r.emitStepTerminal(job.ID, stepID, "failed")
					fmt.Fprintf(r.Stderr, "  %s %s: lane step %s failed in %s: %v\n", ui.Red(r.Color, "✗"), job.ID, stepID, run.owner, run.err)
					jobFailed = true
					summary.addFailed()
					if r.Hooks != nil && r.Hooks.AfterJobTerminal != nil {
						r.Hooks.AfterJobTerminal(job.ID, false, jobState.LastError)
					}
					break
				}
				r.updateState(persistState, execState, func() {
					jobState.Steps[stepID] = "completed"
				})
				r.emitStepTerminal(job.ID, stepID, "completed")
				if r.inGHA() {
					r.ghaPrintStepShared(job, stepID, idx+1, run.owner)
				} else {
					r.printStepShared(stepID, idx+1, len(job.Steps), run.owner)
				}
				jobReport.observeStepDone(stepID, true, true, 0)
				continue
			}
		}

		var stepOut io.Writer
		if r.Hooks != nil && r.Hooks.StepOutput != nil {
			stepOut = r.Hooks.StepOutput(job.ID, StepRecord{ID: stepID, Index: idx, Total: len(job.Steps)})
		}

		var output string
		var stepErr error
		var ghaOutput strings.Builder // accumulates per-attempt output for GHA
		// Substitute run-time output references (${{ steps.X.outputs.Y }})
		// before the exec context is built. A dangling reference is a step
		// failure, not retryable (orun-workflows-v2 §5).
		if substituted, subErr := substituteWorkflowOutputs(step, wfOutputs); subErr != nil {
			stepErr = subErr
		} else {
			step = substituted
		}
		attempts := retryCount + 1
		if stepErr != nil {
			attempts = 0 // skip execution; the failure handling below applies
		}
		for attempt := 1; attempt <= attempts; attempt++ {
			if attempts > 1 && attempt > 1 {
				if r.inGHA() {
					fmt.Fprintf(&ghaOutput, "\n↻ retry %d/%d\n", attempt, attempts)
				} else {
					r.printStepRetry(attempt, attempts)
				}
			}

			execContext, cancel, execErr := r.stepExecContext(baseExecContext, job, step, workingDir, jobSecretEnv)
			if execErr != nil {
				cancel()
				stepErr = execErr
				break
			}
			if stepOut != nil {
				execContext.Context = outtee.With(execContext.Context, stepOut)
			}

			if strings.TrimSpace(step.Workflow) != "" {
				// A workflow: step runs through the workflow backend regardless of
				// the selected runner (orun-workflows §4). Its result is returned as
				// this step's output and sealed into .orun/ via the same AfterStepLog
				// path as any other step — no split-brain .runs/ (§7). Declared
				// outputs feed later steps' ${{ steps.X.outputs.Y }} references.
				var stepOutputs map[string]any
				output, stepOutputs, stepErr = r.runWorkflowStep(execContext, job, step, step.Resume && attempt > 1)
				if stepErr == nil {
					for _, key := range []string{step.ID, step.Name} {
						if key != "" {
							wfOutputs[key] = stepOutputs
						}
					}
				}
			} else {
				output, stepErr = r.Executor.RunStep(execContext, job, step)
			}
			cancel()

			// The single redaction site: mask resolved secret values before the
			// output reaches ANY sink (view analysis, AfterStepLog → remote log +
			// objrun blob, GHA emitter, console). Hooks must not redact
			// themselves — remote setup replaces r.Hooks while objrun chains, so
			// hook-level redaction would be ordering-fragile (Invariant 5).
			output = r.Redactor.Filter(output)

			if r.inGHA() && attempts > 1 {
				ghaOutput.WriteString(output)
			}

			if stepErr == nil {
				break
			}

			if attempt < attempts && !r.inGHA() {
				fmt.Fprintf(r.Stdout, "  │ %s retrying after failure\n", ui.Yellow(r.Color, "↻"))
			}
		}
		if laneRun != nil {
			if sharedSetupAction && stepErr == nil {
				laneRun.exports, laneRun.shareable = sharer.LastStepExports(job.ID)
			}
			laneRun.settle(output, stepErr)
		}
		stepDuration := time.Since(stepStartedAt)
		view := analyzeStepOutput(step, output)
		if observer, ok := r.Executor.(executor.CacheObserver); ok && stepErr == nil {
			// The tool cache's own verdict beats the action's wording.
			if hit, observed := observer.LastStepCacheHit(job.ID); observed {
				view.cacheHits = 0
				if hit {
					view.cacheHits = 1
				}
			}
		}
		jobReport.observeStep(job.ID, stepID, view)

		// Write step log. The outcome is already decided here — `stepErr` is in
		// hand — so the block goes out attributed rather than as loose bytes a
		// sink has to guess the owner of.
		if r.Hooks != nil && r.Hooks.AfterStepLog != nil && strings.TrimSpace(output) != "" {
			record := StepRecord{ID: stepID, Index: idx, Total: len(job.Steps), Status: StepSucceeded}
			if stepErr != nil {
				record.Status = StepFailed
				if code, ok := stepExitCode(stepErr); ok {
					record.ExitCode = &code
				}
			} else {
				zero := 0
				record.ExitCode = &zero
			}
			r.Hooks.AfterStepLog(job.ID, record, output)
		}

		if r.inGHA() {
			ghaDisplayOutput := output
			if ghaOutput.Len() > 0 {
				ghaDisplayOutput = ghaOutput.String()
			}
			r.ghaEmitStep(job, stepID, idx+1, ghaDisplayOutput, stepErr == nil, stepDuration, stepErr, view.headline)
		}

		jobReport.observeStepDone(stepID, stepErr == nil, false, stepDuration)

		if stepErr != nil {
			if baseExecContext.Context.Err() != nil {
				// Cut by a cancelled run (a signal), not by its own doing: say
				// so, so the terminal record and a waiting lane read it as
				// preempted, and --retry re-opens it.
				stepErr = fmt.Errorf("interrupted: %w", stepErr)
			}
			r.updateState(persistState, execState, func() {
				jobState.Steps[stepID] = "failed"
				jobState.Status = "failed"
				jobState.LastError = fmt.Sprintf("step %s: %v", stepID, stepErr)
				jobState.FinishedAt = time.Now().UTC().Format(time.RFC3339)
			})
			r.emitStepTerminal(job.ID, stepID, "failed")

			r.printStepFailure(job, step, view, stepDuration, stepErr, workingDir)
			if strings.EqualFold(step.OnFailure, "continue") {
				r.printStepContinuation()
				continue
			}

			jobFailed = true
			summary.addFailed()
			if r.Hooks != nil && r.Hooks.AfterJobTerminal != nil {
				r.Hooks.AfterJobTerminal(job.ID, false, jobState.LastError)
			}
			break
		}

		r.updateState(persistState, execState, func() {
			jobState.Steps[stepID] = "completed"
		})
		r.emitStepTerminal(job.ID, stepID, "completed")
		r.printStepSuccess(step, view, stepDuration)
	}

	if !r.DryRun {
		if finalizer, ok := r.Executor.(executor.JobFinalizer); ok {
			jobExecContext := baseExecContext
			jobExecContext.WorkDir = jobWorkingDir
			jobExecContext.JobEnv = executor.JobEnvironment(job.Env)
			jobExecContext.StepEnv = nil
			jobExecContext.SecretEnv = jobSecretEnv
			jobExecContext.Env = executor.MergeEnvironment(jobExecContext.BaseEnv, jobExecContext.JobEnv, jobSecretEnv)
			output, finalizeErr := finalizer.FinalizeJob(jobExecContext, job)
			output = r.Redactor.Filter(output)
			if strings.TrimSpace(output) != "" {
				if r.Verbose || finalizeErr != nil {
					r.printBlock("post-job logs", splitDisplayLines(output))
				} else {
					r.printInlineDetail("post-job logs", "(collapsed; use --verbose to expand)")
				}
			}
			if finalizeErr != nil {
				jobFailed = true
				r.updateState(persistState, execState, func() {
					jobState.Status = "failed"
					jobState.LastError = fmt.Sprintf("job finalizer: %v", finalizeErr)
					jobState.FinishedAt = time.Now().UTC().Format(time.RFC3339)
				})
				r.printFailureBlock(finalizeErr, output, jobWorkingDir)
				if r.Hooks != nil && r.Hooks.AfterJobTerminal != nil {
					r.Hooks.AfterJobTerminal(job.ID, false, jobState.LastError)
				}
			}
		}
	}

	// Materialize step (orun-secrets SEC6): after the job's steps succeed, deliver
	// the resolved secrets into the deployed application's native store. No second
	// resolve — it reuses jobSecretEnv (the values the job already resolved).
	// Failure is loud: the step fails and the run seals red (design §8.3).
	if !r.DryRun && !jobFailed && job.Materialize != nil {
		if matErr := r.materializeJobSecrets(job, jobSecretEnv); matErr != nil {
			jobFailed = true
			r.updateState(persistState, execState, func() {
				jobState.Status = "failed"
				jobState.LastError = fmt.Sprintf("materialize: %v", matErr)
				jobState.FinishedAt = time.Now().UTC().Format(time.RFC3339)
			})
			r.withPrintLock(func() {
				fmt.Fprintf(r.Stderr, "  %s %s: materialize failed: %v\n", ui.Red(r.Color, "✗"), job.ID, matErr)
			})
			summary.addFailed()
			if r.Hooks != nil && r.Hooks.AfterJobTerminal != nil {
				r.Hooks.AfterJobTerminal(job.ID, false, jobState.LastError)
			}
		}
	}

	// Job output secrets (SEC-JOB): after the job's steps succeed, publish the
	// values its steps wrote to the $ORUN_SECRET_OUTPUTS sink. Failure is loud:
	// a wiring value that silently failed to land breaks every consumer later.
	if !r.DryRun && !jobFailed {
		if pubErr := r.publishJobOutputSecrets(job); pubErr != nil {
			jobFailed = true
			r.updateState(persistState, execState, func() {
				jobState.Status = "failed"
				jobState.LastError = fmt.Sprintf("secret outputs: %v", pubErr)
				jobState.FinishedAt = time.Now().UTC().Format(time.RFC3339)
			})
			r.withPrintLock(func() {
				fmt.Fprintf(r.Stderr, "  %s %s: secret outputs failed: %v\n", ui.Red(r.Color, "✗"), job.ID, pubErr)
			})
			summary.addFailed()
			if r.Hooks != nil && r.Hooks.AfterJobTerminal != nil {
				r.Hooks.AfterJobTerminal(job.ID, false, jobState.LastError)
			}
		}
	}

	// What the job left in its declared caches becomes the machine's copy.
	if !r.DryRun && !jobFailed {
		r.saveDeclaredCaches(baseExecContext.Context, job, jobWorkingDir)
	}

	summary.addCacheHits(jobReport.cacheHits)
	summary.addLinks(jobReport.links)

	if jobState.Status != "failed" {
		r.updateState(persistState, execState, func() {
			jobState.Status = "completed"
			jobState.FinishedAt = time.Now().UTC().Format(time.RFC3339)
			jobState.LastError = ""
		})
		summary.addCompleted()
		r.printJobFooter(job, jobReport, true, time.Since(jobStartedAt))
		if r.Hooks != nil && r.Hooks.AfterJobTerminal != nil {
			r.Hooks.AfterJobTerminal(job.ID, true, "")
		}
	} else if !jobFailed {
		summary.addFailed()
		r.printJobFooter(job, jobReport, false, time.Since(jobStartedAt))
		if r.Hooks != nil && r.Hooks.AfterJobTerminal != nil {
			r.Hooks.AfterJobTerminal(job.ID, false, jobState.LastError)
		}
	} else {
		// A step failure printed its own block; the job is no longer in flight.
		if r.live != nil {
			r.live.RemoveRow(job.ID)
		}
		r.ghaFinishFailedJob(job, jobReport, time.Since(jobStartedAt))
	}

	return jobFailed
}

// targetJobs narrows jobs to the one --job names, when set.
func (r *Runner) targetJobs(jobs []model.PlanJob) []model.PlanJob {
	if r.JobID == "" {
		return jobs
	}
	for _, job := range jobs {
		if job.ID == r.JobID {
			return []model.PlanJob{job}
		}
	}
	return nil
}

func (r *Runner) filterJobs(jobs []model.PlanJob) []model.PlanJob {
	if len(r.FilterComponents) == 0 && r.FilterEnv == "" {
		return jobs
	}

	var filtered []model.PlanJob
	for _, job := range jobs {
		if r.FilterEnv != "" && job.Environment != r.FilterEnv {
			continue
		}
		if len(r.FilterComponents) > 0 {
			match := false
			for _, c := range r.FilterComponents {
				if job.Component == c {
					match = true
					break
				}
			}
			if !match {
				continue
			}
		}
		filtered = append(filtered, job)
	}
	return filtered
}

func (r *Runner) initComponentCounts(jobs []model.PlanJob) {
	r.componentJobTotal = make(map[string]int, len(jobs))
	r.componentFinished = make(map[string][]finishedJobEntry)
	for _, job := range jobs {
		if r.JobID != "" && job.ID != r.JobID {
			continue
		}
		key := strings.TrimSpace(job.Component)
		if key == "" {
			key = strings.TrimSpace(job.ID)
		}
		r.componentJobTotal[key]++
	}
}

func (r *Runner) updateState(persist bool, execState *execmodel.ExecState, update func()) {
	r.stateMu.Lock()
	if update != nil {
		update()
	}
	fireHook := persist && r.ExecID != ""
	r.stateMu.Unlock()

	// AfterStateUpdate runs OUTSIDE r.stateMu: observers (the object-model
	// working tree) call back into the runner — e.g. SnapshotState, which takes
	// r.stateMu — so firing under the lock would self-deadlock. The hook reads
	// already-persisted/snapshot state, so it does not need the lock held.
	if fireHook && r.Hooks != nil && r.Hooks.AfterStateUpdate != nil {
		r.Hooks.AfterStateUpdate()
	}
}

func (r *Runner) persistState(persist bool, execState *execmodel.ExecState) {
	r.updateState(persist, execState, nil)
}

// SnapshotState returns a deep copy of the runner's current in-memory ExecState,
// taken under the state lock. It lets observers (the object-model working tree)
// project live job/step progress without depending on the legacy on-disk
// state.json — the seam that lets the object-model run path stand on its own.
// Returns nil before Run has initialized state.
func (r *Runner) SnapshotState() *execmodel.ExecState {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if r.liveState == nil {
		return nil
	}
	out := &execmodel.ExecState{
		ExecID:       r.liveState.ExecID,
		PlanChecksum: r.liveState.PlanChecksum,
		Jobs:         make(map[string]*execmodel.JobState, len(r.liveState.Jobs)),
	}
	for id, js := range r.liveState.Jobs {
		if js == nil {
			out.Jobs[id] = nil
			continue
		}
		cp := *js
		if js.Steps != nil {
			cp.Steps = make(map[string]string, len(js.Steps))
			for k, v := range js.Steps {
				cp.Steps[k] = v
			}
		}
		if js.SecretProvenance != nil {
			cp.SecretProvenance = make([]execmodel.SecretResolution, len(js.SecretProvenance))
			copy(cp.SecretProvenance, js.SecretProvenance)
		}
		out.Jobs[id] = &cp
	}
	return out
}

func (r *Runner) printRunHeader(plan *model.Plan, jobs []model.PlanJob) {
	planLabel := strings.TrimSpace(plan.Metadata.Name)
	if planLabel == "" {
		planLabel = "plan"
	}
	planID := execmodel.PlanChecksumShort(plan)

	componentSet := map[string]struct{}{}
	for _, j := range jobs {
		c := strings.TrimSpace(j.Component)
		if c != "" {
			componentSet[c] = struct{}{}
		}
	}
	scopeParts := make([]string, 0, 5)
	if len(componentSet) > 0 {
		scopeParts = append(scopeParts, fmt.Sprintf("%d component%s", len(componentSet), pluralSuffix(len(componentSet))))
	}
	scopeParts = append(scopeParts, fmt.Sprintf("%d job%s", len(jobs), pluralSuffix(len(jobs))))
	if r.Concurrency > 1 {
		scopeParts = append(scopeParts, fmt.Sprintf("%d× parallel", r.Concurrency))
	}
	scopeParts = append(scopeParts, displayRunnerName(r.Executor.Name()))
	if env := singleEnvironment(jobs); env != "" {
		scopeParts = append(scopeParts, env)
	}

	r.withPrintLock(func() {
		fmt.Fprintf(r.Stdout, "\n%s %s\n",
			ui.BoldCyan(r.Color, "▲ orun"),
			ui.Bold(r.Color, planLabel),
		)
		subParts := []string{}
		if planID != "" {
			subParts = append(subParts, "Plan: "+planID)
		}
		if r.ExecID != "" && !r.DryRun {
			subParts = append(subParts, "Run: "+r.ExecID)
		}
		if r.JobID != "" {
			subParts = append(subParts, "Target: "+r.JobID)
		}
		if len(subParts) > 0 {
			fmt.Fprintln(r.Stdout, "  "+ui.Dim(r.Color, strings.Join(subParts, "  ·  ")))
		}
		fmt.Fprintln(r.Stdout, "  "+ui.Dim(r.Color, "Scope: "+strings.Join(scopeParts, " · ")))
		fmt.Fprintln(r.Stdout)
	})
}

// dashboardHeaderLines builds the sticky header rendered above the active
// section: a one-glance status legend plus a progress bar.
func (r *Runner) dashboardHeaderLines(totalJobs int, running int, summary *runSummary) []string {
	if summary == nil {
		return nil
	}
	snap := summary.snapshot()
	succeeded := snap.completed + snap.resumed
	failed := snap.failed
	queued := totalJobs - succeeded - failed - running
	if queued < 0 {
		queued = 0
	}

	parts := make([]string, 0, 4)
	parts = append(parts, fmt.Sprintf("%s %d succeeded", ui.Green(r.Color, "✓"), succeeded))
	parts = append(parts, fmt.Sprintf("%s %d running", ui.Cyan(r.Color, "●"), running))
	parts = append(parts, fmt.Sprintf("%s %d queued", ui.Dim(r.Color, "○"), queued))
	if failed > 0 {
		parts = append(parts, fmt.Sprintf("%s %d failed", ui.Red(r.Color, "✗"), failed))
	}

	pct := 0
	if totalJobs > 0 {
		pct = (succeeded + failed) * 100 / totalJobs
	}
	bar := ui.RenderProgressBar(pct, 32)

	return []string{
		"  " + ui.Dim(r.Color, "Status:   ") + strings.Join(parts, "  ·  "),
		"  " + ui.Dim(r.Color, "Progress: ") + bar + " " + fmt.Sprintf("%3d%%", pct),
	}
}

func (r *Runner) printTargetJobSummary(job model.PlanJob, execState *execmodel.ExecState) {
	status := "pending"
	if execState != nil {
		if st, ok := execState.Jobs[job.ID]; ok && st != nil && strings.TrimSpace(st.Status) != "" {
			status = st.Status
		}
	}

	fmt.Fprintln(r.Stdout, "\n"+ui.BoldCyan(r.Color, "Target job summary"))
	fmt.Fprintf(r.Stdout, "  ├─ id: %s\n", job.ID)
	fmt.Fprintf(r.Stdout, "  ├─ component: %s\n", job.Component)
	fmt.Fprintf(r.Stdout, "  ├─ environment: %s\n", job.Environment)
	fmt.Fprintf(r.Stdout, "  ├─ steps: %d\n", len(job.Steps))
	fmt.Fprintf(r.Stdout, "  ├─ dependencies: %d\n", len(job.DependsOn))
	fmt.Fprintf(r.Stdout, "  └─ state: %s\n", status)
}

func (r *Runner) printReadinessSnapshot(jobs []model.PlanJob, execState *execmodel.ExecState) {
	ready := 0
	waiting := 0
	resumed := 0
	waitingLines := make([]string, 0)
	resumedLines := make([]string, 0)
	for _, job := range jobs {
		if r.JobID != "" && job.ID != r.JobID {
			continue
		}

		jobState := execState.Jobs[job.ID]
		if jobState != nil && jobState.Status == "completed" {
			resumed++
			resumedLines = append(resumedLines, fmt.Sprintf("%s reused previous run", jobDisplayName(job)))
			continue
		}

		unmet := unresolvedDependencies(job, execState)
		if len(unmet) > 0 {
			waiting++
			waitingLines = append(waitingLines, fmt.Sprintf("%s waiting on %s", jobDisplayName(job), strings.Join(unmet, ", ")))
			continue
		}

		ready++
	}
	r.withPrintLock(func() {
		fmt.Fprintf(r.Stdout, "%-12s %d ready", ui.Dim(r.Color, "State"), ready)
		if resumed > 0 {
			fmt.Fprintf(r.Stdout, " · %d resumed", resumed)
		}
		if waiting > 0 {
			fmt.Fprintf(r.Stdout, " · %d waiting", waiting)
		}
		fmt.Fprintln(r.Stdout)
		for _, line := range waitingLines {
			fmt.Fprintf(r.Stdout, "  %s %s\n", ui.Yellow(r.Color, "⏳"), line)
		}
		for _, line := range resumedLines {
			fmt.Fprintf(r.Stdout, "  %s %s\n", ui.Cyan(r.Color, "⚡"), line)
		}
		fmt.Fprintln(r.Stdout)
	})
}

func (r *Runner) printWaiting(job model.PlanJob, unmet []string, execState *execmodel.ExecState) {
	dependencies := make([]string, 0, len(unmet))
	for _, dep := range unmet {
		status := "pending"
		if depState, ok := execState.Jobs[dep]; ok && depState != nil && depState.Status != "" {
			status = depState.Status
		}
		dependencies = append(dependencies, fmt.Sprintf("%s (%s)", dep, status))
	}
	if r.live != nil {
		r.live.Print(fmt.Sprintf("    %s %s  %s",
			ui.Yellow(r.Color, "⏳"),
			ui.Bold(r.Color, shortJobName(job)),
			ui.Dim(r.Color, "waiting on "+strings.Join(dependencies, ", ")),
		))
		return
	}
	r.withPrintLock(func() {
		fmt.Fprintf(r.Stdout, "%s %-22s waiting on %s\n", ui.Yellow(r.Color, "⏳"), ui.Bold(r.Color, jobDisplayName(job)), strings.Join(dependencies, ", "))
	})
}

func singleEnvironment(jobs []model.PlanJob) string {
	if len(jobs) == 0 {
		return ""
	}
	env := strings.TrimSpace(jobs[0].Environment)
	if env == "" {
		return ""
	}
	for _, job := range jobs[1:] {
		if strings.TrimSpace(job.Environment) != env {
			return ""
		}
	}
	return env
}

func normalizeStepPhase(phase string) string {
	p := strings.TrimSpace(strings.ToLower(phase))
	if p == "" {
		return "main"
	}
	return p
}

func (r *Runner) resolveStateFile(plan *model.Plan) string {
	return filepath.Join(r.WorkDir, ".orun-state.json")
}

func ensureJobState(execState *execmodel.ExecState, job model.PlanJob) *execmodel.JobState {
	jobState, exists := execState.Jobs[job.ID]
	if !exists || jobState == nil {
		jobState = &execmodel.JobState{
			Status: "pending",
			Steps:  map[string]string{},
		}
		execState.Jobs[job.ID] = jobState
	}
	if jobState.Steps == nil {
		jobState.Steps = map[string]string{}
	}

	for _, step := range job.Steps {
		stepID := stepIdentifier(step)
		if _, ok := jobState.Steps[stepID]; !ok {
			jobState.Steps[stepID] = "pending"
		}
	}

	return jobState
}

func stepIdentifier(step model.PlanStep) string {
	if strings.TrimSpace(step.ID) != "" {
		return strings.TrimSpace(step.ID)
	}
	if strings.TrimSpace(step.Name) != "" {
		return strings.TrimSpace(step.Name)
	}
	if strings.TrimSpace(step.Use) != "" {
		return strings.TrimSpace(step.Use)
	}
	return "unnamed-step"
}

func unresolvedDependencies(job model.PlanJob, execState *execmodel.ExecState) []string {
	missing := make([]string, 0)
	for _, dep := range job.DependsOn {
		depState, exists := execState.Jobs[dep]
		if !exists || depState == nil || depState.Status != "completed" {
			missing = append(missing, dep)
		}
	}
	return missing
}

func (r *Runner) shouldIsolate() bool {
	switch r.Isolation {
	case IsolationNone:
		return false
	case IsolationWorkspace, IsolationComponent:
		return true
	default:
		return r.Concurrency > 1
	}
}

// stagingMode is how a staged tree is built: the whole tree, or the job's
// directory with the rest linked (IsolationComponent).
func (r *Runner) stagingMode() IsolationMode {
	if r.Isolation == IsolationComponent {
		return IsolationComponent
	}
	return IsolationWorkspace
}

// leadingLaneSteps is the length of the job's prelude: the steps that run in
// the shared tree before the job's private tree is staged. It ends at the
// last leading lane-scoped step; the `use:` steps before it (setup-node,
// setup-pnpm) belong to the prelude too, since the install they set up for
// runs there, and an action touches the tool cache, not the tree (they are
// shared across the lane's jobs when the executor can hand their exports
// over; see laneSetup). The
// planner guarantees no lane-scoped step follows a job-scoped run step. A
// job with no lane-scoped step has no prelude: it is staged before its
// first step, as before.
func leadingLaneSteps(job model.PlanJob) int {
	n := 0
	for i, s := range job.Steps {
		switch {
		case s.Scope == model.StepScopeLane:
			n = i + 1
		case s.Use != "":
			continue
		default:
			return n
		}
	}
	return n
}

// importStepExports applies the exports of a setup action another job ran to
// this job, through the executor, under the step's own exec context.
func (r *Runner) importStepExports(sharer executor.ExportSharer, baseExecContext executor.ExecContext, job model.PlanJob, step model.PlanStep, workingDir string, jobSecretEnv map[string]string, exports executor.StepExports) error {
	execContext, cancel, err := r.stepExecContext(baseExecContext, job, step, workingDir, jobSecretEnv)
	if err != nil {
		cancel()
		return err
	}
	defer cancel()
	return sharer.ImportStepExports(execContext, job, step, exports)
}

// MarkMemoized records that the backend served the job from a prior result
// with this digest; the BeforeJob hook calls it before skipping the job.
func (r *Runner) MarkMemoized(jobID, digest string) {
	r.memoizedMu.Lock()
	defer r.memoizedMu.Unlock()
	if r.memoized == nil {
		r.memoized = map[string]string{}
	}
	r.memoized[jobID] = digest
}

func (r *Runner) memoizedDigest(jobID string) (string, bool) {
	r.memoizedMu.Lock()
	defer r.memoizedMu.Unlock()
	digest, ok := r.memoized[jobID]
	return digest, ok
}

// resolveWorkingDirAt computes a job's working directory anchored at the given
// base (typically a per-job staged workspace root). Mirrors resolveWorkingDir
// semantics but ignores r.WorkDir / r.UseWorkDirOverride — the caller has
// already decided to redirect everything under base.
func resolveWorkingDirAt(base, path string) string {
	if path == "" || path == "./" {
		return base
	}
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(base, path)
}

func (r *Runner) resolveWorkingDir(path string) string {
	if r.UseWorkDirOverride {
		if filepath.IsAbs(r.WorkDir) {
			return r.WorkDir
		}
		base, err := filepath.Abs(r.WorkDir)
		if err == nil {
			return base
		}
		return r.WorkDir
	}

	if path == "" || path == "./" {
		return r.WorkDir
	}

	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(r.WorkDir, path)
}

func (r *Runner) resolveWorkspaceDir() (string, error) {
	workspaceDir := r.WorkDir
	if strings.TrimSpace(workspaceDir) == "" {
		workspaceDir = "."
	}
	resolved, err := filepath.Abs(workspaceDir)
	if err != nil {
		return "", fmt.Errorf("resolve workspace directory %s: %w", workspaceDir, err)
	}
	return resolved, nil
}

func (r *Runner) resolveRetryCount(job model.PlanJob, step model.PlanStep) int {
	if step.Retry > 0 {
		return step.Retry
	}
	if job.Retries > 0 {
		return job.Retries
	}
	return 0
}

func (r *Runner) resolveTimeout(job model.PlanJob, step model.PlanStep) string {
	if strings.TrimSpace(step.Timeout) != "" {
		return strings.TrimSpace(step.Timeout)
	}
	if strings.TrimSpace(job.Timeout) != "" {
		return strings.TrimSpace(job.Timeout)
	}
	return strings.TrimSpace(r.DefaultTimeout)
}

// RecordSecretProvenance stores the value-free resolve provenance for a job so
// the runner can seal it onto the job's ExecState record (Invariant 6). The
// remote resolver calls this with the metadata half of the resolve response;
// the value half never reaches here. A copy is stored so the caller may reuse
// its slice.
func (r *Runner) RecordSecretProvenance(jobID string, res []execmodel.SecretResolution) {
	if jobID == "" || len(res) == 0 {
		return
	}
	r.secretMu.Lock()
	defer r.secretMu.Unlock()
	if r.secretProvenance == nil {
		r.secretProvenance = make(map[string][]execmodel.SecretResolution)
	}
	cp := make([]execmodel.SecretResolution, len(res))
	copy(cp, res)
	r.secretProvenance[jobID] = cp
}

// secretProvenanceFor returns a copy of the recorded provenance for a job (nil
// when none was recorded).
func (r *Runner) secretProvenanceFor(jobID string) []execmodel.SecretResolution {
	r.secretMu.Lock()
	defer r.secretMu.Unlock()
	src := r.secretProvenance[jobID]
	if len(src) == 0 {
		return nil
	}
	cp := make([]execmodel.SecretResolution, len(src))
	copy(cp, src)
	return cp
}

// resolveJobSecrets resolves the job's secret references through the
// ResolveJobSecrets hook (fail-closed: no hook wired means references cannot
// be satisfied) and registers every value with the redactor BEFORE any step
// that could echo it runs.
func (r *Runner) resolveJobSecrets(job model.PlanJob) (map[string]string, error) {
	if r.Hooks == nil || r.Hooks.ResolveJobSecrets == nil {
		return nil, fmt.Errorf("job declares %d secret reference(s) but no secret resolver is configured — run against an Orun Cloud backend (orun auth login) or provide ORUN_SECRET_<KEY> overrides for a local run", len(job.SecretRefs))
	}
	resolved, err := r.Hooks.ResolveJobSecrets(job.ID, job.SecretRefs)
	if err != nil {
		return nil, err
	}
	for _, ref := range job.SecretRefs {
		if _, ok := resolved[ref.AsEnv]; !ok {
			// An optional (best-effort) reference may simply not exist yet —
			// the wire-now-seed-later shape. Skipped: no env var, no failure.
			if ref.Optional {
				continue
			}
			return nil, fmt.Errorf("secret resolver returned no value for %s", ref.AsEnv)
		}
	}
	if r.Redactor != nil {
		values := make([]string, 0, len(resolved))
		for _, v := range resolved {
			values = append(values, v)
		}
		r.Redactor.Add(values...)
	}
	return resolved, nil
}

// materializeJobSecrets delivers the job's materialize secrets into the target
// application's native store after the deploy step succeeds (specs/orun-secrets/
// runner-integration.md §6). It reuses the already-resolved jobSecretEnv (no
// second resolve). Every value is already registered with the redactor.
// Failure is loud: a missing resolved key, an unknown target, or any Put error
// fails the step (the caller seals the run red). On partial failure the keys
// that already converged are reported alongside the one that failed; re-running
// is idempotent (Put overwrites by key). Sync provenance is recorded per key,
// best-effort — a record failure warns but never undoes a written value.
func (r *Runner) materializeJobSecrets(job model.PlanJob, jobSecretEnv map[string]string) error {
	mat := job.Materialize
	if mat == nil || len(mat.Secrets) == 0 {
		return nil
	}
	if r.MaterializeAdapters == nil {
		return fmt.Errorf("job declares materialize target %q but no materialize adapters are configured (run against a cloud with credentials)", mat.Target)
	}
	adapter, ok := r.MaterializeAdapters.Lookup(mat.Target)
	if !ok {
		return r.MaterializeAdapters.UnknownTargetError(mat.Target)
	}

	target := r.materializeTargetBinding(job)
	// Map the injected env name → its secret KEY (for provenance) and the KEY →
	// resolved version (from the sealed resolve, SEC4). Neither carries a value.
	asEnvToKey := make(map[string]string, len(job.SecretRefs))
	for _, ref := range job.SecretRefs {
		if parsed, perr := secretref.Parse(ref.Ref); perr == nil {
			asEnvToKey[ref.AsEnv] = parsed.Key
		}
	}
	keyToVersion := make(map[string]int)
	for _, p := range r.secretProvenanceFor(job.ID) {
		keyToVersion[p.Key] = p.Version
	}

	ctx := context.Background()
	var converged []string
	for _, name := range mat.Secrets {
		value, ok := jobSecretEnv[name]
		if !ok {
			return fmt.Errorf("materialize secret %q was not resolved for this job (converged: %v)", name, converged)
		}
		if err := adapter.Put(ctx, target, name, value); err != nil {
			// Value redacted: neither the adapter nor this error path echoes it.
			return fmt.Errorf("materialize %q → %s failed: %w (converged: %v)", name, mat.Target, err, converged)
		}
		converged = append(converged, name)

		// Record provenance (best-effort). secretKey is the underlying secret KEY
		// (falling back to the injected name if the ref was not parseable).
		if r.MaterializeSyncRecorder != nil {
			secretKey := asEnvToKey[name]
			if secretKey == "" {
				secretKey = name
			}
			rec := materialize.SyncRecord{
				SecretKey: secretKey,
				Version:   keyToVersion[secretKey],
				Target:    mat.Target,
				EntityRef: target.EntityRef,
				RunID:     r.ExecID,
			}
			if err := r.MaterializeSyncRecorder(ctx, rec); err != nil {
				fmt.Fprintf(r.Stderr, "  %s materialize sync-record for %s failed (value written, provenance not recorded): %v\n",
					ui.Yellow(r.Color, "⚠"), secretKey, err)
			}
		}
	}

	fmt.Fprintf(r.Stderr, "  %s materialized %d secret(s) → %s\n",
		ui.Green(r.Color, "✓"), len(converged), mat.Target)
	return nil
}

// materializeTargetBinding derives the adapter target for a job. The Worker
// script name is derived from the deploy job — a parameter or label the deploy
// exposes — never a free-form endpoint (the admission bar,
// runner-integration.md §6). TODO(SM6/catalog): firm this up by deriving the
// script name and entity ref from the provisioned catalog entity; until then a
// job may pin the script via parameters.scriptName / a label, else the
// component name is used, and the entity ref falls back to the component/env
// identity.
func (r *Runner) materializeTargetBinding(job model.PlanJob) materialize.TargetBinding {
	script := ""
	if v, ok := job.Parameters["scriptName"].(string); ok {
		script = strings.TrimSpace(v)
	}
	if script == "" {
		if v, ok := job.Labels["orun.io/worker-script"]; ok {
			script = strings.TrimSpace(v)
		}
	}
	if script == "" {
		script = job.Component
	}
	entityRef := job.Component
	if job.Environment != "" {
		entityRef = fmt.Sprintf("component:%s@%s", job.Component, job.Environment)
	}
	return materialize.TargetBinding{ScriptName: script, EntityRef: entityRef}
}

func (r *Runner) stepExecContext(base executor.ExecContext, job model.PlanJob, step model.PlanStep, workingDir string, secretEnv map[string]string) (executor.ExecContext, func(), error) {
	stepContext := base.Context
	if stepContext == nil {
		stepContext = context.Background()
	}

	cancel := func() {}
	if timeoutValue := r.resolveTimeout(job, step); timeoutValue != "" {
		duration, err := time.ParseDuration(timeoutValue)
		if err != nil {
			return executor.ExecContext{}, cancel, fmt.Errorf("invalid timeout %q for job %s step %s: %w", timeoutValue, job.ID, stepIdentifier(step), err)
		}
		stepContext, cancel = context.WithTimeout(stepContext, duration)
	}

	execContext := base
	execContext.Context = stepContext
	execContext.JobEnv = executor.JobEnvironment(job.Env)
	// Inject job-level runtime IDs so steps can reference the current job.
	jobRuntimeEnv := map[string]string{
		"ORUN_JOB_ID":      job.ID,
		"ORUN_JOB_UID":     job.UID,
		"ORUN_JOB_RUN_ID":  r.ExecID + "/" + job.UID,
		"ORUN_ENVIRONMENT": job.Environment,
		"ORUN_COMPONENT":   job.Component,
	}
	execContext.JobEnv = executor.MergeEnvironment(execContext.JobEnv, jobRuntimeEnv)
	// Terraform HTTP state backend (SB1, de-AWS): when a backend-env provider is
	// wired (remote runs), every step gets the TF_HTTP_* set addressing THIS
	// job's (component, environment) state on the platform — terraform's
	// `backend "http"` reads them directly, so compositions need no
	// -backend-config plumbing and no AWS credentials step.
	if r.TfBackendEnv != nil && job.Component != "" && job.Environment != "" {
		if tfEnv := r.TfBackendEnv(stepContext, job.Component, job.Environment); len(tfEnv) > 0 {
			execContext.JobEnv = executor.MergeEnvironment(execContext.JobEnv, tfEnv)
		}
	}
	// Job output secrets (SEC-JOB): jobs that declare publishable keys get the
	// sink path — steps append KEY=value / KEY<<DELIM entries; the runner
	// parses, allow-lists, redacts, and publishes after the job succeeds.
	if len(jobSecretOutputKeys(job)) > 0 {
		execContext.JobEnv = executor.MergeEnvironment(execContext.JobEnv, map[string]string{
			"ORUN_SECRET_OUTPUTS": r.jobSecretOutputsSinkPath(job),
		})
	}
	execContext.StepEnv = executor.JobEnvironment(step.Env)
	execContext.SecretEnv = secretEnv
	// workingDir is the step's directory, already resolved by the caller
	// against the job's directory (the only place a step's
	// `working-directory` is applied). Applying it here again joined a
	// relative value twice: `../..` from apps/x reached the parent of the
	// repository, and the first composition to use one failed with "No
	// package.json found in /home".
	execContext.WorkDir = workingDir
	// Secret env is the highest-precedence layer and lives only in this
	// context (never in job.Env, the plan, or persisted state).
	execContext.Env = executor.MergeEnvironment(execContext.BaseEnv, execContext.JobEnv, execContext.StepEnv, secretEnv)
	return execContext, cancel, nil
}

func (r *Runner) resolveStepWorkingDir(baseWorkingDir, stepWorkingDir string) string {
	resolved := strings.TrimSpace(stepWorkingDir)
	if resolved == "" {
		return baseWorkingDir
	}
	if filepath.IsAbs(resolved) {
		return resolved
	}
	return filepath.Join(baseWorkingDir, resolved)
}

func (r *Runner) printPhaseHeader(phase string) {
	title := "Phase"
	switch phase {
	case "pre":
		title = "Pre-steps"
	case "post":
		title = "Post-steps"
	}

	fmt.Fprintf(r.Stdout, "\n  %s %s\n", ui.Cyan(r.Color, "◦"), ui.Cyan(r.Color, title))
}

func (r *Runner) printJobHeader(job model.PlanJob, execState *execmodel.ExecState) {
	if r.inGHA() {
		r.ghaPrintJobHeader(job, execState)
		return
	}
	r.emitGroupHeader(job)
	if r.Verbose {
		r.withPrintLock(func() {
			fmt.Fprintf(r.Stdout, "\n%s Job %s\n", ui.Cyan(r.Color, "╭─"), ui.Bold(r.Color, job.ID))
			fmt.Fprintf(r.Stdout, "│ component: %s   env: %s\n", job.Component, job.Environment)
		})
		return
	}
	if r.live != nil {
		group := strings.TrimSpace(job.Component)
		short := shortJobName(job)
		if group == "" {
			group = short
		}
		envLabel := strings.TrimSpace(job.Environment)
		var label string
		if envLabel != "" && r.groupMultiEnv {
			label = fmt.Sprintf("%s  %s  %s",
				ui.Bold(r.Color, envLabel),
				ui.Dim(r.Color, short),
				ui.Dim(r.Color, "starting..."))
		} else {
			label = fmt.Sprintf("%s  %s",
				ui.Bold(r.Color, short),
				ui.Dim(r.Color, "starting..."))
		}
		r.live.SetRowDetail(job.ID, group, label, "")
	}
}

func (r *Runner) printFailureBlock(err error, output, workingDir string) {
	r.withPrintLock(func() {
		fmt.Fprintf(r.Stdout, "  │    %s failed: %s\n", ui.Red(r.Color, "✗"), ui.Red(r.Color, summarizeExecError(err)))
		if hint := stepFailureHint(err, workingDir); hint != "" {
			fmt.Fprintf(r.Stdout, "  │    %s %s\n", ui.Yellow(r.Color, "hint:"), hint)
		}
	})
}

func summarizeExecError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "command timed out"
	}
	if errors.Is(err, context.Canceled) {
		return "command canceled"
	}

	if exitErr, ok := err.(*exec.ExitError); ok {
		return fmt.Sprintf("command exited with code %d", exitErr.ExitCode())
	}

	return err.Error()
}

// stepExitCode reports the command's exit status when the failure carries one.
//
// A timeout, a cancellation or a substitution error is a real failure with NO
// exit code, and reporting 0 for those would say "succeeded cleanly" — so the
// bool is the answer, not a sentinel.
func stepExitCode(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), true
	}
	return 0, false
}

func stepFailureHint(err error, workingDir string) string {
	if err == nil {
		return ""
	}

	combined := strings.ToLower(err.Error())
	if strings.Contains(combined, "no such file or directory") {
		return fmt.Sprintf("file/path not found from cwd %s. Verify component path, relative file paths, or set --workdir to override globally", workingDir)
	}

	if strings.Contains(combined, "permission denied") {
		return "permission denied. Verify executable permissions and access to the target directory"
	}

	if strings.Contains(combined, "command timed out") || strings.Contains(combined, "context deadline exceeded") {
		return "command exceeded its configured timeout. Increase step.timeout or job.timeout if the runtime is expected to take longer"
	}

	if strings.Contains(combined, "unable to find image") || strings.Contains(combined, "pull access denied") {
		return "docker image could not be pulled. Set job.runsOn to a valid container image when using --runner docker"
	}

	if strings.Contains(combined, "executable file not found") || strings.Contains(combined, "command not found") {
		return "required CLI is not available in this runner environment"
	}

	return ""
}

func topologicalOrder(jobs []model.PlanJob) ([]model.PlanJob, error) {
	jobsByID := make(map[string]model.PlanJob, len(jobs))
	inDegree := make(map[string]int, len(jobs))
	dependents := make(map[string][]string, len(jobs))

	for _, job := range jobs {
		jobsByID[job.ID] = job
		inDegree[job.ID] = 0
		dependents[job.ID] = []string{}
	}

	for _, job := range jobs {
		for _, dep := range job.DependsOn {
			if _, exists := jobsByID[dep]; !exists {
				return nil, fmt.Errorf("job %s depends on unknown job %s", job.ID, dep)
			}
			inDegree[job.ID]++
			dependents[dep] = append(dependents[dep], job.ID)
		}
	}

	queue := make([]string, 0)
	for id, deg := range inDegree {
		if deg == 0 {
			queue = append(queue, id)
		}
	}
	sort.Strings(queue)

	ordered := make([]model.PlanJob, 0, len(jobs))
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		ordered = append(ordered, jobsByID[current])

		for _, dep := range dependents[current] {
			inDegree[dep]--
			if inDegree[dep] == 0 {
				queue = append(queue, dep)
			}
		}
		sort.Strings(queue)
	}

	if len(ordered) != len(jobs) {
		return nil, fmt.Errorf("cycle detected in plan jobs")
	}

	return ordered, nil
}

func findJobByID(jobs []model.PlanJob, jobID string) (model.PlanJob, error) {
	for _, job := range jobs {
		if job.ID == jobID {
			return job, nil
		}
	}
	return model.PlanJob{}, fmt.Errorf("job not found: %s", jobID)
}
