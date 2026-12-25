package gha

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/sourceplane/orun/internal/githubapi"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	actexpr "github.com/nektos/act/pkg/exprparser"
	actmodel "github.com/nektos/act/pkg/model"
	"github.com/sourceplane/orun/internal/cachehome"
	"github.com/sourceplane/orun/internal/fslock"
	"github.com/sourceplane/orun/internal/hostos"
	"github.com/sourceplane/orun/internal/model"
	"github.com/sourceplane/orun/internal/outtee"
	"github.com/sourceplane/orun/internal/procgroup"
	"golang.org/x/sync/singleflight"
)

const (
	containerWorkspacePath = "/github/workspace"
	containerWorkflowPath  = "/github/workflow"
	containerActionPath    = "/github/action"
	containerToolCachePath = "/github/toolcache"
)

type Options struct {
	CacheDir     string
	ToolCacheDir string
	HTTPClient   *http.Client
	// RefreshActions resolves every tag and branch reference against the
	// API this run, whatever the on-disk entry's age (orun run
	// --refresh-actions).
	RefreshActions bool
	// Warn receives notes the engine wants a person to see (a ref served
	// from a stale entry because the API could not be reached).
	Warn func(message string)
}

type ExecContext struct {
	Context      context.Context
	WorkspaceDir string
	WorkDir      string
	BaseEnv      map[string]string
	JobEnv       map[string]string
	StepEnv      map[string]string
	Env          map[string]string
	// SecretEnv carries the job's RESOLVED secret values (runner-integration.md
	// §1): the top env layer, merged after JobEnv and never interpolated —
	// values are opaque and already registered with the runner's redactor.
	SecretEnv map[string]string
}

type Engine struct {
	cacheDir     string
	toolCacheDir string
	httpClient   *http.Client

	mu           sync.Mutex
	jobs         map[string]*jobState
	pulledImages map[string]struct{}
	builtImages  map[string]string

	refCache       map[string]string
	refCacheMu     sync.RWMutex
	refreshActions bool
	warn           func(string)
	refResolveSF   singleflight.Group

	actionCache   map[string]*resolvedAction
	actionCacheMu sync.RWMutex
	actionFetchSF singleflight.Group

	// terraformSlots[i] is true while a live job holds Terraform plugin cache
	// slot i (terraformPluginCacheDir).
	terraformSlotsMu sync.Mutex
	terraformSlots   []bool
}

type jobState struct {
	id              string
	workspaceDir    string
	workDir         string
	tempDir         string
	fileCommandsDir string
	toolCacheDir    string
	globalEnv       map[string]string
	extraPath       []string
	stepResults     map[string]*actmodel.StepResult
	github          *actmodel.GithubContext
	runnerContext   map[string]interface{}
	secrets         map[string]string
	vars            map[string]string
	needs           map[string]actexpr.Needs
	posts           []*postAction
	actionNames     map[string]int
	masks           []string
	summary         strings.Builder
	basePath        string
	terraformSlot   terraformSlot

	actionDirs   map[string]string
	actionDirsMu sync.Mutex

	// lastCache is what the tool cache said about the job's last step: set
	// for a step that installs tools, cleared at every step's start.
	lastCache   cacheObservation
	lastCacheMu sync.Mutex

	// lastExports is what the job's last step left for the steps after it,
	// and whether another job on the machine could take it as its own.
	lastExports   stepExportRecord
	lastExportsMu sync.Mutex
}

// StepExports is what a step left for the steps after it: the environment
// it exported (GITHUB_ENV), the PATH entries it added (GITHUB_PATH) and its
// outputs (GITHUB_OUTPUT). The runner hands a setup action's exports from the
// job that ran it to the other jobs of the lane with the same step
// (specs/orun-cache-efficiency CE4).
type StepExports struct {
	Env     map[string]string
	Paths   []string
	Outputs map[string]string
}

// stepExportRecord is a step's exports with the engine's verdict on sharing
// them: shareable when no exported value points into the job's own
// temporary directory (its HOME, its RUNNER_TEMP, its action copies), which
// another job cannot see and which is removed with the job. setup-node's
// PATH entry is in the tool cache and shareable; pnpm/action-setup installs
// under RUNNER_TEMP and is not.
type stepExportRecord struct {
	exports   StepExports
	shareable bool
}

func (state *jobState) setExports(rec stepExportRecord) {
	state.lastExportsMu.Lock()
	state.lastExports = rec
	state.lastExportsMu.Unlock()
}

func (state *jobState) stepExports() stepExportRecord {
	state.lastExportsMu.Lock()
	defer state.lastExportsMu.Unlock()
	return state.lastExports
}

// recordExports computes what the step that just ran left behind, against
// the environment and PATH entries the job had before it.
func (state *jobState) recordExports(envBefore map[string]string, pathsBefore int, outputs map[string]string) {
	rec := stepExportRecord{exports: StepExports{Env: map[string]string{}, Outputs: map[string]string{}}, shareable: true}
	for key, value := range state.globalEnv {
		if before, ok := envBefore[key]; ok && before == value {
			continue
		}
		rec.exports.Env[key] = value
	}
	if pathsBefore < len(state.extraPath) {
		rec.exports.Paths = append([]string(nil), state.extraPath[pathsBefore:]...)
	}
	for key, value := range outputs {
		rec.exports.Outputs[key] = value
	}
	private := state.tempDir
	refersToJob := func(value string) bool {
		return private != "" && strings.Contains(value, private)
	}
	for _, value := range rec.exports.Env {
		if refersToJob(value) {
			rec.shareable = false
		}
	}
	for _, value := range rec.exports.Paths {
		if refersToJob(value) {
			rec.shareable = false
		}
	}
	for _, value := range rec.exports.Outputs {
		if refersToJob(value) {
			rec.shareable = false
		}
	}
	state.setExports(rec)
}

// cacheObservation is the tool cache's verdict on one setup action: observed
// only for an action that installs tools; hit when it added nothing to the
// cache, which means the tool it set up was already there.
type cacheObservation struct {
	observed bool
	hit      bool
}

func (state *jobState) setCacheObservation(obs cacheObservation) {
	state.lastCacheMu.Lock()
	state.lastCache = obs
	state.lastCacheMu.Unlock()
}

func (state *jobState) cacheObservation() cacheObservation {
	state.lastCacheMu.Lock()
	defer state.lastCacheMu.Unlock()
	return state.lastCache
}

type scope struct {
	job              *jobState
	baseActionDir    string
	workDir          string
	steps            map[string]*actmodel.StepResult
	inputs           map[string]interface{}
	actionRepository string
	actionRef        string
	actionPath       string
}

type actionInvocation struct {
	stepID      string
	displayName string
	actionName  string
	reference   ActionReference
	actionDir   string
	metadata    *ActionMetadata
	inputs      map[string]interface{}
	state       map[string]string
	workDir     string
}

type postAction struct {
	ifExpression string
	scope        *scope
	invocation   *actionInvocation
	// native runs the post step of an action the engine implements itself
	// (actions/cache's save), in place of a node or docker stage.
	native func(ExecContext) (string, error)
}

type stepSpec struct {
	ID               string
	Name             string
	Run              string
	Use              string
	With             map[string]interface{}
	Env              map[string]interface{}
	Shell            string
	WorkingDirectory string
	If               string
	ContinueOnError  bool
}

type stepExecutionResult struct {
	Output  string
	Outputs map[string]string
	State   map[string]string
}

type workflowCommandResult struct {
	Env     map[string]string
	Outputs map[string]string
	State   map[string]string
	Paths   []string
	Masks   []string
	Output  string
}

var actionNamePattern = regexp.MustCompile(`[^A-Za-z0-9_]+`)

func NewEngine(options Options) *Engine {
	cacheDir := strings.TrimSpace(options.CacheDir)
	if cacheDir == "" {
		cacheDir = cachehome.Actions()
	}
	toolCacheDir := strings.TrimSpace(options.ToolCacheDir)
	if toolCacheDir == "" {
		// The host runner's tool cache when it has one (a GitHub runner's,
		// with Node, Python and Go already installed), ORUN_TOOL_CACHE over
		// it, else orun's own (specs/orun-cache-efficiency F8).
		toolCacheDir = cachehome.ToolCache()
	}
	httpClient := options.HTTPClient
	if httpClient == nil {
		// No whole-request timeout: a tarball download is bounded by progress
		// (fetch.go, downloadIdleTimeout) and a ref resolve by its own context;
		// the transport still bounds the wait for a response's headers.
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.ResponseHeaderTimeout = 30 * time.Second
		httpClient = &http.Client{Transport: transport}
	}
	return &Engine{
		cacheDir:       cacheDir,
		toolCacheDir:   toolCacheDir,
		httpClient:     httpClient,
		jobs:           map[string]*jobState{},
		pulledImages:   map[string]struct{}{},
		builtImages:    map[string]string{},
		refCache:       map[string]string{},
		actionCache:    map[string]*resolvedAction{},
		refreshActions: options.RefreshActions,
		warn:           options.Warn,
	}
}

func (e *Engine) Prepare(ctx ExecContext) error {
	for _, dirPath := range []string{e.cacheDir, e.toolCacheDir} {
		if err := os.MkdirAll(dirPath, 0755); err != nil {
			return fmt.Errorf("create gha directory %s: %w", dirPath, err)
		}
	}
	return nil
}

func (e *Engine) Cleanup(ctx ExecContext) error {
	return nil
}

func (e *Engine) RunStep(ctx ExecContext, job model.PlanJob, step model.PlanStep) (string, error) {
	state, err := e.ensureJobState(ctx, job)
	if err != nil {
		return "", err
	}
	state.setCacheObservation(cacheObservation{})
	state.setExports(stepExportRecord{})

	envBefore := copyStringMap(state.globalEnv)
	pathsBefore := len(state.extraPath)
	result, err := e.runStep(ctx, state, state.rootScope(ctx.WorkDir), planStepToSpec(step), nil)
	if err == nil {
		state.recordExports(envBefore, pathsBefore, result.Outputs)
	}
	return strings.TrimRight(result.Output, "\n"), err
}

// LastStepExports is what the job's last step exported (its environment,
// PATH entries and outputs) and whether another job may take them as its
// own: not when a value points into the job's own temporary directory. The
// runner shares a lane's setup actions this way (specs/orun-cache-efficiency
// CE4).
func (e *Engine) LastStepExports(jobID string) (exports StepExports, shareable bool) {
	state := e.getJobState(jobID)
	if state == nil {
		return StepExports{}, false
	}
	rec := state.stepExports()
	return rec.exports, rec.shareable
}

// ImportStepExports applies another job's step exports to this job as if the
// step had run here: the environment and PATH entries reach every later
// step, and the outputs answer `steps.<id>.outputs.*`. The step's own
// post action, if any, stays with the job that ran it.
func (e *Engine) ImportStepExports(ctx ExecContext, job model.PlanJob, step model.PlanStep, exports StepExports) error {
	state, err := e.ensureJobState(ctx, job)
	if err != nil {
		return err
	}
	state.setCacheObservation(cacheObservation{})
	state.setExports(stepExportRecord{})
	for key, value := range exports.Env {
		state.globalEnv[key] = value
		if key == "PATH" {
			state.basePath = value
		}
	}
	state.extraPath = append(state.extraPath, exports.Paths...)
	result := &actmodel.StepResult{
		Outputs:    map[string]string{},
		Outcome:    actmodel.StepStatusSuccess,
		Conclusion: actmodel.StepStatusSuccess,
	}
	for key, value := range exports.Outputs {
		result.Outputs[key] = value
	}
	state.stepResults[specStepID(planStepToSpec(step))] = result
	return nil
}

// LastStepCacheHit reports what the tool cache said about the job's last
// step: observed is true only for a step that installs tools (a setup
// action); hit means it added nothing to the cache, so the tool it set up was
// already there. The runner counts cache hits from this rather than from the
// action's output, whose messages do not mean the same thing across actions
// (specs/orun-cache-efficiency F11).
func (e *Engine) LastStepCacheHit(jobID string) (hit bool, observed bool) {
	state := e.getJobState(jobID)
	if state == nil {
		return false, false
	}
	obs := state.cacheObservation()
	return obs.hit, obs.observed
}

func (e *Engine) FinalizeJob(ctx ExecContext, job model.PlanJob) (string, error) {
	state := e.getJobState(job.ID)
	if state == nil {
		return "", nil
	}
	defer e.deleteJobState(job.ID)
	defer os.RemoveAll(state.tempDir)
	defer e.releaseTerraformSlot(state.terraformSlot)

	outputs := make([]string, 0, len(state.posts))
	errs := make([]error, 0)
	for index := len(state.posts) - 1; index >= 0; index-- {
		output, err := e.runPostAction(ctx, state, state.posts[index])
		if strings.TrimSpace(output) != "" {
			outputs = append(outputs, output)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}

	return strings.Join(outputs, "\n"), errors.Join(errs...)
}

func (e *Engine) ensureJobState(ctx ExecContext, job model.PlanJob) (*jobState, error) {
	if state := e.getJobState(job.ID); state != nil {
		return state, nil
	}

	state, err := e.newJobState(ctx, job)
	if err != nil {
		return nil, err
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if current := e.jobs[job.ID]; current != nil {
		_ = os.RemoveAll(state.tempDir)
		e.releaseTerraformSlot(state.terraformSlot)
		return current, nil
	}
	e.jobs[job.ID] = state
	return state, nil
}

func (e *Engine) getJobState(jobID string) *jobState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.jobs[jobID]
}

func (e *Engine) deleteJobState(jobID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.jobs, jobID)
}

func (e *Engine) newJobState(ctx ExecContext, job model.PlanJob) (*jobState, error) {
	workspaceDir := strings.TrimSpace(ctx.WorkspaceDir)
	if workspaceDir == "" {
		workspaceDir = "."
	}
	resolvedWorkspace, err := filepath.Abs(workspaceDir)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace %s: %w", workspaceDir, err)
	}

	tempDir, err := os.MkdirTemp("", "orun-gha-"+sanitizePathComponent(job.ID)+"-")
	if err != nil {
		return nil, fmt.Errorf("create gha temp directory: %w", err)
	}
	fileCommandsDir := filepath.Join(tempDir, "file_commands")
	if err := os.MkdirAll(fileCommandsDir, 0755); err != nil {
		_ = os.RemoveAll(tempDir)
		return nil, fmt.Errorf("create file-command directory: %w", err)
	}

	homeDir := filepath.Join(tempDir, "home")
	if err := os.MkdirAll(homeDir, 0755); err != nil {
		_ = os.RemoveAll(tempDir)
		return nil, fmt.Errorf("create job home directory: %w", err)
	}

	baseEnv := copyStringMap(ctx.BaseEnv)
	repository, owner := detectRepository(ctx.Context, resolvedWorkspace)
	ref := firstNonEmpty(baseEnv["GITHUB_REF"], detectRef(ctx.Context, resolvedWorkspace), "refs/heads/main")
	sha := firstNonEmpty(baseEnv["GITHUB_SHA"], detectSHA(ctx.Context, resolvedWorkspace))
	refName, refType := deriveRefParts(ref)
	eventPath, eventPayload, err := ensureEventFile(tempDir, baseEnv["GITHUB_EVENT_PATH"], repository, owner, ref, sha, refName)
	if err != nil {
		_ = os.RemoveAll(tempDir)
		return nil, err
	}

	githubContext := &actmodel.GithubContext{
		Event:            eventPayload,
		EventPath:        eventPath,
		Workflow:         firstNonEmpty(baseEnv["GITHUB_WORKFLOW"], "orun"),
		RunAttempt:       firstNonEmpty(baseEnv["GITHUB_RUN_ATTEMPT"], "1"),
		RunID:            firstNonEmpty(baseEnv["GITHUB_RUN_ID"], strconv.FormatInt(time.Now().UnixNano(), 10)),
		RunNumber:        firstNonEmpty(baseEnv["GITHUB_RUN_NUMBER"], "1"),
		Actor:            firstNonEmpty(baseEnv["GITHUB_ACTOR"], hostos.Username(), "orun"),
		Repository:       firstNonEmpty(baseEnv["GITHUB_REPOSITORY"], repository),
		EventName:        firstNonEmpty(baseEnv["GITHUB_EVENT_NAME"], "workflow_dispatch"),
		Sha:              sha,
		Ref:              ref,
		RefName:          firstNonEmpty(baseEnv["GITHUB_REF_NAME"], refName),
		RefType:          firstNonEmpty(baseEnv["GITHUB_REF_TYPE"], refType),
		HeadRef:          baseEnv["GITHUB_HEAD_REF"],
		BaseRef:          baseEnv["GITHUB_BASE_REF"],
		Token:            baseEnv["GITHUB_TOKEN"],
		Workspace:        firstNonEmpty(baseEnv["GITHUB_WORKSPACE"], resolvedWorkspace),
		Action:           "",
		ActionPath:       "",
		ActionRepository: "",
		ActionRef:        "",
		Job:              job.ID,
		JobName:          job.ID,
		RepositoryOwner:  firstNonEmpty(baseEnv["GITHUB_REPOSITORY_OWNER"], owner),
		RetentionDays:    firstNonEmpty(baseEnv["GITHUB_RETENTION_DAYS"], "0"),
		RunnerPerflog:    firstNonEmpty(baseEnv["RUNNER_PERFLOG"], "/dev/null"),
		RunnerTrackingID: baseEnv["RUNNER_TRACKING_ID"],
		ServerURL:        firstNonEmpty(baseEnv["GITHUB_SERVER_URL"], "https://github.com"),
		APIURL:           firstNonEmpty(baseEnv["GITHUB_API_URL"], "https://api.github.com"),
		GraphQLURL:       firstNonEmpty(baseEnv["GITHUB_GRAPHQL_URL"], "https://api.github.com/graphql"),
	}

	runnerContext := map[string]interface{}{
		"os":         runnerOS(),
		"arch":       runnerArch(),
		"temp":       tempDir,
		"tool_cache": e.toolCacheDir,
		"name":       "orun",
	}

	globalEnv := copyStringMap(baseEnv)
	for key, value := range githubEnv(githubContext) {
		globalEnv[key] = value
	}
	globalEnv["RUNNER_TEMP"] = tempDir
	globalEnv["RUNNER_TOOL_CACHE"] = e.toolCacheDir
	globalEnv["RUNNER_OS"] = runnerOS()
	globalEnv["RUNNER_ARCH"] = runnerArch()
	globalEnv["HOME"] = homeDir
	if runtime.GOOS == "windows" {
		// Programs read USERPROFILE or the drive and path pair; Git Bash and
		// the tools it runs read HOME.
		drive := filepath.VolumeName(homeDir)
		globalEnv["USERPROFILE"] = homeDir
		globalEnv["HOMEDRIVE"] = drive
		globalEnv["HOMEPATH"] = strings.TrimPrefix(homeDir, drive)
	}

	// Per-job tool-install prefixes. Without these, `npm install -g pnpm`
	// (which kiox-action and many setup-* actions run) writes to the system
	// node prefix (e.g. /opt/homebrew/lib/node_modules), and parallel jobs
	// race there with ENOTEMPTY / TAR_ENTRY_ERROR. Mirroring GHA semantics:
	// each job gets its own HOME-scoped install prefix (GHA achieves this by
	// fresh per-job VMs); content-addressed caches (npm cache, pnpm store)
	// stay shared because concurrent reads + atomic writes are safe and that
	// matches GHA's warm-runner behavior. The Terraform plugin cache is the
	// exception: Terraform documents it as unsafe for concurrent `terraform
	// init`, so each job alive at once holds its own slot (orun#736).
	sharedCache := filepath.Join(e.cacheDir, "shared")
	terraformSlot := e.acquireTerraformSlot(sharedCache)
	keepSlot := false
	defer func() {
		if !keepSlot {
			e.releaseTerraformSlot(terraformSlot)
		}
	}()
	terraformPlugins := terraformPluginCacheDir(sharedCache, terraformSlot.index)
	npmGlobal := filepath.Join(homeDir, ".npm-global")
	pnpmHome := filepath.Join(homeDir, ".local", "share", "pnpm")
	for _, dir := range []string{
		npmGlobal,
		filepath.Join(npmGlobal, "bin"),
		pnpmHome,
		filepath.Join(sharedCache, "npm"),
		filepath.Join(sharedCache, "pnpm-store"),
		terraformPlugins,
	} {
		_ = os.MkdirAll(dir, 0o755)
	}
	globalEnv["npm_config_prefix"] = npmGlobal
	globalEnv["npm_config_cache"] = filepath.Join(sharedCache, "npm")
	globalEnv["NPM_CONFIG_PREFIX"] = npmGlobal
	globalEnv["NPM_CONFIG_CACHE"] = filepath.Join(sharedCache, "npm")
	globalEnv["PNPM_HOME"] = pnpmHome
	// pnpm reads its settings from npm_config_* variables; the pnpm_config_*
	// names are kept for the versions that read them. Without the first, pnpm
	// 10 kept a store under each job's HOME and downloaded every package per
	// job (specs/orun-cache-efficiency F7).
	globalEnv["npm_config_store_dir"] = filepath.Join(sharedCache, "pnpm-store")
	globalEnv["pnpm_config_store_dir"] = filepath.Join(sharedCache, "pnpm-store")
	globalEnv["PNPM_CONFIG_STORE_DIR"] = filepath.Join(sharedCache, "pnpm-store")
	globalEnv["TF_PLUGIN_CACHE_DIR"] = terraformPlugins
	// The caches the per-job HOME would otherwise hide from every job: the
	// toolchains whose caches are safe under concurrent use share one
	// directory per machine. A value the environment already carries wins
	// (specs/orun-cache-efficiency F6).
	for _, cache := range sharedToolchainCaches {
		if strings.TrimSpace(globalEnv[cache.key]) != "" {
			continue
		}
		dir := filepath.Join(sharedCache, cache.dir)
		_ = os.MkdirAll(dir, 0o755)
		globalEnv[cache.key] = dir
	}
	// Prepend per-job binary dirs so freshly-installed tools resolve before
	// any system copy. Actions can still extend PATH per-step via $GITHUB_PATH.
	npmBin := filepath.Join(npmGlobal, "bin")
	if existing := globalEnv["PATH"]; existing != "" {
		globalEnv["PATH"] = npmBin + string(os.PathListSeparator) + pnpmHome + string(os.PathListSeparator) + existing
	} else {
		globalEnv["PATH"] = npmBin + string(os.PathListSeparator) + pnpmHome
	}
	globalEnv["CI"] = "true"
	globalEnv["GITHUB_ACTIONS"] = "true"
	globalEnv["ACTIONS_RUNTIME_URL"] = firstNonEmpty(globalEnv["ACTIONS_RUNTIME_URL"], "https://orun.invalid/runtime")
	globalEnv["ACTIONS_RESULTS_URL"] = firstNonEmpty(globalEnv["ACTIONS_RESULTS_URL"], globalEnv["ACTIONS_RUNTIME_URL"])
	if globalEnv["ACTIONS_RUNTIME_TOKEN"] == "" {
		token, tokenErr := randomToken(16)
		if tokenErr != nil {
			_ = os.RemoveAll(tempDir)
			return nil, tokenErr
		}
		globalEnv["ACTIONS_RUNTIME_TOKEN"] = token
	}

	state := &jobState{
		id:              job.ID,
		workspaceDir:    resolvedWorkspace,
		workDir:         firstNonEmpty(ctx.WorkDir, resolvedWorkspace),
		tempDir:         tempDir,
		fileCommandsDir: fileCommandsDir,
		toolCacheDir:    e.toolCacheDir,
		globalEnv:       globalEnv,
		stepResults:     map[string]*actmodel.StepResult{},
		github:          githubContext,
		runnerContext:   runnerContext,
		secrets:         buildSecrets(globalEnv),
		vars:            map[string]string{},
		needs:           map[string]actexpr.Needs{},
		posts:           []*postAction{},
		actionNames:     map[string]int{},
		basePath:        globalEnv["PATH"],
		actionDirs:      map[string]string{},
		terraformSlot:   terraformSlot,
	}

	jobEvaluator := state.evaluator(state.rootScope(state.workDir), globalEnv, githubContext)
	for key, value := range interpolateStringMap(ctx.JobEnv, jobEvaluator) {
		state.globalEnv[key] = value
	}
	// Resolved secret env is the TOP layer (mirrors executor.MergeEnvironment
	// order in the runner: base < job < step < secret). Merged after JobEnv so
	// an injected secret always wins, and deliberately NOT interpolated —
	// values are opaque, never expression-evaluated, and already registered
	// with the runner's redactor before any step could echo them.
	for key, value := range ctx.SecretEnv {
		state.globalEnv[key] = value
	}
	if state.globalEnv["PATH"] != "" {
		state.basePath = state.globalEnv["PATH"]
	}

	keepSlot = true
	return state, nil
}

// terraformSlot is a job's Terraform plugin cache: its index names the
// directory, and the lock, when the machine's lock files could be taken,
// holds it against every other orun process on the host for the job's life.
type terraformSlot struct {
	index int
	lock  *fslock.Lock
}

// maxTerraformSlots bounds the lock files probed before falling back to the
// in-process slots; no host runs this many jobs at once.
const maxTerraformSlots = 1024

// acquireTerraformSlot returns the lowest Terraform plugin cache slot no live
// job holds — on the whole machine, not only in this process: slot N is the
// lock file beside its directory, taken without waiting, so two orun
// processes on one host (a matrix run, co-hosted lanes) never share a plugin
// cache under concurrent `terraform init` (specs/orun-cache-efficiency F4).
// A job running on its own always gets slot 0. Where the lock files cannot
// be taken (a read-only cache directory) the slots are kept per process, as
// before.
func (e *Engine) acquireTerraformSlot(sharedCache string) terraformSlot {
	if err := os.MkdirAll(sharedCache, 0o755); err == nil {
		for index := 0; index < maxTerraformSlots; index++ {
			lock, ok, err := fslock.TryAcquire(terraformPluginCacheDir(sharedCache, index) + ".lock")
			if err != nil {
				break
			}
			if ok {
				return terraformSlot{index: index, lock: lock}
			}
		}
	}
	e.terraformSlotsMu.Lock()
	defer e.terraformSlotsMu.Unlock()
	for slot, held := range e.terraformSlots {
		if !held {
			e.terraformSlots[slot] = true
			return terraformSlot{index: slot}
		}
	}
	e.terraformSlots = append(e.terraformSlots, true)
	return terraformSlot{index: len(e.terraformSlots) - 1}
}

func (e *Engine) releaseTerraformSlot(slot terraformSlot) {
	if slot.lock != nil {
		_ = slot.lock.Release()
		return
	}
	e.terraformSlotsMu.Lock()
	defer e.terraformSlotsMu.Unlock()
	if slot.index >= 0 && slot.index < len(e.terraformSlots) {
		e.terraformSlots[slot.index] = false
	}
}

// terraformPluginCacheDir is slot 0's shared directory, the one every job used
// before slots, and a sibling per extra slot. Slots outlive their jobs, so a
// lane's later jobs find the providers its earlier ones downloaded.
func terraformPluginCacheDir(sharedCache string, slot int) string {
	if slot == 0 {
		return filepath.Join(sharedCache, "terraform-plugins")
	}
	return filepath.Join(sharedCache, fmt.Sprintf("terraform-plugins-%d", slot))
}

func (state *jobState) rootScope(workDir string) *scope {
	return &scope{
		job:           state,
		baseActionDir: state.workspaceDir,
		workDir:       firstNonEmpty(workDir, state.workDir, state.workspaceDir),
		steps:         state.stepResults,
		inputs:        nil,
	}
}

func (current *scope) cloneWithAction(actionDir string, repository string, ref string, inputs map[string]interface{}, workDir string) *scope {
	return &scope{
		job:              current.job,
		baseActionDir:    current.baseActionDir,
		workDir:          firstNonEmpty(workDir, current.workDir),
		steps:            current.steps,
		inputs:           inputs,
		actionRepository: repository,
		actionRef:        ref,
		actionPath:       actionDir,
	}
}

func (current *scope) childCompositeScope(actionDir string, repository string, ref string, inputs map[string]interface{}, workDir string) *scope {
	return &scope{
		job:              current.job,
		baseActionDir:    actionDir,
		workDir:          firstNonEmpty(workDir, current.workDir),
		steps:            map[string]*actmodel.StepResult{},
		inputs:           inputs,
		actionRepository: repository,
		actionRef:        ref,
		actionPath:       actionDir,
	}
}

func (state *jobState) evaluator(scope *scope, env map[string]string, github *actmodel.GithubContext) *Evaluator {
	return NewEvaluator(EvaluationInput{
		Github:    github,
		Env:       env,
		JobStatus: scopeStatus(scope.steps),
		Steps:     scope.steps,
		Runner:    state.runnerContext,
		Secrets:   state.secrets,
		Vars:      state.vars,
		Inputs:    scope.inputs,
		Needs:     state.needs,
	})
}

func (state *jobState) githubForScope(scope *scope, actionName string) *actmodel.GithubContext {
	copy := *state.github
	copy.Action = actionName
	copy.ActionPath = scope.actionPath
	copy.ActionRepository = scope.actionRepository
	copy.ActionRef = scope.actionRef
	return &copy
}

func (state *jobState) nextActionName(base string) string {
	name := strings.TrimSpace(base)
	if name == "" {
		name = "action"
	}
	name = actionNamePattern.ReplaceAllString(name, "")
	if name == "" {
		name = "action"
	}
	count := state.actionNames[name]
	count++
	state.actionNames[name] = count
	if count == 1 {
		return name
	}
	return fmt.Sprintf("%s_%d", name, count)
}

// specStepID is the key a step's result is recorded under for
// `steps.<id>.outputs.*`: its id, else its name, else what it uses.
func specStepID(spec stepSpec) string {
	stepID := firstNonEmpty(strings.TrimSpace(spec.ID), strings.TrimSpace(spec.Name), strings.TrimSpace(spec.Use))
	if stepID == "" {
		stepID = "unnamed-step"
	}
	return stepID
}

func (e *Engine) runStep(ctx ExecContext, state *jobState, scope *scope, spec stepSpec, inheritedEnv map[string]string) (stepExecutionResult, error) {
	stepID := specStepID(spec)

	result := &actmodel.StepResult{
		Outputs:    map[string]string{},
		Outcome:    actmodel.StepStatusSuccess,
		Conclusion: actmodel.StepStatusSuccess,
	}
	scope.steps[stepID] = result

	if strings.TrimSpace(spec.If) != "" {
		githubContext := state.githubForScope(scope, state.nextActionName("eval"))
		ifEvaluator := state.evaluator(scope, mergeStringMaps(copyStringMap(state.globalEnv), inheritedEnv, githubEnv(githubContext)), githubContext)
		run, err := ifEvaluator.EvalBool(spec.If, actexpr.DefaultStatusCheckSuccess)
		if err != nil {
			result.Outcome = actmodel.StepStatusFailure
			result.Conclusion = actmodel.StepStatusFailure
			return stepExecutionResult{}, err
		}
		if !run {
			result.Outcome = actmodel.StepStatusSkipped
			result.Conclusion = actmodel.StepStatusSkipped
			return stepExecutionResult{}, nil
		}
	}

	var execution stepExecutionResult
	var err error
	if strings.TrimSpace(spec.Run) != "" {
		execution, err = e.executeRunStep(ctx, state, scope, spec, inheritedEnv)
	} else {
		execution, err = e.executeUsesStep(ctx, state, scope, spec, inheritedEnv)
	}

	if len(execution.Outputs) > 0 {
		result.Outputs = execution.Outputs
	}
	if err != nil {
		result.Outcome = actmodel.StepStatusFailure
		if spec.ContinueOnError {
			result.Conclusion = actmodel.StepStatusSuccess
			return execution, nil
		}
		result.Conclusion = actmodel.StepStatusFailure
		return execution, err
	}

	result.Outcome = actmodel.StepStatusSuccess
	result.Conclusion = actmodel.StepStatusSuccess
	return execution, nil
}

func (e *Engine) executeRunStep(ctx ExecContext, state *jobState, scope *scope, spec stepSpec, inheritedEnv map[string]string) (stepExecutionResult, error) {
	requireShell := scope.actionPath != ""
	actionName := state.nextActionName("__run")
	githubContext := state.githubForScope(scope, actionName)
	baseEnv := mergeStringMaps(copyStringMap(state.globalEnv), inheritedEnv, githubEnv(githubContext))
	evaluator := state.evaluator(scope, baseEnv, githubContext)
	stepEnv := interpolateInterfaceMap(spec.Env, evaluator)
	commandEnv := mergeStringMaps(copyStringMap(state.globalEnv), inheritedEnv, githubEnv(githubContext), stepEnv)
	applyExtraPath(commandEnv, state.extraPath)

	files, err := NewStepFiles(state.fileCommandsDir)
	if err != nil {
		return stepExecutionResult{}, err
	}
	commandEnv["GITHUB_ENV"] = files.HostEnv
	commandEnv["ORUN_ENV"] = files.HostEnv
	commandEnv["GITHUB_OUTPUT"] = files.HostOutput
	commandEnv["GITHUB_PATH"] = files.HostPath
	commandEnv["GITHUB_STATE"] = files.HostState
	commandEnv["GITHUB_STEP_SUMMARY"] = files.HostSummary

	workingDirectory := resolveWorkingDirectory(scope.workDir, spec.WorkingDirectory, evaluator)
	command, arguments, cleanup, err := prepareShellCommand(spec.Shell, evaluator.Interpolate(spec.Run), workingDirectory, state.tempDir, commandEnv, requireShell)
	if err != nil {
		return stepExecutionResult{}, err
	}
	defer cleanup()

	live := liveCommands(ctx.Context, state.masks)
	rawOutput, runErr := runProcessTee(firstNonEmptyContext(ctx.Context), live.sink(), command, arguments, workingDirectory, commandEnv)
	live.Close()
	legacy := processWorkflowCommands(rawOutput, state.masks)
	state.masks = append(state.masks, legacy.Masks...)
	fileCommands, err := files.Parse()
	if err != nil {
		return stepExecutionResult{Output: legacy.Output, Outputs: legacy.Outputs, State: legacy.State}, err
	}

	state.applyCommandEnv(fileCommands.Env)
	state.applyCommandEnv(legacy.Env)
	state.extraPath = append(state.extraPath, fileCommands.Paths...)
	state.extraPath = append(state.extraPath, legacy.Paths...)
	state.summary.WriteString(fileCommands.Summary)

	outputs := mergeStringMaps(legacy.Outputs, fileCommands.Outputs)
	return stepExecutionResult{Output: legacy.Output, Outputs: outputs, State: mergeStringMaps(legacy.State, fileCommands.State)}, runErr
}

func (e *Engine) executeUsesStep(ctx ExecContext, state *jobState, scope *scope, spec stepSpec, inheritedEnv map[string]string) (stepExecutionResult, error) {
	baseEnv := mergeStringMaps(copyStringMap(state.globalEnv), inheritedEnv)
	useEvaluator := state.evaluator(scope, baseEnv, state.githubForScope(scope, state.nextActionName("resolve")))
	useValue := useEvaluator.Interpolate(spec.Use)

	// actions/cache is run by the engine itself: GitHub's cache service is
	// not reachable from orun, so the real action restored nothing
	// (specs/orun-cache-efficiency CE7).
	if ref, perr := ParseActionReference(useValue); perr == nil {
		if kind, native := nativeCacheKind(ref); native {
			return e.executeNativeCacheAction(ctx, state, scope, spec, inheritedEnv, ref, kind)
		}
	}

	apiURL, token := state.github.APIURL, state.github.Token
	if pass, ok := githubapi.GatewayPass(); ok && token == "" {
		// To download the action. The action itself is told of neither.
		apiURL, token = githubapi.Base(), pass
	}
	resolved, err := e.resolveAction(firstNonEmptyContext(ctx.Context), scope.baseActionDir, apiURL, token, useValue)
	if err != nil {
		return stepExecutionResult{}, err
	}

	if resolved.Reference.Kind == referenceKindDocker {
		return e.executeDockerURLStep(ctx, state, scope, spec, inheritedEnv, resolved.Reference)
	}

	actionDir, err := e.materializeAction(state, resolved)
	if err != nil {
		return stepExecutionResult{}, err
	}
	if actionDir == "" {
		actionDir = resolved.ActionDir
	}

	actionScope := scope.cloneWithAction(actionDir, resolved.Reference.Repository(), resolved.Reference.Ref, nil, scope.workDir)
	actionName := state.nextActionName(actionBaseName(spec, resolved.Reference))
	githubContext := state.githubForScope(actionScope, actionName)
	actionEnvBase := mergeStringMaps(copyStringMap(state.globalEnv), inheritedEnv, githubEnv(githubContext))
	actionEvaluator := state.evaluator(actionScope, actionEnvBase, githubContext)
	stepEnv := interpolateInterfaceMap(spec.Env, actionEvaluator)
	actionEnvBase = mergeStringMaps(actionEnvBase, stepEnv)
	actionEvaluator = state.evaluator(actionScope, actionEnvBase, githubContext)
	inputs, inputEnv, err := prepareInputs(spec.With, resolved.Metadata.Inputs, actionEvaluator)
	if err != nil {
		return stepExecutionResult{}, err
	}
	actionScope.inputs = inputs

	invocation := &actionInvocation{
		stepID:      firstNonEmpty(strings.TrimSpace(spec.ID), strings.TrimSpace(spec.Name), strings.TrimSpace(spec.Use), actionName),
		displayName: firstNonEmpty(strings.TrimSpace(spec.Name), strings.TrimSpace(spec.Use), actionName),
		actionName:  actionName,
		reference:   resolved.Reference,
		actionDir:   actionDir,
		metadata:    resolved.Metadata,
		inputs:      inputs,
		state:       map[string]string{},
		workDir:     scope.workDir,
	}
	sharedEnv := mergeStringMaps(stepEnv, inputEnv)

	switch resolved.Metadata.Runs.Using {
	case "node12", "node16", "node20", "node24":
		defer e.lockToolCache(firstNonEmptyContext(ctx.Context), resolved.Reference)()
		before := e.toolCacheSnapshot(resolved.Reference)
		result, err := e.executeNodeAction(ctx, state, actionScope, invocation, sharedEnv)
		state.observeToolCache(before, e.toolCacheSnapshot(resolved.Reference))
		return result, err
	case "composite":
		// Not locked: its own uses: steps lock themselves, and holding the lock
		// across them would deadlock on a setup action nested inside.
		return e.executeCompositeAction(ctx, state, scope, resolved, invocation, sharedEnv)
	case "docker":
		defer e.lockToolCache(firstNonEmptyContext(ctx.Context), resolved.Reference)()
		before := e.toolCacheSnapshot(resolved.Reference)
		result, err := e.executeDockerAction(ctx, state, actionScope, invocation, sharedEnv)
		state.observeToolCache(before, e.toolCacheSnapshot(resolved.Reference))
		return result, err
	default:
		return stepExecutionResult{}, fmt.Errorf("unsupported action runtime %q in %s", resolved.Metadata.Runs.Using, resolved.ActionDir)
	}
}

func (e *Engine) executeNodeAction(ctx ExecContext, state *jobState, scope *scope, invocation *actionInvocation, sharedEnv map[string]string) (stepExecutionResult, error) {
	if invocation.metadata.Runs.Post != "" {
		state.posts = append(state.posts, &postAction{ifExpression: invocation.metadata.Runs.PostIf, scope: scope, invocation: invocation})
	}

	if strings.TrimSpace(invocation.metadata.Runs.Pre) != "" {
		if _, _, _, err := e.runNodeStage(ctx, state, scope, invocation, sharedEnv, invocation.metadata.Runs.Pre); err != nil {
			return stepExecutionResult{}, err
		}
	}

	output, outputs, stateValues, err := e.runNodeStage(ctx, state, scope, invocation, sharedEnv, invocation.metadata.Runs.Main)
	for key, value := range stateValues {
		invocation.state[key] = value
	}
	return stepExecutionResult{Output: output, Outputs: outputs, State: stateValues}, err
}

func (e *Engine) runNodeStage(ctx ExecContext, state *jobState, scope *scope, invocation *actionInvocation, sharedEnv map[string]string, entry string) (string, map[string]string, map[string]string, error) {
	if strings.TrimSpace(entry) == "" {
		return "", nil, nil, fmt.Errorf("node action %s does not define an entrypoint", invocation.displayName)
	}

	githubContext := state.githubForScope(scope, invocation.actionName)
	env := mergeStringMaps(copyStringMap(state.globalEnv), sharedEnv, githubEnv(githubContext), inputEnv(invocation.inputs), stateEnv(invocation.state))
	applyExtraPath(env, state.extraPath)

	files, err := NewStepFiles(state.fileCommandsDir)
	if err != nil {
		return "", nil, nil, err
	}
	env["GITHUB_ENV"] = files.HostEnv
	env["ORUN_ENV"] = files.HostEnv
	env["GITHUB_OUTPUT"] = files.HostOutput
	env["GITHUB_PATH"] = files.HostPath
	env["GITHUB_STATE"] = files.HostState
	env["GITHUB_STEP_SUMMARY"] = files.HostSummary

	nodePath, err := lookPathWithEnv("node", env)
	if err != nil {
		return "", nil, nil, fmt.Errorf("node runtime is required for %s: %w", invocation.displayName, err)
	}

	entryPath := filepath.Join(invocation.actionDir, filepath.FromSlash(entry))
	live := liveCommands(ctx.Context, state.masks)
	rawOutput, runErr := runProcessTee(firstNonEmptyContext(ctx.Context), live.sink(), nodePath, []string{entryPath}, invocation.actionDir, env)
	live.Close()
	legacy := processWorkflowCommands(rawOutput, state.masks)
	state.masks = append(state.masks, legacy.Masks...)
	fileCommands, err := files.Parse()
	if err != nil {
		return legacy.Output, legacy.Outputs, legacy.State, err
	}

	state.applyCommandEnv(fileCommands.Env)
	state.applyCommandEnv(legacy.Env)
	state.extraPath = append(state.extraPath, fileCommands.Paths...)
	state.extraPath = append(state.extraPath, legacy.Paths...)
	state.summary.WriteString(fileCommands.Summary)

	return legacy.Output, mergeStringMaps(legacy.Outputs, fileCommands.Outputs), mergeStringMaps(legacy.State, fileCommands.State), runErr
}

func (e *Engine) executeCompositeAction(ctx ExecContext, state *jobState, parentScope *scope, resolved *resolvedAction, invocation *actionInvocation, sharedEnv map[string]string) (stepExecutionResult, error) {
	compositeScope := parentScope.childCompositeScope(invocation.actionDir, resolved.Reference.Repository(), resolved.Reference.Ref, invocation.inputs, parentScope.workDir)

	var combinedOutput []string
	for index, child := range resolved.Metadata.Runs.Steps {
		spec := compositeStepToSpec(child, index)
		result, err := e.runStep(ctx, state, compositeScope, spec, sharedEnv)
		if strings.TrimSpace(result.Output) != "" {
			combinedOutput = append(combinedOutput, result.Output)
		}
		if err != nil {
			return stepExecutionResult{Output: strings.Join(combinedOutput, "\n")}, err
		}
	}

	githubContext := state.githubForScope(compositeScope, invocation.actionName)
	evaluator := state.evaluator(compositeScope, mergeStringMaps(copyStringMap(state.globalEnv), sharedEnv, githubEnv(githubContext)), githubContext)
	outputs := map[string]string{}
	for name, output := range resolved.Metadata.Outputs {
		outputs[name] = evaluator.Interpolate(output.Value)
	}

	return stepExecutionResult{Output: strings.Join(combinedOutput, "\n"), Outputs: outputs}, nil
}

func (e *Engine) executeDockerURLStep(ctx ExecContext, state *jobState, scope *scope, spec stepSpec, inheritedEnv map[string]string, reference ActionReference) (stepExecutionResult, error) {
	githubContext := state.githubForScope(scope, state.nextActionName("docker"))
	evaluator := state.evaluator(scope, mergeStringMaps(copyStringMap(state.globalEnv), inheritedEnv, githubEnv(githubContext)), githubContext)
	stepEnv := interpolateInterfaceMap(spec.Env, evaluator)
	args := dockerArgs(spec.With, evaluator)
	output, outputs, stateValues, err := e.runDockerContainer(ctx, state, githubContext, "docker://"+reference.Image, reference.Image, "", args, mergeStringMaps(inheritedEnv, stepEnv), nil)
	return stepExecutionResult{Output: output, Outputs: outputs, State: stateValues}, err
}

func (e *Engine) executeDockerAction(ctx ExecContext, state *jobState, scope *scope, invocation *actionInvocation, sharedEnv map[string]string) (stepExecutionResult, error) {
	metadata := invocation.metadata
	if metadata.Runs.PostEntrypoint != "" {
		state.posts = append(state.posts, &postAction{ifExpression: metadata.Runs.PostIf, scope: scope, invocation: invocation})
	}

	if strings.TrimSpace(metadata.Runs.PreEntrypoint) != "" {
		if _, _, _, err := e.runDockerActionStage(ctx, state, scope, invocation, sharedEnv, metadata.Runs.PreEntrypoint); err != nil {
			return stepExecutionResult{}, err
		}
	}

	output, outputs, stateValues, err := e.runDockerActionStage(ctx, state, scope, invocation, sharedEnv, metadata.Runs.Entrypoint)
	for key, value := range stateValues {
		invocation.state[key] = value
	}
	return stepExecutionResult{Output: output, Outputs: outputs, State: stateValues}, err
}

func (e *Engine) runDockerActionStage(ctx ExecContext, state *jobState, scope *scope, invocation *actionInvocation, sharedEnv map[string]string, entrypoint string) (string, map[string]string, map[string]string, error) {
	metadata := invocation.metadata
	githubContext := state.githubForScope(scope, invocation.actionName)
	baseEnv := mergeStringMaps(copyStringMap(state.globalEnv), sharedEnv, githubEnv(githubContext), inputEnv(invocation.inputs), stateEnv(invocation.state))
	evaluator := state.evaluator(scope, baseEnv, githubContext)
	actionEnv := interpolateStringMap(metadata.Runs.Env, evaluator)
	args := make([]string, 0, len(metadata.Runs.Args))
	for _, arg := range metadata.Runs.Args {
		args = append(args, evaluator.Interpolate(arg))
	}

	image := evaluator.Interpolate(metadata.Runs.Image)
	resolvedImage, mounts, err := e.resolveDockerImage(firstNonEmptyContext(ctx.Context), invocation.actionDir, image)
	if err != nil {
		return "", nil, nil, err
	}
	return e.runDockerContainer(ctx, state, githubContext, image, resolvedImage, entrypoint, args, mergeStringMaps(sharedEnv, actionEnv), mounts)
}

func (e *Engine) runDockerContainer(ctx ExecContext, state *jobState, githubContext *actmodel.GithubContext, imageLabel string, image string, entrypoint string, args []string, additionalEnv map[string]string, extraMounts []string) (string, map[string]string, map[string]string, error) {
	files, err := NewStepFiles(state.fileCommandsDir)
	if err != nil {
		return "", nil, nil, err
	}

	hostEventPath := state.github.EventPath
	eventMountDir := filepath.Dir(hostEventPath)
	eventName := filepath.Base(hostEventPath)
	containerEventPath := filepath.ToSlash(filepath.Join(containerWorkflowPath, eventName))

	env := mergeStringMaps(copyStringMap(state.globalEnv), additionalEnv, githubEnv(githubContext))
	env["GITHUB_ENV"] = files.ContainerEnv
	env["ORUN_ENV"] = files.ContainerEnv
	env["GITHUB_OUTPUT"] = files.ContainerOutput
	env["GITHUB_PATH"] = files.ContainerPath
	env["GITHUB_STATE"] = files.ContainerState
	env["GITHUB_STEP_SUMMARY"] = files.ContainerSummary
	env["GITHUB_WORKSPACE"] = containerWorkspacePath
	env["GITHUB_EVENT_PATH"] = containerEventPath
	env["RUNNER_TEMP"] = containerWorkflowPath
	env["RUNNER_TOOL_CACHE"] = containerToolCachePath
	if env["GITHUB_ACTION_PATH"] != "" {
		env["GITHUB_ACTION_PATH"] = containerActionPath
	}
	applyExtraPath(env, state.extraPath)

	if err := e.pullImage(firstNonEmptyContext(ctx.Context), image); err != nil {
		return "", nil, nil, err
	}

	dockerPath, err := lookPathWithEnv("docker", env)
	if err != nil {
		return "", nil, nil, fmt.Errorf("docker is required for docker-based actions: %w", err)
	}

	command := []string{"run", "--rm", "-v", state.workspaceDir + ":" + containerWorkspacePath, "-v", state.fileCommandsDir + ":" + containerFileCommandRoot, "-v", eventMountDir + ":" + containerWorkflowPath, "-v", state.toolCacheDir + ":" + containerToolCachePath, "-w", containerWorkspacePath}
	if githubContext.ActionPath != "" {
		command = append(command, "-v", githubContext.ActionPath+":"+containerActionPath)
	}
	command = append(command, extraMounts...)

	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if hostos.HostOnlyEnv(key) {
			continue
		}
		command = append(command, "-e", key+"="+env[key])
	}
	if strings.TrimSpace(entrypoint) != "" {
		command = append(command, "--entrypoint", entrypoint)
	}
	command = append(command, image)
	command = append(command, args...)

	live := liveCommands(ctx.Context, state.masks)
	rawOutput, runErr := runProcessTee(firstNonEmptyContext(ctx.Context), live.sink(), dockerPath, command, state.workspaceDir, nil)
	live.Close()
	legacy := processWorkflowCommands(rawOutput, state.masks)
	state.masks = append(state.masks, legacy.Masks...)
	fileCommands, err := files.Parse()
	if err != nil {
		return legacy.Output, legacy.Outputs, legacy.State, err
	}

	state.applyCommandEnv(fileCommands.Env)
	state.applyCommandEnv(legacy.Env)
	state.extraPath = append(state.extraPath, fileCommands.Paths...)
	state.extraPath = append(state.extraPath, legacy.Paths...)
	state.summary.WriteString(fileCommands.Summary)

	return legacy.Output, mergeStringMaps(legacy.Outputs, fileCommands.Outputs), mergeStringMaps(legacy.State, fileCommands.State), runErr
}

func (e *Engine) runPostAction(ctx ExecContext, state *jobState, action *postAction) (string, error) {
	result := action.scope.steps[action.invocation.stepID]
	if result == nil || result.Conclusion == actmodel.StepStatusSkipped {
		return "", nil
	}

	githubContext := state.githubForScope(action.scope, action.invocation.actionName)
	evaluator := state.evaluator(action.scope, mergeStringMaps(copyStringMap(state.globalEnv), githubEnv(githubContext)), githubContext)
	run, err := evaluator.EvalBool(action.ifExpression, actexpr.DefaultStatusCheckAlways)
	if err != nil {
		return "", err
	}
	if !run {
		return "", nil
	}
	if action.native != nil {
		return action.native(ctx)
	}

	switch action.invocation.metadata.Runs.Using {
	case "node12", "node16", "node20", "node24":
		output, _, _, err := e.runNodeStage(ctx, state, action.scope, action.invocation, nil, action.invocation.metadata.Runs.Post)
		return output, err
	case "docker":
		output, _, _, err := e.runDockerActionStage(ctx, state, action.scope, action.invocation, nil, action.invocation.metadata.Runs.PostEntrypoint)
		return output, err
	default:
		return "", nil
	}
}

func (e *Engine) resolveDockerImage(ctx context.Context, actionDir string, image string) (string, []string, error) {
	trimmed := strings.TrimSpace(image)
	if trimmed == "" {
		return "", nil, fmt.Errorf("docker action image is empty")
	}
	if strings.HasPrefix(trimmed, "docker://") {
		resolved := strings.TrimSpace(strings.TrimPrefix(trimmed, "docker://"))
		if err := e.pullImage(ctx, resolved); err != nil {
			return "", nil, err
		}
		return resolved, nil, nil
	}

	localPath := filepath.Join(actionDir, filepath.FromSlash(trimmed))
	if info, err := os.Stat(localPath); err == nil && !info.IsDir() {
		imageID, buildErr := e.buildDockerfile(ctx, actionDir, localPath)
		if buildErr != nil {
			return "", nil, buildErr
		}
		return imageID, nil, nil
	}

	if err := e.pullImage(ctx, trimmed); err != nil {
		return "", nil, err
	}
	return trimmed, nil, nil
}

func (e *Engine) pullImage(ctx context.Context, image string) error {
	e.mu.Lock()
	if _, ok := e.pulledImages[image]; ok {
		e.mu.Unlock()
		return nil
	}
	e.mu.Unlock()

	dockerPath, err := exec.LookPath("docker")
	if err != nil {
		return fmt.Errorf("docker is not available: %w", err)
	}
	if _, err := runProcess(ctx, dockerPath, []string{"pull", image}, "", nil); err != nil {
		return fmt.Errorf("pull docker image %s: %w", image, err)
	}

	e.mu.Lock()
	e.pulledImages[image] = struct{}{}
	e.mu.Unlock()
	return nil
}

func (e *Engine) buildDockerfile(ctx context.Context, actionDir string, dockerfilePath string) (string, error) {
	e.mu.Lock()
	if imageID, ok := e.builtImages[dockerfilePath]; ok {
		e.mu.Unlock()
		return imageID, nil
	}
	e.mu.Unlock()

	dockerPath, err := exec.LookPath("docker")
	if err != nil {
		return "", fmt.Errorf("docker is not available: %w", err)
	}

	output, err := runProcess(ctx, dockerPath, []string{"build", "-q", "-f", dockerfilePath, actionDir}, actionDir, nil)
	if err != nil {
		return "", fmt.Errorf("build docker action image from %s: %w", dockerfilePath, err)
	}
	imageID := strings.TrimSpace(output)
	if imageID == "" {
		return "", fmt.Errorf("build docker action image from %s returned an empty image id", dockerfilePath)
	}

	e.mu.Lock()
	e.builtImages[dockerfilePath] = imageID
	e.mu.Unlock()
	return imageID, nil
}

func (state *jobState) applyCommandEnv(values map[string]string) {
	for key, value := range values {
		upper := strings.ToUpper(key)
		if upper == "NODE_OPTIONS" {
			continue
		}
		if strings.HasPrefix(upper, "GITHUB_") || strings.HasPrefix(upper, "RUNNER_") {
			if upper != "CI" {
				continue
			}
		}
		if strings.HasPrefix(upper, "ORUN_") {
			continue
		}
		state.globalEnv[key] = value
		if key == "PATH" {
			state.basePath = value
		}
	}
}

func newWorkflowCommandResult() workflowCommandResult {
	return workflowCommandResult{
		Env:     map[string]string{},
		Outputs: map[string]string{},
		State:   map[string]string{},
		Paths:   []string{},
		Masks:   []string{},
	}
}

func processWorkflowCommands(output string, existingMasks []string) workflowCommandResult {
	result := newWorkflowCommandResult()
	masks := append([]string{}, existingMasks...)
	lines := strings.Split(output, "\n")
	sanitized := make([]string, 0, len(lines))
	for _, line := range lines {
		if out, keep := sanitizeWorkflowLine(line, &masks, &result); keep {
			sanitized = append(sanitized, out)
		}
	}
	result.Output = strings.Join(sanitized, "\n")
	return result
}

// sanitizeWorkflowLine is one line of a step's output as the step's log
// shows it: a workflow command applied to result (and to masks, which then
// mask every later line) and rendered or dropped, any other line masked.
// keep is false for a line the log does not show. processWorkflowCommands
// and the live stream (commandStream, saas-live-runs LR8) share it, so a
// step's live log and its recorded log are the same text.
func sanitizeWorkflowLine(line string, masks *[]string, result *workflowCommandResult) (string, bool) {
	name, properties, arg, ok := parseWorkflowCommand(line)
	if !ok {
		return applyMasks(line, *masks), true
	}
	rendered := ""
	switch strings.ToLower(name) {
	case "add-mask":
		if arg != "" {
			result.Masks = append(result.Masks, arg)
			*masks = append(*masks, arg)
		}
	case "set-output":
		if outputName := properties["name"]; outputName != "" {
			result.Outputs[outputName] = arg
		}
	case "save-state":
		if stateName := properties["name"]; stateName != "" {
			result.State[stateName] = arg
		}
	case "add-path":
		if arg != "" {
			result.Paths = append(result.Paths, arg)
		}
	case "set-env":
		if envName := properties["name"]; envName != "" {
			result.Env[envName] = arg
		}
	case "notice", "warning", "error":
		if arg != "" {
			rendered = fmt.Sprintf("%s: %s", strings.ToLower(name), arg)
		}
	case "group", "endgroup", "debug", "echo":
		// Suppress workflow-command noise from compact console output.
	default:
		if arg != "" {
			rendered = arg
		}
	}
	if rendered == "" {
		return "", false
	}
	return applyMasks(rendered, *masks), true
}

func parseWorkflowCommand(line string) (string, map[string]string, string, bool) {
	if !strings.HasPrefix(line, "::") {
		return "", nil, "", false
	}
	payload := strings.TrimPrefix(line, "::")
	separator := strings.Index(payload, "::")
	if separator < 0 {
		return "", nil, "", false
	}
	header := payload[:separator]
	arg := decodeCommandValue(payload[separator+2:])
	name := header
	properties := map[string]string{}
	if space := strings.IndexByte(header, ' '); space >= 0 {
		name = header[:space]
		for _, part := range strings.Split(header[space+1:], ",") {
			key, value, ok := strings.Cut(part, "=")
			if !ok {
				continue
			}
			properties[key] = decodeCommandValue(value)
		}
	}
	return name, properties, arg, true
}

func decodeCommandValue(value string) string {
	replacer := strings.NewReplacer("%25", "%", "%0D", "\r", "%0d", "\r", "%0A", "\n", "%0a", "\n", "%3A", ":", "%3a", ":", "%2C", ",", "%2c", ",", "%2B", "+", "%2b", "+", "%2F", "/", "%2f", "/", "%3D", "=", "%3d", "=", "%20", " ")
	return replacer.Replace(value)
}

func applyMasks(input string, masks []string) string {
	masked := input
	for _, mask := range masks {
		if mask == "" {
			continue
		}
		masked = strings.ReplaceAll(masked, mask, "***")
	}
	return masked
}

func planStepToSpec(step model.PlanStep) stepSpec {
	return stepSpec{
		ID:    step.ID,
		Name:  step.Name,
		Run:   step.Run,
		Use:   step.Use,
		With:  step.With,
		Env:   step.Env,
		Shell: step.Shell,
		// The runner already resolved the plan step's `working-directory`
		// against the job's directory and handed the result to this engine as
		// its working directory; applying it here again joined a relative
		// value twice (`../..` from apps/x ran two directories above the
		// repository). Composite action steps keep theirs: those are relative
		// to the action's own scope.
		WorkingDirectory: "",
	}
}

func compositeStepToSpec(step CompositeActionStep, index int) stepSpec {
	id := strings.TrimSpace(step.ID)
	if id == "" {
		id = fmt.Sprintf("composite-step-%d", index+1)
	}
	return stepSpec{
		ID:               id,
		Name:             step.Name,
		Run:              step.Run,
		Use:              step.Uses,
		With:             step.With,
		Env:              step.Env,
		Shell:            step.Shell,
		WorkingDirectory: step.WorkingDirectory,
		If:               step.If,
		ContinueOnError:  step.ContinueOnError,
	}
}

func prepareInputs(provided map[string]interface{}, defined map[string]ActionInput, evaluator *Evaluator) (map[string]interface{}, map[string]string, error) {
	values := map[string]string{}
	for key, value := range provided {
		values[key] = interpolateArbitraryValue(value, evaluator)
	}
	for key, input := range defined {
		if _, ok := values[key]; ok {
			continue
		}
		if input.Default != nil {
			values[key] = interpolateArbitraryValue(input.Default, evaluator)
			continue
		}
		if input.Required {
			return nil, nil, fmt.Errorf("required input %q is missing", key)
		}
		values[key] = ""
	}

	inputs := make(map[string]interface{}, len(values))
	inputEnvValues := make(map[string]string, len(values))
	for key, value := range values {
		inputs[key] = value
		inputEnvValues[inputEnvKey(key)] = value
	}
	return inputs, inputEnvValues, nil
}

func inputEnv(values map[string]interface{}) map[string]string {
	if len(values) == 0 {
		return nil
	}
	env := make(map[string]string, len(values))
	for key, value := range values {
		env[inputEnvKey(key)] = stringifyValue(value)
	}
	return env
}

func stateEnv(values map[string]string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	env := make(map[string]string, len(values))
	for key, value := range values {
		env["STATE_"+key] = value
	}
	return env
}

func dockerArgs(values map[string]interface{}, evaluator *Evaluator) []string {
	if len(values) == 0 {
		return nil
	}
	raw, ok := values["args"]
	if !ok {
		return nil
	}
	switch typed := raw.(type) {
	case []string:
		arguments := make([]string, 0, len(typed))
		for _, value := range typed {
			arguments = append(arguments, evaluator.Interpolate(value))
		}
		return arguments
	case []interface{}:
		arguments := make([]string, 0, len(typed))
		for _, value := range typed {
			arguments = append(arguments, interpolateArbitraryValue(value, evaluator))
		}
		return arguments
	default:
		resolved := interpolateArbitraryValue(raw, evaluator)
		if resolved == "" {
			return nil
		}
		return strings.Fields(resolved)
	}
}

func interpolateStringMap(values map[string]string, evaluator *Evaluator) map[string]string {
	if len(values) == 0 {
		return nil
	}
	resolved := make(map[string]string, len(values))
	for key, value := range values {
		resolved[key] = evaluator.Interpolate(value)
	}
	return resolved
}

func interpolateInterfaceMap(values map[string]interface{}, evaluator *Evaluator) map[string]string {
	if len(values) == 0 {
		return nil
	}
	resolved := make(map[string]string, len(values))
	for key, value := range values {
		resolved[key] = interpolateArbitraryValue(value, evaluator)
	}
	return resolved
}

func interpolateArbitraryValue(value interface{}, evaluator *Evaluator) string {
	text := stringifyValue(value)
	if evaluator == nil {
		return text
	}
	return evaluator.Interpolate(text)
}

func prepareShellCommand(shell string, script string, workingDir string, tempDir string, env map[string]string, requireShell bool) (string, []string, func(), error) {
	resolvedShell := strings.TrimSpace(shell)
	if resolvedShell == "" {
		if requireShell {
			return "", nil, nil, fmt.Errorf("composite run steps must declare a shell")
		}
		if runtime.GOOS == "windows" {
			// Not PowerShell, GitHub's default on its Windows runners: the
			// steps a composition carries are POSIX shell, and PowerShell
			// would run some of them and mean something else. A step for
			// PowerShell says `shell: pwsh`.
			resolvedShell = "bash"
		} else if _, err := lookPathWithEnv("bash", env); err == nil {
			resolvedShell = "bash"
		} else {
			resolvedShell = "sh"
		}
	}

	commandName, arguments, extension := shellCommandTemplate(resolvedShell)
	scriptFile, err := os.CreateTemp(tempDir, "gha-script-*"+extension)
	if err != nil {
		return "", nil, nil, fmt.Errorf("create step script: %w", err)
	}
	scriptPath := scriptFile.Name()
	if !strings.HasSuffix(script, "\n") {
		script += "\n"
	}
	if _, err := scriptFile.WriteString(script); err != nil {
		_ = scriptFile.Close()
		return "", nil, nil, fmt.Errorf("write step script %s: %w", scriptPath, err)
	}
	if err := scriptFile.Close(); err != nil {
		return "", nil, nil, fmt.Errorf("close step script %s: %w", scriptPath, err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(scriptPath, 0755)
	}

	for index := range arguments {
		arguments[index] = strings.ReplaceAll(arguments[index], "{0}", scriptPath)
	}
	if !containsPlaceholder(arguments) {
		arguments = append(arguments, scriptPath)
	}

	commandPath, err := lookPathWithEnv(commandName, env)
	if err != nil {
		return "", nil, nil, fmt.Errorf("resolve shell %s: %w", commandName, err)
	}

	return commandPath, arguments, func() { _ = os.Remove(scriptPath) }, nil
}

func shellCommandTemplate(shell string) (string, []string, string) {
	switch strings.TrimSpace(shell) {
	case "bash":
		return "bash", []string{"--noprofile", "--norc", "-eo", "pipefail", "{0}"}, ".sh"
	case "sh":
		return "sh", []string{"-e", "{0}"}, ".sh"
	case "pwsh":
		return "pwsh", []string{"-command", ". '{0}'"}, ".ps1"
	case "powershell":
		return "powershell", []string{"-command", ". '{0}'"}, ".ps1"
	case "cmd":
		return "cmd", []string{"/D", "/E:ON", "/V:OFF", "/S", "/C", "CALL \"{0}\""}, ".cmd"
	case "python":
		return "python", []string{"{0}"}, ".py"
	default:
		parts := strings.Fields(shell)
		if len(parts) == 0 {
			return "sh", []string{"-e", "{0}"}, ".sh"
		}
		return parts[0], parts[1:], ".sh"
	}
}

func containsPlaceholder(args []string) bool {
	for _, arg := range args {
		if strings.Contains(arg, "{0}") {
			return true
		}
	}
	return false
}

func runProcess(ctx context.Context, command string, args []string, workingDir string, env map[string]string) (string, error) {
	return runProcessTee(ctx, nil, command, args, workingDir, env)
}

// runProcessTee is runProcess with the output also written to live as it
// arrives (nil: none). The returned output is the same either way.
func runProcessTee(ctx context.Context, live io.Writer, command string, args []string, workingDir string, env map[string]string) (string, error) {
	cmd := exec.CommandContext(ctx, command, args...)
	procgroup.Configure(cmd)
	if workingDir != "" {
		cmd.Dir = workingDir
	}
	if env != nil {
		cmd.Env = environmentList(env)
	}
	var buffer bytes.Buffer
	var capture io.Writer = &buffer
	if live != nil {
		capture = outtee.Tee(&buffer, live)
	}
	cmd.Stdout = capture
	cmd.Stderr = capture
	err := cmd.Run()
	return strings.TrimRight(buffer.String(), "\n"), err
}

func lookPathWithEnv(file string, env map[string]string) (string, error) {
	if strings.ContainsRune(file, os.PathSeparator) {
		return file, nil
	}
	pathValue := ""
	if env != nil {
		pathValue = env["PATH"]
	}
	if runtime.GOOS == "windows" {
		return lookPathWindows(file, firstNonEmpty(pathValue, os.Getenv("PATH")))
	}
	if pathValue == "" {
		return exec.LookPath(file)
	}
	for _, directory := range filepath.SplitList(pathValue) {
		candidate := filepath.Join(directory, file)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			if info.Mode()&0111 != 0 {
				return candidate, nil
			}
		}
	}
	return "", fmt.Errorf("%s not found in PATH", file)
}

// lookPathWindows finds file on pathValue the way Windows does, by the
// extensions it can run: npm is npm.cmd there, and the extensionless npm
// beside it is a script for another system.
func lookPathWindows(file, pathValue string) (string, error) {
	if file == "sh" || file == "bash" {
		return hostos.POSIXShell(file, pathValue)
	}
	extensions := filepath.SplitList(firstNonEmpty(os.Getenv("PATHEXT"), ".COM;.EXE;.BAT;.CMD"))
	if filepath.Ext(file) != "" {
		extensions = append([]string{""}, extensions...)
	}
	for _, directory := range filepath.SplitList(pathValue) {
		for _, extension := range extensions {
			candidate := filepath.Join(directory, file+extension)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate, nil
			}
		}
	}
	return "", fmt.Errorf("%s not found in PATH", file)
}

func environmentList(values map[string]string) []string {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	list := make([]string, 0, len(keys))
	for _, key := range keys {
		list = append(list, key+"="+values[key])
	}
	return list
}

func applyExtraPath(env map[string]string, paths []string) {
	if len(paths) == 0 {
		return
	}
	parts := make([]string, 0, len(paths)+1)
	for index := len(paths) - 1; index >= 0; index-- {
		if strings.TrimSpace(paths[index]) == "" {
			continue
		}
		parts = append(parts, paths[index])
	}
	if env["PATH"] != "" {
		parts = append(parts, env["PATH"])
	}
	env["PATH"] = strings.Join(parts, string(os.PathListSeparator))
}

func copyStringMap(values map[string]string) map[string]string {
	if len(values) == 0 {
		return map[string]string{}
	}
	copy := make(map[string]string, len(values))
	for key, value := range values {
		copy[key] = value
	}
	return copy
}

func mergeStringMaps(maps ...map[string]string) map[string]string {
	merged := map[string]string{}
	for _, values := range maps {
		for key, value := range values {
			merged[key] = value
		}
	}
	return merged
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func firstNonEmptyContext(ctx context.Context) context.Context {
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

func sanitizePathComponent(value string) string {
	clean := actionNamePattern.ReplaceAllString(strings.TrimSpace(value), "-")
	clean = strings.Trim(clean, "-")
	if clean == "" {
		return "job"
	}
	return clean
}

func randomToken(size int) (string, error) {
	raw := make([]byte, size)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate runtime token: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

func scopeStatus(stepResults map[string]*actmodel.StepResult) string {
	for _, result := range stepResults {
		if result != nil && result.Conclusion == actmodel.StepStatusFailure {
			return "failure"
		}
	}
	return "success"
}

func actionBaseName(spec stepSpec, reference ActionReference) string {
	if reference.Kind == referenceKindRemote && reference.Repo != "" {
		return reference.Repo
	}
	if spec.Name != "" {
		return spec.Name
	}
	return "action"
}

func inputEnvKey(name string) string {
	upper := strings.ToUpper(name)
	upper = strings.ReplaceAll(upper, " ", "_")
	return "INPUT_" + upper
}

func resolveWorkingDirectory(base string, raw string, evaluator *Evaluator) string {
	resolved := strings.TrimSpace(raw)
	if evaluator != nil {
		resolved = strings.TrimSpace(evaluator.Interpolate(resolved))
	}
	if resolved == "" {
		return base
	}
	if filepath.IsAbs(resolved) {
		return resolved
	}
	return filepath.Clean(filepath.Join(base, resolved))
}

func githubEnv(github *actmodel.GithubContext) map[string]string {
	if github == nil {
		return nil
	}
	return map[string]string{
		"CI":                       "true",
		"GITHUB_WORKFLOW":          github.Workflow,
		"GITHUB_RUN_ATTEMPT":       github.RunAttempt,
		"GITHUB_RUN_ID":            github.RunID,
		"GITHUB_RUN_NUMBER":        github.RunNumber,
		"GITHUB_ACTION":            github.Action,
		"GITHUB_ACTION_PATH":       github.ActionPath,
		"GITHUB_ACTION_REPOSITORY": github.ActionRepository,
		"GITHUB_ACTION_REF":        github.ActionRef,
		"GITHUB_ACTIONS":           "true",
		"GITHUB_ACTOR":             github.Actor,
		"GITHUB_REPOSITORY":        github.Repository,
		"GITHUB_EVENT_NAME":        github.EventName,
		"GITHUB_EVENT_PATH":        github.EventPath,
		"GITHUB_WORKSPACE":         github.Workspace,
		"GITHUB_SHA":               github.Sha,
		"GITHUB_REF":               github.Ref,
		"GITHUB_REF_NAME":          github.RefName,
		"GITHUB_REF_TYPE":          github.RefType,
		"GITHUB_JOB":               github.Job,
		"GITHUB_REPOSITORY_OWNER":  github.RepositoryOwner,
		"GITHUB_RETENTION_DAYS":    github.RetentionDays,
		"RUNNER_PERFLOG":           github.RunnerPerflog,
		"RUNNER_TRACKING_ID":       github.RunnerTrackingID,
		"GITHUB_BASE_REF":          github.BaseRef,
		"GITHUB_HEAD_REF":          github.HeadRef,
		"GITHUB_SERVER_URL":        github.ServerURL,
		"GITHUB_API_URL":           github.APIURL,
		"GITHUB_GRAPHQL_URL":       github.GraphQLURL,
	}
}

func buildSecrets(env map[string]string) map[string]string {
	secrets := map[string]string{}
	if token := env["GITHUB_TOKEN"]; token != "" {
		secrets["GITHUB_TOKEN"] = token
	}
	return secrets
}

func runnerOS() string {
	switch runtime.GOOS {
	case "darwin":
		return "macOS"
	case "windows":
		return "Windows"
	default:
		return "Linux"
	}
}

func runnerArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "X64"
	case "arm64":
		return "ARM64"
	case "arm":
		return "ARM"
	default:
		return strings.ToUpper(runtime.GOARCH)
	}
}

func ensureEventFile(tempDir string, configuredPath string, repository string, owner string, ref string, sha string, defaultBranch string) (string, map[string]interface{}, error) {
	if configuredPath != "" {
		data, err := os.ReadFile(configuredPath)
		if err == nil {
			payload := map[string]interface{}{}
			_ = json.Unmarshal(data, &payload)
			return configuredPath, payload, nil
		}
	}

	payload := map[string]interface{}{
		"ref":     ref,
		"after":   sha,
		"deleted": false,
		"repository": map[string]interface{}{
			"default_branch": defaultBranch,
			"full_name":      repository,
			"name":           repositoryName(repository),
			"owner": map[string]interface{}{
				"login": owner,
			},
		},
	}
	path := filepath.Join(tempDir, "event.json")
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", nil, fmt.Errorf("serialize local event payload: %w", err)
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		return "", nil, fmt.Errorf("write local event payload: %w", err)
	}
	return path, payload, nil
}

func repositoryName(repository string) string {
	if repository == "" {
		return "workspace"
	}
	parts := strings.Split(repository, "/")
	return parts[len(parts)-1]
}

func detectRepository(ctx context.Context, dir string) (string, string) {
	remote := gitOutput(ctx, dir, "config", "--get", "remote.origin.url")
	if repository, owner := parseRemoteRepository(remote); repository != "" {
		return repository, owner
	}
	name := filepath.Base(dir)
	return "local/" + name, "local"
}

func parseRemoteRepository(raw string) (string, string) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", ""
	}
	value = strings.TrimSuffix(value, ".git")
	value = strings.TrimPrefix(value, "ssh://")
	value = strings.TrimPrefix(value, "git@")
	value = strings.TrimPrefix(value, "https://")
	value = strings.TrimPrefix(value, "http://")
	value = strings.TrimPrefix(value, "github.com:")
	if index := strings.IndexByte(value, '@'); index >= 0 {
		value = value[index+1:]
	}
	if index := strings.IndexByte(value, ':'); index >= 0 && !strings.Contains(value[:index], "/") {
		value = value[index+1:]
	}
	if index := strings.Index(value, "github.com/"); index >= 0 {
		value = value[index+len("github.com/"):]
	}
	parts := strings.Split(value, "/")
	if len(parts) < 2 {
		return "", ""
	}
	repository := parts[len(parts)-2] + "/" + parts[len(parts)-1]
	return repository, parts[len(parts)-2]
}

func detectRef(ctx context.Context, dir string) string {
	branch := gitOutput(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
	branch = strings.TrimSpace(branch)
	if branch != "" && branch != "HEAD" {
		return "refs/heads/" + branch
	}
	return ""
}

func detectSHA(ctx context.Context, dir string) string {
	return strings.TrimSpace(gitOutput(ctx, dir, "rev-parse", "HEAD"))
}

func deriveRefParts(ref string) (string, string) {
	if strings.HasPrefix(ref, "refs/tags/") {
		return strings.TrimPrefix(ref, "refs/tags/"), "tag"
	}
	if strings.HasPrefix(ref, "refs/heads/") {
		return strings.TrimPrefix(ref, "refs/heads/"), "branch"
	}
	if strings.HasPrefix(ref, "refs/pull/") {
		return strings.TrimPrefix(ref, "refs/pull/"), ""
	}
	return ref, ""
}

func gitOutput(ctx context.Context, dir string, args ...string) string {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		return ""
	}
	command := exec.CommandContext(firstNonEmptyContext(ctx), gitPath, append([]string{"-C", dir}, args...)...)
	data, err := command.Output()
	if err != nil {
		return ""
	}
	return string(bytes.TrimSpace(data))
}

// toolCacheLocks holds one mutex per tool-cache directory, shared by every
// Engine in the process.
var toolCacheLocks sync.Map // dir -> *sync.Mutex

// toolCacheLockName is the lock file in a tool cache that every orun process
// on the machine takes around a setup action.
const toolCacheLockName = ".orun-setup.lock"

// sharedToolchainCaches are the caches a tool keeps under HOME or
// XDG_CACHE_HOME, which the per-job HOME would otherwise leave cold for every
// job and discard with it. Each is documented by its tool as safe for
// concurrent use (content-addressed or locked), so one directory per machine
// serves every job; the variable is set only when the environment does not
// already name a directory.
var sharedToolchainCaches = []struct{ key, dir string }{
	{"XDG_CACHE_HOME", "xdg-cache"},
	{"GOCACHE", "go-build"},
	{"GOMODCACHE", "go-mod"},
	{"PIP_CACHE_DIR", "pip"},
	{"UV_CACHE_DIR", "uv"},
	{"GRADLE_USER_HOME", "gradle"},
	{"PLAYWRIGHT_BROWSERS_PATH", "ms-playwright"},
	{"YARN_CACHE_FOLDER", "yarn"},
	{"DENO_DIR", "deno"},
	{"BUN_INSTALL_CACHE_DIR", "bun"},
}

// lockToolCache serializes tool-installing actions (setup-node, pnpm's
// action-setup, setup-terraform, …) that share this engine's tool cache, and
// returns the unlock. Several jobs run in one process when a lane runs them in
// parallel, and they share RUNNER_TOOL_CACHE: two setup-node steps extracted
// the same Node version into it at once, so one job saw a half-written tree
// (`ENOENT … symlink … bin/npm`) or exec'd a node binary another job was still
// writing (`text file busy`). Run one at a time, the second finds the first's
// finished install and reuses it. The same holds across processes: a matrix
// run's processes and co-hosted lanes share the directory too, so after the
// process's own mutex the machine's lock file is taken (fslock), and released
// with it. Other actions are not affected.
func (e *Engine) lockToolCache(ctx context.Context, ref ActionReference) func() {
	if !installsTools(ref) || e.toolCacheDir == "" {
		return func() {}
	}
	value, _ := toolCacheLocks.LoadOrStore(filepath.Clean(e.toolCacheDir), &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	lock, err := fslock.Acquire(ctx, filepath.Join(e.toolCacheDir, toolCacheLockName))
	if err != nil {
		// A cache that cannot hold a lock file still serializes within the
		// process, as before.
		return mu.Unlock
	}
	return func() {
		_ = lock.Release()
		mu.Unlock()
	}
}

// toolCacheSnapshot lists what the tool cache holds, as tool/version[/arch]
// entries, for an action that installs tools; nil for any other action. A
// setup action that finds its tool leaves the listing unchanged; one that
// installs adds to it. Comparing the two is the cache-hit signal the runner
// shows, independent of what the action prints.
func (e *Engine) toolCacheSnapshot(ref ActionReference) map[string]struct{} {
	if !installsTools(ref) || e.toolCacheDir == "" {
		return nil
	}
	entries := map[string]struct{}{}
	tools, err := os.ReadDir(e.toolCacheDir)
	if err != nil {
		return entries
	}
	for _, tool := range tools {
		if !tool.IsDir() {
			continue
		}
		versions, err := os.ReadDir(filepath.Join(e.toolCacheDir, tool.Name()))
		if err != nil {
			continue
		}
		for _, version := range versions {
			key := tool.Name() + "/" + version.Name()
			entries[key] = struct{}{}
			if !version.IsDir() {
				continue
			}
			arches, err := os.ReadDir(filepath.Join(e.toolCacheDir, tool.Name(), version.Name()))
			if err != nil {
				continue
			}
			for _, arch := range arches {
				entries[key+"/"+arch.Name()] = struct{}{}
			}
		}
	}
	return entries
}

// observeToolCache records the tool cache's verdict on the step that just
// ran: nothing for an action that does not install tools; a hit when the
// listing after it holds nothing the listing before it lacked.
func (state *jobState) observeToolCache(before, after map[string]struct{}) {
	if before == nil {
		return
	}
	hit := true
	for key := range after {
		if _, ok := before[key]; !ok {
			hit = false
			break
		}
	}
	state.setCacheObservation(cacheObservation{observed: true, hit: hit})
}

// installsTools reports whether an action looks like a tool installer — by the
// convention every one of them follows, "setup" in its name.
func installsTools(ref ActionReference) bool {
	name := ref.Repo + "/" + ref.Path
	if ref.Kind == referenceKindLocal {
		name = ref.Local
	}
	return strings.Contains(strings.ToLower(name), "setup")
}
