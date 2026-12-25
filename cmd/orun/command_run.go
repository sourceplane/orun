package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sourceplane/orun/internal/configsurface"
	"github.com/sourceplane/orun/internal/execmodel"
	"github.com/sourceplane/orun/internal/executor"
	"github.com/sourceplane/orun/internal/ghchecks"
	"github.com/sourceplane/orun/internal/model"
	"github.com/sourceplane/orun/internal/objrun"
	"github.com/sourceplane/orun/internal/redact"
	"github.com/sourceplane/orun/internal/remotestate"
	"github.com/sourceplane/orun/internal/remotestate/logpipe"
	"github.com/sourceplane/orun/internal/runner"
	"github.com/sourceplane/orun/internal/sourcectx"
	"github.com/sourceplane/orun/internal/sourcedigest"
	"github.com/sourceplane/orun/internal/statebackend"
	"github.com/sourceplane/orun/internal/ui"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var (
	runPlanRef             string
	runResolvedRevisionArg string
	runRevision            string // --revision <key>: run a specific PlanRevision
	runDryRun              bool
	runVerbose             bool
	runWorkDir             string
	runUseWorkDirOverride  bool
	runJobID               string
	runLaneID              string
	// runLaneJobs are the selected lane's jobs (nil without --lane, or when
	// --lane fell back to --job on a lane-less plan).
	runLaneJobs             []string
	runRetry                bool
	runRunner               string
	runGHACompat            bool
	runExecID               string
	runConcurrency          int
	runComponentConcurrency int
	runComponent            []string
	runEnv                  string
	runAllEnvs              bool
	runJSON                 bool
	runIsolation            string
	runKeepWorkspaces       bool
	runRefreshActions       bool
	runBackground           bool
	// Remote state flags
	runRemoteState bool
	runLocal       bool
	runBackendURL  string
	runOrg         string
	runProject     string
)

var runCmd = &cobra.Command{
	Use:           "run [component|planhash]",
	Short:         "Run a plan",
	Long:          "Run the jobs in a plan with concise live progress.\n\nPass a component name to scope to that component — a fresh plan is generated and run immediately.\nPass a plan hash (or name) to run a specific saved plan.\nOmit the argument to generate and run a full fresh plan.\n\nUse --changed to limit the generated plan to changed components only.\nUse --dry-run to preview without executing.",
	SilenceErrors: true,
	SilenceUsage:  true,
	Args:          cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		runUseWorkDirOverride = cmd.Flags().Changed("workdir")
		if len(args) > 0 {
			runPlanRef = args[0]
		}
		return runPlan()
	},
}

func registerRunCommand(root *cobra.Command) {
	root.AddCommand(runCmd)
	registerRunInitCommand(runCmd)

	runCmd.Flags().StringVarP(&runPlanRef, "plan", "p", "", "Plan reference: file path, name, or checksum prefix (deprecated: use positional argument)")

	// Plan generation flags — used when no planhash argument is given
	runCmd.Flags().BoolVar(&changedOnly, "changed", false, "Generate plan with only changed components (requires git)")
	runCmd.Flags().StringVar(&baseBranch, "base", "", "Base ref for changed detection (default: main)")
	runCmd.Flags().StringVar(&headRef, "head", "", "Head ref for changed detection (default: HEAD)")
	runCmd.Flags().StringSliceVar(&changedFiles, "files", nil, "Comma-separated changed files (overrides git diff calculation)")
	runCmd.Flags().BoolVar(&uncommitted, "uncommitted", false, "Use only uncommitted changes")
	runCmd.Flags().BoolVar(&untracked, "untracked", false, "Use only untracked files")
	runCmd.Flags().BoolVar(&explainChanged, "explain", false, "Show how --changed refs were resolved")
	runCmd.Flags().StringVar(&intentImpact, "intent-impact", "watch", "How global intent changes affect components (all/watch/none)")
	runCmd.Flags().BoolVar(&runDryRun, "dry-run", false, "Preview the run without executing jobs")
	runCmd.Flags().BoolVar(&runVerbose, "verbose", false, "Expand step commands and raw logs inline")
	runCmd.Flags().StringVar(&runWorkDir, "workdir", ".", "Override working directory for all jobs")
	runCmd.Flags().StringVar(&runJobID, "job", "", "Run only a specific job (matches plan job ID or prefix)")
	runCmd.Flags().StringVar(&runJobID, "job-id", "", "Run only a specific job ID (deprecated: use --job)")
	runCmd.Flags().StringVar(&runLaneID, "lane", "", "Run only the jobs of one lane (plan.lanes); on a plan without lanes, the same as --job")
	runCmd.Flags().BoolVar(&runRetry, "retry", false, "Re-open the selected --job, or the selected --lane's failed jobs, before running")
	runCmd.Flags().StringVar(&runRunner, "runner", "", "Execution backend: local, github-actions, docker")
	runCmd.Flags().BoolVar(&runGHACompat, "gha", false, "Enable GitHub Actions compatibility mode")
	runCmd.Flags().StringVar(&runExecID, "exec-id", "", "Execution ID (for resume or CI). Auto-generated if not set")
	runCmd.Flags().IntVar(&runConcurrency, "concurrency", 0, "Override plan concurrency (0 = use plan value)")
	runCmd.Flags().IntVar(&runComponentConcurrency, "component-concurrency", 0, "Max number of components with jobs in flight at once (0 = no cap). Set it to keep a terminal run's output grouped by component.")
	runCmd.Flags().StringArrayVar(&runComponent, "component", nil, "Filter jobs by component (repeatable)")
	runCmd.Flags().StringVarP(&runEnv, "env", "e", "", "Filter jobs by environment (comma-separated)")
	runCmd.Flags().BoolVar(&runAllEnvs, "all-envs", false, "Run all environments explicitly (mutually exclusive with --env)")
	runCmd.Flags().BoolVar(&runJSON, "json", false, "Output in JSON format")
	runCmd.Flags().StringVar(&runIsolation, "isolation", "auto", "Per-job workspace isolation: auto (on when concurrency>1), workspace (always on), component (always on; copy only the job's directory, link the rest), none (legacy shared tree)")
	runCmd.Flags().BoolVar(&runKeepWorkspaces, "keep-workspaces", false, "Don't delete per-job staged workspaces after the run (debug)")
	runCmd.Flags().BoolVar(&runRefreshActions, "refresh-actions", false, "Resolve every action's tag or branch against GitHub this run, instead of trusting the version resolved earlier (or set ORUN_REFRESH_ACTIONS=1)")
	runCmd.Flags().BoolVar(&runBackground, "background", false, "Run the plan detached and return immediately. Track via 'orun status --watch'")

	runCmd.Flags().BoolVar(&runRemoteState, "remote-state", false, "Use Orunbase for distributed run coordination (sets ORUN_REMOTE_STATE=true)")
	runCmd.Flags().BoolVar(&runLocal, "local", false, "Force local filesystem state for this run, overriding remote-state config/flags (the escape hatch when the backend is down)")
	runCmd.Flags().StringVar(&runBackendURL, "backend-url", "", "Backend URL for remote state (or set ORUN_BACKEND_URL)")
	runCmd.Flags().StringVar(&runOrg, "workspace", "", "Workspace scope for remote state (overrides the linked workspace; or set ORUN_WORKSPACE)")
	runCmd.Flags().StringVar(&runOrg, "org", "", "Alias of --workspace (legacy spelling; or set ORUN_ORG)")
	runCmd.Flags().StringVar(&runProject, "project", "", "Advanced: override the project scope (default project = repo; or set ORUN_PROJECT)")

	// --revision short-circuits the seven-branch resolver in
	// internal/revision.ResolveRevision (cli-surface.md §2.3). When set,
	// the value is passed verbatim to the resolver — a "rev-…" prefix
	// dispatches branch 3, a named-ref alias dispatches branch 4, and
	// `latest`/empty dispatches branch 1.
	runCmd.Flags().StringVar(&runRevision, "revision", "", "Execute the named PlanRevision (skips resolution chain)")

	runCmd.Flags().StringVar(&artifactBackend, "artifact", "", "Artifact backend for upload (e.g. github)")

	_ = runCmd.Flags().MarkDeprecated("job-id", "use --job instead")

	runCmd.MarkFlagsMutuallyExclusive("lane", "job")

	// env-scoping (Z model): --env and --all-envs are mutually exclusive.
	runCmd.MarkFlagsMutuallyExclusive("env", "all-envs")
}

// resolveEffectiveWorkDir returns the working directory to use for the runner.
// When no explicit --workdir override is set, it prefers intentRootDir (the
// project root where intent.yaml lives) over "." so that component-relative
// paths in the plan resolve correctly regardless of where the CLI is invoked.
func resolveEffectiveWorkDir(useOverride bool, workDir, intentRootDir string) string {
	if useOverride {
		return workDir
	}
	if workDir != "." {
		return workDir
	}
	if intentRootDir != "" {
		return intentRootDir
	}
	if abs, err := filepath.Abs(workDir); err == nil {
		return abs
	}
	return workDir
}

// isRemoteStateActive returns true when remote state should be used based on
// flag > ORUN_REMOTE_STATE > intent.execution.state.mode resolution.
func isRemoteStateActive(intent *model.Intent) bool {
	// --local is the explicit escape hatch: force local state for this run even
	// when remote is configured/requested. No silent fallback ever happens — the
	// user must ask for local.
	if runLocal {
		return false
	}
	return remoteStateRequested(intent)
}

// remoteStateRequested reports whether remote state was asked for (flag, env, or
// intent), ignoring the --local override. Used to decide whether --local is
// actually bypassing anything.
func remoteStateRequested(intent *model.Intent) bool {
	if runRemoteState {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv(remoteStateEnvVar)), "true") {
		return true
	}
	if intent != nil && strings.EqualFold(strings.TrimSpace(intent.Execution.State.Mode), "remote") {
		return true
	}
	return false
}

// resolveBackendURL returns the backend URL from flag > env > intent.
func resolveBackendURL(intent *model.Intent) string {
	return resolveBackendURLWithConfig(intent, runBackendURL)
}

func runPlan() error {
	if runGHACompat && executor.NormalizeRunnerName(runRunner) != "" && executor.NormalizeRunnerName(runRunner) != "github-actions" {
		return fmt.Errorf("--gha cannot be combined with --runner %q", runRunner)
	}

	// Resolve plan reference (from the object-model revision graph).
	plan, err := resolveAndLoadPlan()
	if err != nil {
		return err
	}

	// Load intent to check execution.state config (best-effort).
	var loadedIntent *model.Intent
	if intentFile != "" {
		if si, _, loadErr := loadResolvedIntentFile(intentFile); loadErr == nil {
			loadedIntent = si
		}
	}

	remoteActive := isRemoteStateActive(loadedIntent)
	// Surface the escape hatch when --local is overriding an otherwise-remote run,
	// so it's clear shared state is intentionally bypassed (not silently lost).
	if runLocal && remoteStateRequested(loadedIntent) {
		fmt.Fprintf(os.Stderr, "%s --local: bypassing remote state; this run uses local filesystem state only\n",
			ui.Yellow(ui.ColorEnabledForWriter(os.Stderr), "○"))
	}
	backendURL := resolveBackendURL(loadedIntent)

	if remoteActive && backendURL == "" {
		return fmt.Errorf("--remote-state requires --backend-url or ORUN_BACKEND_URL (or intent.yaml execution.state.backendUrl)")
	}

	runnerName := resolveRunnerName(runRunner)
	if runGHACompat {
		runnerName = "github-actions"
	} else if shouldAutoUseGitHubActions(runRunner, plan) {
		runnerName = "github-actions"
	}
	runtime := runtimeContextForRunner(runnerName)
	if runRefreshActions {
		_ = os.Setenv("ORUN_REFRESH_ACTIONS", "1")
	}
	selectedExecutor, err := executor.Get(runnerName)
	if err != nil {
		return err
	}

	// When intent auto-discovery failed (intentRoot is empty), recover it from
	// the plan's embedded workDir. This handles the common GHA case where the
	// intent lives in a repo subdirectory and orun run is invoked from the
	// workspace root (where walking upward doesn't find intent.yaml).
	if intentRoot == "" && strings.TrimSpace(plan.Metadata.WorkDir) != "" {
		if cwd, err := os.Getwd(); err == nil {
			intentRoot = filepath.Join(cwd, filepath.FromSlash(plan.Metadata.WorkDir))
		}
	}

	if !runUseWorkDirOverride && runnerName == "github-actions" {
		// Only use GITHUB_WORKSPACE when we have no intentRoot — if the intent lives
		// in a subdirectory of the repo (e.g. examples/intent.yaml), intentRoot is the
		// correct base for component paths, not the workspace root.
		if workspace := strings.TrimSpace(os.Getenv("GITHUB_WORKSPACE")); workspace != "" && intentRoot == "" {
			runWorkDir = workspace
		}
	}
	runWorkDir = resolveEffectiveWorkDir(runUseWorkDirOverride, runWorkDir, intentRoot)

	planID := execmodel.PlanChecksumShort(plan)

	// Resolve execution ID
	execID := runExecID
	if execID == "" {
		execID = os.Getenv(execIDEnvVar)
	}
	if remoteActive {
		execID = remotestate.DeriveRunID(execID)
	} else if execID == "" {
		execID = execmodel.GenerateExecID(plan.Metadata.Name)
	}

	laneConcurrency, err := selectLane(plan)
	if err != nil {
		return err
	}

	if runRetry && runJobID == "" && runLaneJobs == nil {
		return fmt.Errorf("--retry requires --job or --lane")
	}

	// If --background and we are NOT already the detached child, fork ourselves
	// and exit. The child re-enters runPlan with the same flags minus
	// --background and an explicit --exec-id.
	if runBackground && !isBackgroundChild() {
		if runDryRun {
			return fmt.Errorf("--background cannot be combined with --dry-run")
		}
		color := ui.ColorEnabledForWriter(os.Stdout)
		return startBackgroundRun(execID, color)
	}

	// Concurrency override
	concurrency := plan.Execution.Concurrency
	if laneConcurrency > 0 {
		concurrency = laneConcurrency
	}
	if runConcurrency > 0 {
		concurrency = runConcurrency
	}

	// Context-aware scoping: auto-detect component from CWD
	if len(runComponent) == 0 && !allFlag && intentRoot != "" {
		if scopeIntent, _, loadErr := loadResolvedIntentFile(intentFile); loadErr == nil {
			scope, _ := ResolveScope(scopeIntent, runComponent, allFlag, runJSON)
			if scope != nil && scope.WasAutoScoped {
				runComponent = scope.ScopedComponents

				if plan.Metadata.Scope != nil && !sameStringSlice(scope.ScopedComponents, plan.Metadata.Scope.Components) {
					color := ui.ColorEnabledForWriter(os.Stderr)
					fmt.Fprintf(os.Stderr, "%s plan was generated for [%s] but current scope is [%s]\n",
						ui.Yellow(color, "warning:"),
						strings.Join(plan.Metadata.Scope.Components, ", "),
						strings.Join(scope.ScopedComponents, ", "))
				}
			}
		}
	}

	if len(plan.Jobs) == 0 {
		color := ui.ColorEnabledForWriter(os.Stdout)
		fmt.Fprintf(os.Stdout, "%s no jobs to run\n", ui.Green(color, "✓"))
		return nil
	}

	r := runner.NewRunner(
		runWorkDir,
		runUseWorkDirOverride,
		os.Stdout,
		os.Stderr,
		runDryRun,
		runJobID,
		runRetry,
		runVerbose,
		selectedExecutor,
		runtime,
		execID,
		concurrency,
		runComponent,
		runEnv,
	)
	r.PlanID = planID
	// Every step is bounded: by its own timeout, its job's, the plan's
	// execution.timeout, else 60m — no step holds a runner for the CI limit
	// (specs/orun-runner-efficiency §5.7).
	r.DefaultTimeout = plan.Execution.Timeout
	if strings.TrimSpace(r.DefaultTimeout) == "" {
		r.DefaultTimeout = model.DefaultStepTimeout
	}
	// A SIGTERM (a spot runner's interruption notice, a cancelled CI job) or
	// a Ctrl-C drains the run: running steps are stopped, no further job is
	// admitted, the jobs it cut are reported failed as interrupted so a
	// dependent lane stops waiting, and --retry re-opens them
	// (specs/orun-runner-efficiency §5.6).
	runCtx, interrupted, stopSignals := interruptContext(os.Stderr)
	defer stopSignals()
	r.Context = runCtx
	if runLaneJobs != nil {
		r.LaneID, r.LaneJobs = runLaneID, runLaneJobs
		// One check run per job of a multi-job lane (specs/orun-lanes §9.2).
		if rep := ghchecks.FromEnv(os.Stderr); rep != nil {
			r.Checks = rep
		}
	}
	if !runner.ValidIsolationMode(strings.ToLower(strings.TrimSpace(runIsolation))) {
		return fmt.Errorf("--isolation %q is not one of auto|workspace|component|none", runIsolation)
	}
	r.Isolation = runner.IsolationMode(strings.ToLower(strings.TrimSpace(runIsolation)))
	r.KeepWorkspaces = runKeepWorkspaces
	r.ComponentConcurrency = runComponentConcurrency

	var logPipeline *logpipe.Pipeline
	unrecorded := &unrecordedResults{}
	if remoteActive {
		if err := setupRemoteStateHooks(runCtx, r, plan, planID, execID, backendURL, loadedIntent, &logPipeline, unrecorded); err != nil {
			var alreadyDone *jobAlreadyCompleteError
			if errors.As(err, &alreadyDone) {
				return nil
			}
			return err
		}
	}

	// Secrets (orun-secrets SEC3): the redactor is always armed — every value a
	// resolver returns is masked in all output sinks. Non-remote runs get the
	// local ORUN_SECRET_<KEY> override resolver (fail-closed for missing keys).
	r.Redactor = redact.New()
	if !remoteActive {
		attachLocalSecretResolver(r)
	}

	// Cross-run resume (local, full-plan runs): skip jobs that already succeeded
	// in a prior run of this --exec-id, read from the object graph. Computed
	// before the live working tree for this run is opened so the prior sealed
	// execution under the same id is not shadowed by this run's in-flight tree.
	// priorStepLogs carries the resume-skipped jobs' prior step logs forward so
	// the resumed seal has logs for the cached jobs (read before the live tree
	// opens; attached after Begin below).
	var priorStepLogs map[string]map[string][]byte
	if !runDryRun && !remoteActive && r.JobID == "" {
		if resume, logs := resumeJobsFromPriorRun(execID); len(resume) > 0 {
			r.ResumeJobs = resume
			priorStepLogs = logs
			color := ui.ColorEnabledForWriter(os.Stderr)
			fmt.Fprintf(os.Stderr, "%s resume: %d job(s) already succeeded — skipping\n",
				ui.Yellow(color, "↻"), len(resume))
		}
	}

	// Native object-model runner: open a live working tree and drive it from
	// the runner's lifecycle hooks; it seals natively on terminal. This is the
	// sole execution record — the legacy executionstate/revision mirror was
	// retired (specs/orun-legacy-retirement 1D). Isolated under .orun/objectmodel/.
	var objRun *objrun.Session
	objStoreRoot, objStoreErr := filepath.Abs(filepath.Join(storeDir(), ".orun"))
	if objStoreErr == nil && !runDryRun && !remoteActive {
		objRun = beginObjectModelRun(objStoreRoot, plan, execID)
		installObjectRunnerHooks(r, objRun)
		// Carry prior-run logs forward for resume-skipped jobs (their
		// AfterStepLog hook won't fire this run). The runner's state-tick hook
		// projects the cached jobs into the tree; this attaches their logs.
		for jobID, steps := range priorStepLogs {
			for stepID, log := range steps {
				_ = objRun.AttachStepLog(jobID, stepID, log)
			}
		}
	}

	runErr := r.Run(plan)
	if sig := interrupted(); sig != nil {
		color := ui.ColorEnabledForWriter(os.Stderr)
		fmt.Fprintf(os.Stderr, "\n%s interrupted by %s: running steps were stopped and the jobs they belonged to reported failed; `orun run --retry` (with the same --exec-id and --job/--lane) re-opens them\n", ui.Yellow(color, "↯"), sig)
		if runErr == nil {
			runErr = fmt.Errorf("interrupted by %s", sig)
		}
		runErr = &interruptedError{err: runErr, sig: sig}
	}

	// Seal the run into the content-addressed object graph (the live working
	// tree seals itself from the runner's terminal state), then print the
	// post-run summary.
	if objRun != nil {
		finishObjectModelRun(r, objRun, runErr)
		printRunSummary(plan, execID, runErr)
	}

	// A job result the server never recorded fails the run the way undelivered
	// logs do: the job may be green here while the server still holds it
	// running or queued, and nothing else would say so (orun#748).
	if n := unrecorded.count(); n > 0 {
		msg := fmt.Sprintf("%d job result(s) could not be recorded on the server (%s) — state on the server is stale", n, strings.Join(unrecorded.ids(), ", "))
		if runErr == nil {
			runErr = errors.New(msg)
		} else {
			fmt.Fprintf(os.Stderr, "warning: %s\n", msg)
		}
	}

	// Final log drain (design §7 row 5): flush any buffered/spilled chunks now
	// that the run is done. If some can't be delivered, the run exits non-zero
	// ("state may be stale on the server") — a team expecting shared state must
	// notice rather than silently lose logs.
	if logPipeline != nil {
		if rep := logPipeline.Close(context.Background()); rep.Undrained > 0 {
			msg := fmt.Sprintf("%d remote log chunk(s) could not be delivered — state may be stale on the server", rep.Undrained)
			if rep.SpillPath != "" {
				msg += fmt.Sprintf(" (buffered at %s)", rep.SpillPath)
			}
			if runErr == nil {
				runErr = errors.New(msg)
			} else {
				fmt.Fprintf(os.Stderr, "warning: %s\n", msg)
			}
		}
	}

	return runErr
}

// printRunSummary emits the post-run summary block (Status / Revision /
// Execution) from the object-model run. It replaces the legacy
// printRevisionRunSummary; the data now comes from the plan's stamped revision
// key and the run's execution id rather than the retired executionstate mirror.
func printRunSummary(plan *model.Plan, execID string, runErr error) {
	// The runner has already printed the outcome, the counts, and the
	// status/logs commands for this execution id; add only the plan revision
	// the run executed, aligned with those lines.
	_ = execID
	_ = runErr
	color := ui.ColorEnabledForWriter(os.Stdout)
	if plan != nil && plan.Metadata.Revision != nil && plan.Metadata.Revision.Key != "" {
		fmt.Printf("  %s  %s\n\n", ui.Dim(color, "plan  "), plan.Metadata.Revision.Key)
	}
}

// uploadJobShardsAfterRun loads the execution state and uploads job shards
// for all terminal jobs. The upload is best-effort — errors warn but do not
// change the job conclusion.
// remoteRunSession is what initRemoteRun establishes: the authenticated,
// scoped backend and the run it created or joined. setupRemoteStateHooks
// wires the per-job hooks on top; `orun run init` stops here.
type remoteRunSession struct {
	backend  statebackend.Backend
	client   *remotestate.Client
	tokenSrc remotestate.TokenSource
	scope    remotestate.Scope
	runnerID string
	handle   *statebackend.RunHandle
}

// initRemoteRun resolves the repo link, scope and credentials, builds the
// coordination backend, and performs InitRun for execID. It claims nothing.
// InitRun is idempotent on the server, so the plan job can create the run
// before any lane exists and every lane's `orun run --job` joins it.
func initRemoteRun(ctx context.Context, plan *model.Plan, execID, backendURL string, intent *model.Intent, dryRun bool) (*remoteRunSession, error) {
	repo, err := resolveRepoContext(backendURL)
	if err != nil && os.Getenv("GITHUB_ACTIONS") != "true" {
		return nil, err
	}
	namespaceID := ""
	if repo != nil {
		namespaceID = repo.NamespaceID
	}

	// Resolve the org/project scope (flag > env > intent > cached link). Empty
	// fields default to the OSS single-tenant _local scope inside the client.
	linkOrg, linkProject := "", ""
	if repo != nil {
		linkOrg, linkProject = repo.OrgID, repo.ProjectID
	}
	intentOrg, intentProject, requireOrg := intentScope(intent)
	scope := resolveScope(runOrg, runProject, intentOrg, intentProject, linkOrg, linkProject)

	// Strict mode (specs/oidc-ci-tenancy §4.1): when org enforcement is on
	// (intent declared an org or set requireOrg) and nothing resolved an org,
	// fail fast in non-interactive use rather than exchanging an empty claim.
	if !termIsInteractive() {
		if err := enforceRequireOrg(requireOrg, scope.OrgID); err != nil {
			return nil, err
		}
	}

	tokenSrc, resolvedNamespaceID, _, err := remotestate.ResolveTokenSource(ctx, remotestate.ResolveOptions{
		BackendURL:   backendURL,
		Version:      version,
		Interactive:  termIsInteractive(),
		RequireLogin: true,
		NamespaceID:  namespaceID,
		// The claimed org (flag/env/link) disambiguates a repo linked across
		// orgs in the OIDC exchange (OCv2-2/DV5).
		Org: scope.OrgID,
	})
	if err != nil {
		// An unauthenticated --remote-state run fails fast with the re-login
		// command first (design §7 row 2) — a fresh clone goes `auth login` →
		// `cloud link` → run; you cannot link without a session.
		if isNoLoginErr(err) {
			return nil, errNotLoggedIn()
		}
		return nil, fmt.Errorf("remote state auth: %w", err)
	}

	// With a usable session but no resolved scope, self-heal by linking this
	// repo now rather than dead-ending (UO3, design §7 row 3 delta): outside CI,
	// with no explicit/linked scope and no legacy local link, auto-link and adopt
	// the resulting org/project. autoLinkRepo auto-picks the org when unambiguous,
	// prompts once when interactive, or errors (naming --org) when ambiguous and
	// non-interactive. The OSS single-tenant backend (fixed _local/_local) is
	// always "linked" and skips this. A missing git remote falls back to the
	// fail-fast unlinked error.
	if os.Getenv("GITHUB_ACTIONS") != "true" &&
		scope.OrgID == "" && scope.ProjectID == "" &&
		namespaceID == "" && !isOSSBackend(backendURL) {
		_, link, created, linkErr := autoLinkRepo(ctx, backendURL, runOrg, runProject)
		if linkErr != nil {
			if isNoGitRemoteErr(linkErr) {
				return nil, errRepoNotLinked(backendURL)
			}
			return nil, linkErr
		}
		if link == nil {
			return nil, errRepoNotLinked(backendURL)
		}
		scope = resolveScope(runOrg, runProject, intentOrg, intentProject, link.OrgID, link.ProjectID)
		if strings.TrimSpace(namespaceID) == "" {
			namespaceID = strings.TrimSpace(link.NamespaceID)
		}
		if created {
			fmt.Fprintf(os.Stderr, "%s linked this repo → %s\n",
				ui.Green(ui.ColorEnabledForWriter(os.Stderr), "✓"), repoLinkLabel(link))
			if link.Unconfirmed {
				fmt.Fprint(os.Stderr, "  The link is not confirmed.\n"+unconfirmedLinkHint)
			}
		}
	}
	if namespaceID == "" {
		namespaceID = resolvedNamespaceID
	}
	// Credential-agnostic CI (OCv2-2): the OIDC exchange resolves the repo's
	// bound (org, project) server-side. Trigger it now and adopt the resolved
	// scope where the local scope is empty (a fresh CI checkout has no link),
	// so state paths target the org/project the workflow token authorizes.
	if oidcSrc, ok := tokenSrc.(*remotestate.OIDCTokenSource); ok {
		if _, terr := oidcSrc.Token(ctx); terr != nil {
			return nil, fmt.Errorf("remote state auth (oidc exchange): %w", terr)
		}
		exOrg, exProject := oidcSrc.ResolvedScope()
		if scope.OrgID == "" {
			scope.OrgID = exOrg
		}
		// The exchange's bound project is authoritative in CI: adopt it when
		// the local scope is empty OR carries an intent-declared SLUG (state
		// routes take prj_… ids only — a slug 404s, which resource-hiding
		// then reports as "repo isn't connected", hit live).
		if p := strings.TrimSpace(scope.ProjectID); (p == "" || !strings.HasPrefix(p, "prj_")) && exProject != "" {
			scope.ProjectID = exProject
		}
	}
	// Outside CI the same slug-vs-id gap applies (an intent-declared project
	// outranks the repo link in resolveScope): resolve a non-id project via
	// the projects list before any state path is built. The OSS backend's
	// fixed "_local" scope is not a slug — leave it alone.
	if p := strings.TrimSpace(scope.ProjectID); p != "" && !strings.HasPrefix(p, "prj_") && !isOSSBackend(backendURL) {
		cs := configsurface.NewClient(backendURL, version, tokenSrc)
		id, rerr := cs.ResolveProjectID(ctx, scope.OrgID, p)
		if rerr != nil {
			return nil, fmt.Errorf("resolve project %q: %w", p, rerr)
		}
		scope.ProjectID = id
	}
	client := remotestate.NewClientWithScope(backendURL, version, tokenSrc, scope)
	runnerID := statebackend.DeriveRunnerID()
	remoteBackend := statebackend.NewRemoteStateBackend(client, runnerID)
	var backend statebackend.Backend = remoteBackend
	// Coordination runs over the native v2 event-sourced wire by default
	// (coordination-api.md §2/§3): claim/heartbeat/complete and the runnable
	// frontier are conditional appends/reads against the per-run shard. The
	// legacy OP2 relational path is decommissioned; set ORUN_COORDINATION=legacy
	// only as a temporary escape hatch. Run create, logs, and read-model loads
	// still delegate to the inner REST client (same backend, not the old plane).
	if !strings.EqualFold(os.Getenv("ORUN_COORDINATION"), "legacy") {
		coord := &statebackend.CoordClient{HTTP: client.CoordinationHTTPClient(), BaseURL: client.ScopedStateBaseURL(), TokenSource: tokenSrc}
		cb := statebackend.NewCoordBackend(coord, remoteBackend, runnerID)
		// The memo key of a hermetic job covers the source tree its steps run
		// against, digested from the checkout at claim time; a job whose tree
		// cannot be digested runs unmemoized, with a note
		// (specs/orun-cache-efficiency CE6).
		checkout := runWorkDir
		cb.SetSourceDigest(func(job model.PlanJob) (string, error) {
			return sourcedigest.Digest(checkout, job.Path)
		})
		cb.SetMemoWarn(func(msg string) {
			fmt.Fprintf(os.Stderr, "  %s %s\n", ui.Yellow(ui.ColorEnabledForWriter(os.Stderr), "!"), msg)
		})
		// --retry re-opens the selected job when it already FAILED in this
		// execution (a CI rerun resuming the same exec-id); the claim carries
		// retry=true and the server's JOB_RETRIED re-open does the rest.
		if runRetry && runJobID != "" {
			cb.MarkRetry(runJobID)
		}
		if runRetry {
			for _, id := range runLaneJobs {
				cb.MarkRetry(id)
			}
		}
		backend = cb
	}

	source := "cli"
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		source = "ci"
	}
	gitCommit, gitRef, gitDirty := gitProvenanceForRun(ctx, runWorkDir)
	handle, err := backend.InitRun(ctx, plan, statebackend.InitRunOptions{
		RunID:       execID,
		Source:      source,
		Environment: singleEnvironment(runEnv),
		GitCommit:   gitCommit,
		GitRef:      gitRef,
		GitDirty:    gitDirty,
		DryRun:      dryRun,
	})
	if err != nil {
		var apiErr *remotestate.APIError
		if errors.As(err, &apiErr) {
			// Resource-hiding: a 404 (or a legacy unresolved-scope INVALID_REQUEST)
			// means the org/project is not linked or not authorized — surface the
			// exact next command rather than leaking the server status.
			if apiErr.Status == 404 ||
				(apiErr.Code == "INVALID_REQUEST" && strings.Contains(apiErr.Message, "namespace")) {
				// Resource-hiding: a 404 collapses "not linked" and "not
				// allow-listed". When a session can consult the org allow-list,
				// upgrade to the actionable "add your repo" message only if the
				// repo is genuinely absent; otherwise keep the generic not-linked
				// message (specs/oidc-ci-tenancy §4.2).
				return nil, disambiguateRepoDenial(ctx, backendURL, repo, scope.OrgID, errRepoNotLinked(backendURL))
			}
			if apiErr.IsAuth() {
				return nil, errNotLoggedIn()
			}
			// A 5xx at run start means the backend is up but failing — same escape
			// hatch as an unreachable backend (design §7 row 4).
			if apiErr.Status >= 500 {
				return nil, errBackendUnreachable(backendURL, err)
			}
			return nil, fmt.Errorf("initializing remote run: %w", err)
		}
		// Not an API error → a transport failure (DNS, refused, timeout) after the
		// client's retries: the backend is unreachable at run start. Fail fast with
		// the --local escape hatch; never silently fall back to local state (a team
		// expecting shared state must notice).
		return nil, errBackendUnreachable(backendURL, err)
	}
	return &remoteRunSession{
		backend:  backend,
		client:   client,
		tokenSrc: tokenSrc,
		scope:    scope,
		runnerID: runnerID,
		handle:   handle,
	}, nil
}

// setupRemoteStateHooks initialises the backend, performs InitRun, and wires
// hooks for per-job claim, heartbeat, log upload, and terminal update. On
// success it stores the log pipeline (which buffers/spills log uploads, design
// §7 row 5) through outPipe so the caller can drain + report it after the run.
//
// waitCtx is the run's signal context: every wait (the claim loop, an
// upstream wait, the heartbeat) ends with it. Terminal updates and the log
// drain keep running after it is cancelled: they are what tells the
// platform the job was cut.
func setupRemoteStateHooks(waitCtx context.Context, r *runner.Runner, plan *model.Plan, planID, execID, backendURL string, intent *model.Intent, outPipe **logpipe.Pipeline, unrecorded *unrecordedResults) error {
	if unrecorded == nil {
		unrecorded = &unrecordedResults{}
	}
	ctx := context.Background()
	if waitCtx == nil {
		waitCtx = ctx
	}

	sess, err := initRemoteRun(ctx, plan, execID, backendURL, intent, r.DryRun)
	if err != nil {
		return err
	}
	backend, client, tokenSrc, scope, runnerID, handle := sess.backend, sess.client, sess.tokenSrc, sess.scope, sess.runnerID, sess.handle
	// Use the run ID returned by the backend (idempotent join may return existing ID).
	r.ExecID = handle.RunID

	// Per-job lease state: the server-supplied heartbeat interval (from the
	// claim), the job's heartbeat, and whether it was preempted. Jobs run in
	// parallel (a lane runs several in one process), so it is mutex-guarded.
	leases := newJobLeases()

	// For remote --job mode, perform the claim loop before the runner executes
	// and disable the local dependency check. The claim returns the lease
	// tunables; stash the heartbeat interval for OnJobStart.
	if r.JobID != "" {
		interval, err := performRemoteJobClaim(waitCtx, backend, handle.RunID, plan, r.JobID, runnerID, r.Stdout, r.Color, runRetry, leases)
		if err != nil {
			return err
		}
		leases.setInterval(r.JobID, interval)
		r.SkipLocalDepsForJob = true
	}

	// Buffer log uploads so a backend that goes unreachable mid-run never strands
	// the runner (design §7 row 5): chunks accumulate in memory, overflow to a
	// spill file, and re-drain (oldest-first) on recovery. Undelivered chunks at
	// run end are surfaced by the caller as a non-zero exit.
	pipeOpts := logpipe.Options{SpillPath: logSpillPath(execID)}
	// saas-live-runs LR8b: a job's queued chunks go in one request, so its log
	// keeps pace with a step that reports every couple of seconds.
	if batcher, ok := backend.(statebackend.BatchLogAppender); ok {
		pipeOpts.Batch = batcher.AppendStepLogs
	}
	logPipeline := logpipe.New(backend.AppendStepLog, pipeOpts)
	if outPipe != nil {
		*outPipe = logPipeline
	}
	// saas-live-runs LR8: each step reaches the log as it starts, while it
	// runs and when it ends, masked by the run's redactor.
	stepLogs := newRemoteStepLogs(ctx, logPipeline, handle.RunID, r.Redactor)

	r.Hooks = &runner.RunnerHooks{
		BeforeJob: func(jobID string) (bool, error) {
			if r.JobID != "" {
				// Already claimed by the explicit --job flow above.
				return false, nil
			}
			result, claimErr := backend.ClaimJob(ctx, handle.RunID, findJobByIDInPlan(plan, jobID), runnerID)
			if claimErr != nil {
				return false, claimErr
			}
			if result.DepsBlocked {
				return false, fmt.Errorf("job %s: upstream dependencies are blocked or failed", jobID)
			}
			if result.Cached {
				// Memoized hit: the server resolved a prior result for this job's
				// inputs, so there is nothing to execute. Surface it (the adoption
				// is otherwise silent) and skip — the job is already terminal.
				line := fmt.Sprintf("  %s memoized %s — cache hit, skipped execution", ui.Green(r.Color, "✓"), jobID)
				if d := strings.TrimPrefix(result.ResultDigest, "sha256:"); d != "" {
					if len(d) > 12 {
						d = d[:12]
					}
					line += " (" + d + ")"
				}
				fmt.Fprintln(r.Stderr, line)
				r.MarkMemoized(jobID, result.ResultDigest)
				return true, nil
			}
			if !result.Claimed {
				if strings.EqualFold(result.CurrentStatus, "success") {
					return true, nil // already done by another runner
				}
				if strings.EqualFold(result.CurrentStatus, "failed") {
					return false, fmt.Errorf("job %s: already failed on another runner", jobID)
				}
				if strings.EqualFold(result.CurrentStatus, "unrecorded") {
					return false, unrecordedClaimError(jobID, result.TerminalPhase)
				}
				return true, nil // skip — running elsewhere or unknown
			}
			// Stash the server-supplied heartbeat interval; OnJobStart starts the
			// beat once the job begins executing.
			leases.setInterval(jobID, heartbeatIntervalFromClaim(result))
			leases.observeLease(result.LeaseSeconds)
			return false, nil
		},
		AwaitUpstream: func(jobID string, upstreams []string) error {
			return awaitRemoteUpstreams(waitCtx, backend, handle.RunID, plan, jobID, upstreams, r.Stdout, r.Color, runRetry, leases.staleAfter)
		},
		OnJobStart: func(jobID string, jobCtx context.Context, jobCancel context.CancelFunc) {
			// Heartbeat at the server-supplied interval until the job reaches a
			// terminal state (AfterJobTerminal stops it) or jobCtx ends. On
			// lease_lost while the job is still live, mark it preempted and
			// cancel it: another runner has taken it over (design §4 — stop work
			// silently).
			beatCtx, interval := leases.start(jobID, jobCtx)
			go runHeartbeatReporting(beatCtx, backend, handle.RunID, jobID, runnerID, interval, func(err error) {
				// Once per job: a failing heartbeat is how a lease runs out with
				// nothing in the log (orun#748).
				fmt.Fprintf(r.Stderr, "  %s heartbeat for %s is failing (%v) — the lease may lapse before the job ends\n",
					ui.Yellow(r.Color, "⚠"), jobID, err)
			}, func() {
				if !leases.lost(jobID) {
					return // the job already reported terminal: a 409 now is expected
				}
				fmt.Fprintf(r.Stderr, "  %s lease lost on %s — another runner has taken it over; stopping\n",
					ui.Yellow(r.Color, "↻"), jobID)
				jobCancel()
			}, leases.observeLease)
		},
		OnStepStart: func(jobID, stepID string, index, total int) {
			// index is 1-based here; the log's step coordinate is 0-based.
			stepLogs.start(jobID, stepID, index-1)
		},
		StepOutput: func(jobID string, step runner.StepRecord) io.Writer {
			return stepLogs.writer(jobID, step)
		},
		AfterStepLog: func(jobID string, step runner.StepRecord, output string) {
			// The step's `end` event, with the outcome and the part of its
			// output the live stream did not send (all of it when the
			// executor streams nothing). v1 logs are append-only chunks, so
			// only this step's text goes, never the job's so far. The banner
			// went with the step's `start`; it stays because `orun logs` and
			// any raw reader split the stream on it.
			stepLogs.end(jobID, step, output)
		},
		AfterStepTerminal: func(jobID, stepID, status string) {
			// A step that ends without AfterStepLog (it printed nothing) still
			// sends its `end`, so it does not read running until the job ends.
			stepLogs.terminal(jobID, stepID, status)
		},
		AfterJobTerminal: func(jobID string, success bool, errText string) {
			// Stop the heartbeat BEFORE completing: once :complete lands, the
			// job is terminal on the server and every later heartbeat answers
			// 409. The job keeps running post-steps and printing its held
			// output after this point, so a beat left running read that 409 as
			// "another runner has taken it over" and cancelled the job's
			// context (cirrus-baseline runs 38511459165, 38514815544).
			if leases.terminal(jobID) {
				// Lease lost mid-job: another runner owns it now. Stop silently —
				// sending a terminal update would be rejected (409 lease_lost) and
				// must not race the new owner's result.
				return
			}
			status := statebackend.JobStatusSuccess
			if !success {
				status = statebackend.JobStatusFailed
			}
			// saas-live-runs LR8: the job's log lands before the job reads
			// finished. The server seals a finished job's log and a reader
			// stops tailing it, so a chunk uploaded after :complete is one
			// nobody sees. Bounded: a backend that cannot take the log does
			// not hold the result back for long (the pipeline keeps retrying,
			// and the run's end reports what never landed).
			stepLogs.closeJob(jobID)
			if !logPipeline.Drain(ctx, handle.RunID, jobID, jobLogDrainTimeout) {
				fmt.Fprintf(r.Stderr, "  %s log for %s still uploading as it completes\n", ui.Yellow(r.Color, "⚠"), jobID)
			}
			if err := updateJobWithRetry(ctx, backend, handle.RunID, jobID, runnerID, status, errText); err != nil {
				unrecorded.add(jobID)
				fmt.Fprintf(r.Stderr, "  %s result for %s not recorded on the server: %v\n", ui.Red(r.Color, "✕"), jobID, err)
			}
		},
		// Lease-bound secret resolve (orun-secrets SEC3): called after the
		// claim, before the job's first step; fail-closed on any error.
		ResolveJobSecrets: remoteSecretResolver(ctx, r, client, backend, handle.RunID, runnerID, os.Stderr, r.Color),
		// SEC-JOB: publish a successful job's declared output secrets over the
		// same lease-bound channel the resolve uses.
		PublishJobOutputs: remoteJobOutputPublisher(ctx, client, backend, handle.RunID, runnerID),
	}

	// Deploy-time materialization (orun-secrets SEC6): wire the CF adapter (from
	// the deploy environment's credentials) and the sync-provenance recorder.
	// Nil-safe — jobs with no materialize block, or a run with no cloud, are
	// unaffected.
	attachMaterialize(r, backendURL, tokenSrc, scope.OrgID, scope.ProjectID)
	// Terraform HTTP state backend (SB1, de-AWS): TF_HTTP_* per job, addressed
	// by the resolved (org, project) scope — in CI that is the OIDC-exchange's
	// token-bound scope, so state paths target exactly what the token allows.
	attachTfBackend(r, backendURL, tokenSrc, scope.OrgID, scope.ProjectID)

	return nil
}

// heartbeatIntervalFromClaim returns the server-supplied heartbeat cadence from
// a claim, or the default when the server did not specify one (e.g. the OSS
// backend).
// logSpillPath is where the remote log pipeline overflows when the backend is
// unreachable mid-run (design §7 row 5). Keyed by exec id (sanitized for a
// filename) under the temp dir so a crashed run leaves the buffered logs behind
// for inspection.
func logSpillPath(execID string) string {
	safe := strings.Map(func(c rune) rune {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
			return c
		default:
			return '-'
		}
	}, execID)
	return filepath.Join(os.TempDir(), "orun-logspill-"+safe+".ndjson")
}

func heartbeatIntervalFromClaim(result *statebackend.ClaimResult) time.Duration {
	if result != nil && result.HeartbeatIntervalSeconds > 0 {
		return time.Duration(result.HeartbeatIntervalSeconds) * time.Second
	}
	return defaultHeartbeatInterval
}

// setupLocalStateHooks wires BeforeJob and AfterJobTerminal hooks that use
// the file-lock-based FileStateBackend for cross-process claim safety.
// performRemoteJobClaim executes the dependency-wait and claim loop for
// single-job remote execution.
func performRemoteJobClaim(
	ctx context.Context,
	backend statebackend.Backend,
	runID string,
	plan *model.Plan,
	jobID string,
	runnerID string,
	stdout interface{ Write([]byte) (int, error) },
	color bool,
	retryRun bool,
	leases *jobLeases,
) (time.Duration, error) {
	job := findJobByIDInPlan(plan, jobID)
	if job.ID == "" {
		return 0, fmt.Errorf("job %q not found in plan", jobID)
	}
	if leases == nil {
		leases = newJobLeases()
	}

	const (
		depWaitTimeout = 30 * time.Minute
		initDelay      = 2 * time.Second
		maxDelay       = 60 * time.Second
		// initReadyTimeout bounds how long we retry a claim that 404s because the
		// run isn't yet visible to coordination. In the distributed-matrix pattern
		// each job InitRuns the shared run (via the REST store) then claims (via
		// the native coordination shard); the first concurrent claimers can race
		// that run becoming visible, so a 404 here is transient, not "missing job".
		initReadyTimeout = 2 * time.Minute
	)
	deadline := time.Now().Add(depWaitTimeout)
	initDeadline := time.Now().Add(initReadyTimeout)
	delay := initDelay

	for {
		result, err := backend.ClaimJob(ctx, runID, job, runnerID)
		if err != nil {
			if errors.Is(err, statebackend.ErrClaimTargetNotFound) && time.Now().Before(initDeadline) {
				// Sibling matrix jobs are still initializing the run; back off and
				// retry rather than failing this job on a transient 404.
				fmt.Fprintf(stdout, "  %s waiting for run %s to be ready for claims...\n",
					ui.Dim(color, "○"), runID)
				if waitErr := sleepOrDone(ctx, initDelay); waitErr != nil {
					return 0, waitErr
				}
				continue
			}
			return 0, fmt.Errorf("claiming job %s: %w", jobID, err)
		}

		leases.observeLease(result.LeaseSeconds)
		if result.Claimed {
			if result.Takeover {
				fmt.Fprintf(stdout, "  %s taking over job %s from a previous runner\n",
					ui.Yellow(color, "↻"), jobID)
			}
			// Return the server-supplied heartbeat cadence for this lease.
			return heartbeatIntervalFromClaim(result), nil
		}

		switch {
		case result.DepsBlocked:
			// Resume runs (--retry): a blocked claim usually means an upstream
			// failed in a PRIOR attempt — and in a `gh run rerun --failed` that
			// upstream is being re-run by its own lane, which may not have
			// claimed yet (matrix scheduling, max-parallel staggering). Keep
			// polling until the dep deadline instead of dying on the race; a
			// dep that genuinely stays failed surfaces as the timeout below.
			if retryRun {
				if time.Now().After(deadline) {
					return 0, fmt.Errorf("job %s: dependency wait timeout (%s) exceeded — upstream dependencies still blocked or failed after the retry grace", jobID, depWaitTimeout)
				}
				fmt.Fprintf(stdout, "  %s dependencies of %s failed in a prior attempt — waiting for their retry lanes...\n",
					ui.Dim(color, "○"), jobID)
				if waitErr := sleepOrDone(ctx, delay); waitErr != nil {
					return 0, waitErr
				}
				break
			}
			return 0, fmt.Errorf("job %s: upstream dependencies are blocked or failed; cannot proceed", jobID)
		case strings.EqualFold(result.CurrentStatus, "success"):
			fmt.Fprintf(stdout, "  %s job %s already completed by another runner\n",
				ui.Green(color, "✓"), jobID)
			// Signal the caller that we should exit 0.
			return 0, &jobAlreadyCompleteError{jobID: jobID}
		case strings.EqualFold(result.CurrentStatus, "failed"):
			return 0, fmt.Errorf("job %s: already failed on another runner", jobID)
		case strings.EqualFold(result.CurrentStatus, "unrecorded"):
			return 0, unrecordedClaimError(jobID, result.TerminalPhase)
		case result.DepsWaiting:
			// Poll /runnable until our job appears, then retry claim.
			if time.Now().After(deadline) {
				return 0, fmt.Errorf("job %s: dependency wait timeout (%s) exceeded", jobID, depWaitTimeout)
			}
			fmt.Fprintf(stdout, "  %s waiting for dependencies of %s...\n",
				ui.Dim(color, "○"), jobID)
			waitErr := waitForJobRunnable(ctx, backend, runID, jobID, job.DependsOn, plan, delay, deadline, retryRun, leases.staleAfter)
			if waitErr != nil && !errors.Is(waitErr, errDepHeartbeatStale) {
				return 0, waitErr
			}
			// errDepHeartbeatStale: a dep's heartbeat expired — retry the claim
			// so the coordinator can sweep the stale dep and return depsBlocked.
		case strings.EqualFold(result.CurrentStatus, "running"):
			if time.Now().After(deadline) {
				return 0, fmt.Errorf("job %s: wait timeout exceeded while another runner holds the job", jobID)
			}
			fmt.Fprintf(stdout, "  %s job %s is running on another runner, waiting...\n",
				ui.Cyan(color, "●"), jobID)
			if waitErr := sleepOrDone(ctx, delay); waitErr != nil {
				return 0, waitErr
			}
		default:
			if time.Now().After(deadline) {
				return 0, fmt.Errorf("job %s: claim timeout exceeded", jobID)
			}
			if waitErr := sleepOrDone(ctx, delay); waitErr != nil {
				return 0, waitErr
			}
		}

		delay = nextBackoff(delay, maxDelay)
	}
}

// jobAlreadyCompleteError signals that a job was already completed by another runner.
type jobAlreadyCompleteError struct{ jobID string }

func (e *jobAlreadyCompleteError) Error() string {
	return fmt.Sprintf("job %s already completed by another runner", e.jobID)
}

// errDepHeartbeatStale is returned by waitForJobRunnable when a dependency's
// heartbeat has expired. The caller should retry the claim so the coordinator
// can sweep the stale dep inline and return depsBlocked.
var errDepHeartbeatStale = errors.New("dependency heartbeat stale")

// waitForJobRunnable polls /runnable until jobID appears or deadline is exceeded.
// deps lists the job's declared dependencies; on each poll that doesn't find the
// job, LoadRunState is called to detect upstream failures early and avoid waiting
// the full depWaitTimeout when a dependency has already failed or is permanently blocked.
func waitForJobRunnable(ctx context.Context, backend statebackend.Backend, runID, jobID string, deps []string, plan *model.Plan, initialDelay time.Duration, deadline time.Time, retryRun bool, staleAfter func() time.Duration) error {
	const pollMax = 15 * time.Second
	if staleAfter == nil {
		staleAfter = func() time.Duration { return defaultStaleAfter }
	}
	if initialDelay <= 0 {
		initialDelay = 2 * time.Second
	}
	poll := initialDelay
	events := newEventWait(ctx, backend, runID)
	for {
		if time.Now().After(deadline) {
			return fmt.Errorf("job %s: dependency wait timeout exceeded while polling /runnable", jobID)
		}
		// Woken by the run's next event where the backend can say so, else
		// by the timer (specs/orun-runner-efficiency §5.7).
		if _, blocked := events.wait(ctx, poll); !blocked {
			if err := sleepOrDone(ctx, poll); err != nil {
				return err
			}
		}
		jobs, err := backend.RunnableJobs(ctx, runID)
		if err != nil {
			return fmt.Errorf("polling runnable jobs: %w", err)
		}
		for _, id := range jobs {
			if id == jobID {
				return nil
			}
		}
		// Check if any dependency has already failed, is permanently blocked (its own
		// deps failed but it never ran), or has an expired heartbeat.
		if len(deps) > 0 {
			if execState, _, stateErr := backend.LoadRunState(ctx, runID); stateErr == nil && execState != nil {
				for _, dep := range deps {
					js, ok := execState.Jobs[dep]
					if !ok || js == nil {
						continue
					}
					if js.Status == "failed" {
						// Resume runs (--retry): the dep's own retry lane may
						// re-open it (JOB_RETRIED) — treat "failed" as
						// still-pending and keep waiting until the deadline.
						if retryRun {
							continue
						}
						return fmt.Errorf("job %s: dependency %s failed", jobID, dep)
					}
					// A "pending" dep that is transitively blocked (one of its own deps
					// failed) will never become runnable — fail fast rather than waiting.
					// On resume runs the failed ancestor may itself be retried, so the
					// chain can re-open from the root: keep waiting there too.
					if js.Status == "pending" && plan != nil && isTransitivelyBlocked(execState, plan, dep) {
						if retryRun {
							continue
						}
						return fmt.Errorf("job %s: dependency %s is permanently blocked (upstream failure)", jobID, dep)
					}
					// When a "running" dep's heartbeat has expired, exit the wait loop
					// so performRemoteJobClaim retries the claim. The coordinator will
					// sweep the stale dep on the next claim and return depsBlocked.
					if js.Status == "running" && js.HeartbeatAt != "" {
						if hb, hbErr := time.Parse(time.RFC3339, js.HeartbeatAt); hbErr == nil {
							if time.Since(hb) > staleAfter() {
								return errDepHeartbeatStale
							}
						}
					}
				}
			}
		}
		poll = nextBackoff(poll, pollMax)
	}
}

// isTransitivelyBlocked returns true if any dependency of depID (recursively)
// is in "failed" status, meaning depID can never become runnable.
func isTransitivelyBlocked(execState *execmodel.ExecState, plan *model.Plan, depID string) bool {
	depJob := findJobByIDInPlan(plan, depID)
	for _, transitiveDep := range depJob.DependsOn {
		js, ok := execState.Jobs[transitiveDep]
		if !ok || js == nil {
			continue
		}
		if js.Status == "failed" {
			return true
		}
		if isTransitivelyBlocked(execState, plan, transitiveDep) {
			return true
		}
	}
	return false
}

// updateJobWithRetry calls UpdateJob with exponential backoff for up to three
// minutes. Terminal status must reach the coordinator so dependent jobs don't
// get stuck. The job's heartbeat stopped before this call (a beat after
// :complete lands reads as a takeover), so between attempts it renews the
// lease itself: a throttled :complete otherwise outlives the lease, and the
// coordinator then refuses the result as lease_lost (orun#748).
//
// It returns the last error when the result could not be recorded: after the
// window, at once when the coordinator refused it for good
// (statebackend.ErrResultNotRecorded — retrying a lost lease cannot help), or
// when ctx ends. The caller reports it; it used to vanish (orun#748).
func updateJobWithRetry(ctx context.Context, backend statebackend.Backend, runID, jobID, runnerID string, status statebackend.JobStatus, errText string) error {
	return updateJobWithRetryWindow(ctx, backend, runID, jobID, runnerID, status, errText, 3*time.Minute, 2*time.Second)
}

func updateJobWithRetryWindow(ctx context.Context, backend statebackend.Backend, runID, jobID, runnerID string, status statebackend.JobStatus, errText string, window, delay time.Duration) error {
	deadline := time.Now().Add(window)
	for {
		err := backend.UpdateJob(ctx, runID, jobID, runnerID, status, errText)
		if err == nil {
			return nil
		}
		if errors.Is(err, statebackend.ErrResultNotRecorded) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w (last error: %v)", ctx.Err(), err)
		case <-time.After(delay):
		}
		// Best effort: a failed renewal changes nothing here, and a lost lease
		// is what the next :complete reports.
		_, _ = backend.Heartbeat(ctx, runID, jobID, runnerID)
		if delay < 30*time.Second {
			delay *= 2
		}
	}
}

// unrecordedResults collects the jobs whose result never reached the server.
type unrecordedResults struct {
	mu   sync.Mutex
	jobs []string
}

func (u *unrecordedResults) add(jobID string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.jobs = append(u.jobs, jobID)
}

func (u *unrecordedResults) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.jobs)
}

func (u *unrecordedResults) ids() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := append([]string(nil), u.jobs...)
	sort.Strings(out)
	return out
}

// unrecordedClaimError is a claim refused because the run is over while the
// coordinator holds no result for the job: it passed or failed here, or never
// ran, but its result never reached the server. Saying "already failed on
// another runner" sent a re-run after a job that never failed (orun#748).
func unrecordedClaimError(jobID, phase string) error {
	if phase == "" {
		phase = "without a result"
	}
	return fmt.Errorf("job %s: the run is finished on the server, which holds this job as %s and no result for it — its result was never recorded; start a new run", jobID, phase)
}

// defaultHeartbeatInterval is the fallback heartbeat cadence when the server
// (or the OSS backend) does not return one on claim. Comfortably under a typical
// 60s lease so a single missed beat does not lapse the lease.
const defaultHeartbeatInterval = 20 * time.Second

// runHeartbeat sends heartbeats at the given interval until jobCtx is cancelled
// (the job finished). If the server reports the lease was lost — the sweep
// re-queued this job and another runner now owns it — it invokes onLeaseLost
// (which preempts and cancels the job) and stops. Transient errors are ignored
// so a brief network blip doesn't abandon a still-owned job.
func runHeartbeat(jobCtx context.Context, backend statebackend.Backend, runID, jobID, runnerID string, interval time.Duration, onLeaseLost func(), onLease func(seconds int)) {
	runHeartbeatReporting(jobCtx, backend, runID, jobID, runnerID, interval, nil, onLeaseLost, onLease)
}

// runHeartbeatReporting is runHeartbeat that tells onFailing about the first
// failed beat of the job (and only the first): transient errors still never
// stop the beat, but a lease that runs out is no longer a mystery (orun#748).
func runHeartbeatReporting(jobCtx context.Context, backend statebackend.Backend, runID, jobID, runnerID string, interval time.Duration, onFailing func(error), onLeaseLost func(), onLease func(seconds int)) {
	reported := false
	if interval <= 0 {
		interval = defaultHeartbeatInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-jobCtx.Done():
			return
		case <-ticker.C:
			res, err := backend.Heartbeat(jobCtx, runID, jobID, runnerID)
			if res != nil && res.OK && onLease != nil {
				onLease(res.LeaseSeconds)
			}
			if res != nil && res.LeaseLost {
				if onLeaseLost != nil {
					onLeaseLost()
				}
				return
			}
			if err != nil && !reported && onFailing != nil && jobCtx.Err() == nil {
				reported = true
				onFailing(err)
			}
			// transient errors are best-effort; keep beating
		}
	}
}

func nextBackoff(current, max time.Duration) time.Duration {
	next := current * 2
	if next > max {
		return max
	}
	return next
}

func sleepOrDone(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// findJobByIDInPlan returns the plan job with the given ID or an empty PlanJob.
func findJobByIDInPlan(plan *model.Plan, jobID string) model.PlanJob {
	for _, job := range plan.Jobs {
		if job.ID == jobID {
			return job
		}
	}
	return model.PlanJob{}
}

func resolveAndLoadPlan() (*model.Plan, error) {
	runResolvedRevisionArg = ""
	// --revision <key> selects the plan to run (it resolves against the
	// object-model revision graph, same as a positional ref).
	ref := runRevision
	if ref == "" {
		ref = runPlanRef
	}
	if ref == "" {
		ref = os.Getenv("ORUN_PLAN_ID")
	}

	// If a specific ref was given, try the object-model revision graph first.
	if ref != "" {
		if plan, ok := objResolvePlan(ref); ok {
			noteRunPlanRevision(plan)
			return plan, nil
		}
		if fileExistsCheck(ref) {
			plan, err := loadPlan(ref)
			if err != nil {
				return nil, err
			}
			noteRunPlanRevision(plan)
			return plan, nil
		}
		// A revision ref (latest / rev-<key> / checksum) the object graph could
		// not resolve is an error, not a component name.
		if ref == "latest" || strings.HasPrefix(ref, "rev-") {
			return nil, fmt.Errorf("revision %q not found in the object graph", ref)
		}
		// Not a plan ref or file path — treat as a component name to scope the fresh plan.
		planComponents = []string{ref}
		runComponent = []string{ref}
	}

	// Generate a fresh plan from current intent, respecting any filters.
	// Sync run-time env filter into the plan-generation global when not already set.
	if environment == "" {
		environment = runEnv
	}
	// Sync the run-time --all-envs flag into the plan-generation global.
	if !allEnvs {
		allEnvs = runAllEnvs
	}
	if len(planComponents) == 0 && len(runComponent) > 0 {
		planComponents = runComponent
	}
	// env-scoping (Z model, ES4): a mutating `orun run` that would compile and
	// execute a fresh full plan with no explicit selection is fail-closed.
	// During the deprecation window this warns and proceeds (Phase A); a later
	// release turns it into a hard error. --dry-run is the read-only escape.
	if !runDryRun && !runSelectionPresent(environment, planComponents, allEnvs, changedOnly, triggerName, fromCI, eventFile) {
		warnFailClosedRun()
	}
	if genErr := generatePlan(); genErr != nil {
		return nil, fmt.Errorf("failed to generate plan: %w", genErr)
	}
	plan, ok := objResolvePlan("latest")
	if !ok {
		return nil, fmt.Errorf("failed to load generated plan from the object graph")
	}
	noteRunPlanRevision(plan)
	return plan, nil
}

func noteRunPlanRevision(plan *model.Plan) {
	if plan == nil || plan.Metadata.Revision == nil {
		return
	}
	if key := strings.TrimSpace(plan.Metadata.Revision.Key); key != "" {
		runResolvedRevisionArg = key
	}
}

func resolveRunnerName(flagValue string) string {
	if normalized := executor.NormalizeRunnerName(flagValue); normalized != "" {
		return normalized
	}
	if normalized := executor.NormalizeRunnerName(runnerEnvValue()); normalized != "" {
		return normalized
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("GITHUB_ACTIONS")), "true") {
		return "github-actions"
	}
	return "local"
}

func shouldAutoUseGitHubActions(flagValue string, plan *model.Plan) bool {
	if !planUsesGitHubActions(plan) {
		return false
	}
	if executor.NormalizeRunnerName(flagValue) != "" {
		return false
	}
	if executor.NormalizeRunnerName(runnerEnvValue()) != "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("GITHUB_ACTIONS")), "true") {
		return false
	}
	return true
}

func planUsesGitHubActions(plan *model.Plan) bool {
	if plan == nil {
		return false
	}
	for _, job := range plan.Jobs {
		for _, step := range job.Steps {
			if strings.TrimSpace(step.Use) != "" {
				return true
			}
		}
	}
	return false
}

func runtimeContextForRunner(runnerName string) executor.RuntimeContext {
	switch executor.NormalizeRunnerName(runnerName) {
	case "docker":
		return executor.RuntimeContext{Runner: "docker", Environment: "container"}
	case "github-actions":
		return executor.RuntimeContext{Runner: "github-actions", Environment: "ci"}
	default:
		return executor.RuntimeContext{Runner: "local", Environment: "local"}
	}
}

func termIsInteractive() bool {
	info, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

func triggerTypeForRemoteRun() string {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("GITHUB_ACTIONS")), "true") {
		return "ci"
	}
	return "local"
}

// singleEnvironment returns the run's environment slug for the create call. The
// --env flag is a comma-separated job filter; only an unambiguous single value
// is a meaningful run environment, so a multi-env filter resolves to "" (the
// server treats environment as optional and registers it on first use).
func singleEnvironment(envFilter string) string {
	v := strings.TrimSpace(envFilter)
	if v == "" || strings.Contains(v, ",") {
		return ""
	}
	return v
}

// gitProvenanceForRun captures the git context recorded on a remote run. In CI
// it trusts the runner-provided GITHUB_SHA/GITHUB_REF; locally it probes the
// working tree (commit, symbolic ref, and whether the tree is dirty). All
// fields are best-effort — a missing repo yields empty provenance, never an
// error.
func gitProvenanceForRun(ctx context.Context, workDir string) (commit, ref string, dirty bool) {
	if sha := strings.TrimSpace(os.Getenv("GITHUB_SHA")); sha != "" {
		return sha, strings.TrimSpace(os.Getenv("GITHUB_REF")), false
	}
	if workDir == "" {
		workDir = "."
	}
	g := sourcectx.DefaultGit()
	if ok, _ := g.HasRepo(ctx, workDir); !ok {
		return "", "", false
	}
	commit, _ = g.HeadRevision(ctx, workDir)
	ref, _ = g.Ref(ctx, workDir)
	if tree, err := g.TreeHash(ctx, workDir); err == nil {
		if paths, err := g.DiffTreePaths(ctx, workDir, tree); err == nil && len(paths) > 0 {
			dirty = true
		}
	}
	return commit, ref, dirty
}

func loadPlan(path string) (*model.Plan, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read plan file %s: %w", path, err)
	}

	return parsePlanBytes(data, path)
}

func parsePlanBytes(data []byte, label string) (*model.Plan, error) {
	var plan model.Plan
	ext := filepath.Ext(label)
	switch ext {
	case ".yaml", ".yml":
		if err := yaml.Unmarshal(data, &plan); err != nil {
			return nil, fmt.Errorf("failed to parse YAML plan: %w", err)
		}
	default:
		if err := json.Unmarshal(data, &plan); err != nil {
			if yamlErr := yaml.Unmarshal(data, &plan); yamlErr != nil {
				return nil, fmt.Errorf("failed to parse plan file as JSON or YAML: %w", err)
			}
		}
	}

	return &plan, nil
}

func fileExistsCheck(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
