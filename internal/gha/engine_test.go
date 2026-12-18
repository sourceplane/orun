package gha

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/sourceplane/orun/internal/model"
)

func TestParseKVFileSupportsHeredocAndBOM(t *testing.T) {
	t.Parallel()

	filePath := filepath.Join(t.TempDir(), "env")
	content := "\ufeffFOO=bar\nMULTI<<EOF\nline1\nline2\nEOF\n"
	if err := os.WriteFile(filePath, []byte(content), 0644); err != nil {
		t.Fatalf("write env file: %v", err)
	}

	values, err := parseKVFile(filePath)
	if err != nil {
		t.Fatalf("parseKVFile() error = %v", err)
	}
	if got := values["FOO"]; got != "bar" {
		t.Fatalf("values[FOO] = %q, want bar", got)
	}
	if got := values["MULTI"]; got != "line1\nline2" {
		t.Fatalf("values[MULTI] = %q, want %q", got, "line1\nline2")
	}
}

func TestDecodeCommandValuePreservesSTSTokenCharacters(t *testing.T) {
	t.Parallel()

	// AWS STS session tokens contain +, /, = which the GitHub Actions runner percent-encodes
	// in ::set-env:: commands. These must survive the handoff layer intact.
	raw := "::set-env name=AWS_SESSION_TOKEN::AQoXnyc1KWCugJh%2F%2FWfgJ2GHaEm4D%2FbVfJi3mEXAMPLEKEY%2FLhDs%2F3tCGz%3D%3D"
	result := processWorkflowCommands(raw, nil)
	want := "AQoXnyc1KWCugJh//WfgJ2GHaEm4D/bVfJi3mEXAMPLEKEY/LhDs/3tCGz=="
	if got := result.Env["AWS_SESSION_TOKEN"]; got != want {
		t.Fatalf("AWS_SESSION_TOKEN = %q, want %q", got, want)
	}
}

func TestProcessWorkflowCommandsParsesLegacyCommands(t *testing.T) {
	t.Parallel()

	raw := strings.Join([]string{
		"::group::Installing v4.1.4",
		"::debug::cache hit",
		"::add-mask::secret",
		"::set-output name=result::done",
		"::save-state name=token::secret",
		"::add-path::/tmp/bin",
		"::set-env name=GREETING::hello",
		"visible output",
		"secret",
	}, "\n")

	result := processWorkflowCommands(raw, nil)
	if got := result.Outputs["result"]; got != "done" {
		t.Fatalf("result.Outputs[result] = %q, want done", got)
	}
	if got := result.State["token"]; got != "secret" {
		t.Fatalf("result.State[token] = %q, want secret", got)
	}
	if got := result.Env["GREETING"]; got != "hello" {
		t.Fatalf("result.Env[GREETING] = %q, want hello", got)
	}
	if len(result.Paths) != 1 || result.Paths[0] != "/tmp/bin" {
		t.Fatalf("result.Paths = %#v, want [/tmp/bin]", result.Paths)
	}
	if strings.Contains(result.Output, "::group::") || strings.Contains(result.Output, "::debug::") || strings.Contains(result.Output, "::set-output") {
		t.Fatalf("result.Output = %q, want workflow command lines removed", result.Output)
	}
	if !strings.Contains(result.Output, "visible output") {
		t.Fatalf("result.Output = %q, want visible payload preserved", result.Output)
	}
	if !strings.Contains(result.Output, "***") {
		t.Fatalf("result.Output = %q, want masked content", result.Output)
	}
}

// newTestEngine is an engine that lets go of its jobs' Terraform cache locks
// when the test ends. The process would do it by exiting, but Windows does not
// delete a file that is open, so the test's directory could not be removed.
func newTestEngine(t *testing.T, options Options) *Engine {
	t.Helper()
	engine := NewEngine(options)
	t.Cleanup(func() {
		engine.mu.Lock()
		defer engine.mu.Unlock()
		for id, state := range engine.jobs {
			engine.releaseTerraformSlot(state.terraformSlot)
			_ = os.RemoveAll(state.tempDir)
			delete(engine.jobs, id)
		}
	})
	return engine
}

func TestEngineJobsGetIsolatedHomeDirectories(t *testing.T) {
	t.Parallel()

	workspaceDir := t.TempDir()
	engine := newTestEngine(t, Options{
		CacheDir:     filepath.Join(workspaceDir, ".cache", "actions"),
		ToolCacheDir: filepath.Join(workspaceDir, ".cache", "tools"),
	})
	execCtx := ExecContext{
		Context:      context.Background(),
		WorkspaceDir: workspaceDir,
		WorkDir:      workspaceDir,
		BaseEnv:      map[string]string{"PATH": os.Getenv("PATH")},
	}
	if err := engine.Prepare(execCtx); err != nil {
		t.Fatalf("engine.Prepare() error = %v", err)
	}

	jobA := model.PlanJob{ID: "job-a"}
	jobB := model.PlanJob{ID: "job-b"}

	homeA, err := engine.RunStep(execCtx, jobA, model.PlanStep{ID: "home", Run: `printf '%s' "$HOME"`, Shell: "bash"})
	if err != nil {
		t.Fatalf("job-a RunStep() error = %v", err)
	}
	homeB, err := engine.RunStep(execCtx, jobB, model.PlanStep{ID: "home", Run: `printf '%s' "$HOME"`, Shell: "bash"})
	if err != nil {
		t.Fatalf("job-b RunStep() error = %v", err)
	}

	realHome := os.Getenv("HOME")
	if homeA == realHome {
		t.Fatalf("job-a HOME = %q, should not equal real HOME", homeA)
	}
	if homeB == realHome {
		t.Fatalf("job-b HOME = %q, should not equal real HOME", homeB)
	}
	if homeA == homeB {
		t.Fatalf("job-a and job-b share HOME = %q, should be isolated", homeA)
	}
}

func TestEngineRunStepOrunEnvAliasesGithubEnv(t *testing.T) {
	t.Parallel()

	workspaceDir := t.TempDir()
	engine := newTestEngine(t, Options{
		CacheDir:     filepath.Join(workspaceDir, ".cache", "actions"),
		ToolCacheDir: filepath.Join(workspaceDir, ".cache", "tools"),
	})
	execCtx := ExecContext{
		Context:      context.Background(),
		WorkspaceDir: workspaceDir,
		WorkDir:      workspaceDir,
		BaseEnv: map[string]string{
			"PATH": os.Getenv("PATH"),
			"HOME": os.Getenv("HOME"),
		},
	}
	if err := engine.Prepare(execCtx); err != nil {
		t.Fatalf("engine.Prepare() error = %v", err)
	}
	t.Cleanup(func() {
		if err := engine.Cleanup(execCtx); err != nil {
			t.Fatalf("engine.Cleanup() error = %v", err)
		}
	})

	job := model.PlanJob{ID: "orun-env-job"}

	// Step 1: write env var using ORUN_ENV (the alias)
	if _, err := engine.RunStep(execCtx, job, model.PlanStep{
		ID:    "set-via-orun-env",
		Run:   `echo "MY_VAR=from_orun_env" >> "$ORUN_ENV"`,
		Shell: "bash",
	}); err != nil {
		t.Fatalf("engine.RunStep() set-via-orun-env error = %v", err)
	}

	// Step 2: verify the env var is available in a subsequent step
	output, err := engine.RunStep(execCtx, job, model.PlanStep{
		ID:    "read-var",
		Run:   `printf '%s' "$MY_VAR"`,
		Shell: "bash",
	})
	if err != nil {
		t.Fatalf("engine.RunStep() read-var error = %v", err)
	}
	if output != "from_orun_env" {
		t.Fatalf("read-var output = %q, want %q", output, "from_orun_env")
	}

	// Step 3: verify ORUN_ENV and GITHUB_ENV point to the same file
	pathOutput, err := engine.RunStep(execCtx, job, model.PlanStep{
		ID:    "compare-paths",
		Run:   `test "$ORUN_ENV" = "$GITHUB_ENV" && printf 'same'`,
		Shell: "bash",
	})
	if err != nil {
		t.Fatalf("engine.RunStep() compare-paths error = %v", err)
	}
	if pathOutput != "same" {
		t.Fatalf("compare-paths output = %q, want %q", pathOutput, "same")
	}
}

func TestEngineRunStepLocalCompositeActionPropagatesOutputsAndEnv(t *testing.T) {
	t.Parallel()

	workspaceDir := t.TempDir()
	actionDir := filepath.Join(workspaceDir, ".github", "actions", "greet")
	if err := os.MkdirAll(actionDir, 0755); err != nil {
		t.Fatalf("create action directory: %v", err)
	}

	actionMetadata := strings.TrimSpace(`
name: greet
inputs:
  greeting:
    default: hello
outputs:
  message:
    value: ${{ steps.build.outputs.message }}
runs:
  using: composite
  steps:
    - id: seed
      shell: bash
      run: |
        echo "GREETING=$INPUT_GREETING" >> "$GITHUB_ENV"
        echo "enabled=true" >> "$GITHUB_OUTPUT"
    - id: build
      if: ${{ steps.seed.outputs.enabled == 'true' }}
      shell: bash
      run: |
        printf 'message=%s world\n' "$GREETING" >> "$GITHUB_OUTPUT"
`) + "\n"
	if err := os.WriteFile(filepath.Join(actionDir, "action.yml"), []byte(actionMetadata), 0644); err != nil {
		t.Fatalf("write action metadata: %v", err)
	}

	engine := newTestEngine(t, Options{
		CacheDir:     filepath.Join(workspaceDir, ".cache", "actions"),
		ToolCacheDir: filepath.Join(workspaceDir, ".cache", "tools"),
	})
	execCtx := ExecContext{
		Context:      context.Background(),
		WorkspaceDir: workspaceDir,
		WorkDir:      workspaceDir,
		BaseEnv: map[string]string{
			"PATH": os.Getenv("PATH"),
			"HOME": os.Getenv("HOME"),
		},
	}
	if err := engine.Prepare(execCtx); err != nil {
		t.Fatalf("engine.Prepare() error = %v", err)
	}
	t.Cleanup(func() {
		if err := engine.Cleanup(execCtx); err != nil {
			t.Fatalf("engine.Cleanup() error = %v", err)
		}
	})

	job := model.PlanJob{ID: "gha-job"}
	if _, err := engine.RunStep(execCtx, job, model.PlanStep{
		ID:   "local",
		Use:  "./.github/actions/greet",
		With: map[string]interface{}{"greeting": "hello"},
	}); err != nil {
		t.Fatalf("engine.RunStep() local action error = %v", err)
	}

	output, err := engine.RunStep(execCtx, job, model.PlanStep{
		ID:    "verify",
		Run:   `printf '%s|%s' "$GREETING" '${{ steps.local.outputs.message }}'`,
		Shell: "bash",
	})
	if err != nil {
		t.Fatalf("engine.RunStep() verify error = %v", err)
	}
	if output != "hello|hello world" {
		t.Fatalf("verify output = %q, want %q", output, "hello|hello world")
	}

	finalOutput, err := engine.FinalizeJob(execCtx, job)
	if err != nil {
		t.Fatalf("engine.FinalizeJob() error = %v", err)
	}
	if finalOutput != "" {
		t.Fatalf("engine.FinalizeJob() output = %q, want empty", finalOutput)
	}
}

func TestParseKVFilePreservesSpecialCharactersInHeredoc(t *testing.T) {
	t.Parallel()

	fakeToken := "IQoJb3JpZ2luX2VjEBYaCXVzLWVhc3QtMSJI+MEY/CIQC5p+Fc/bVfJi3mEXAMPLEKEY/LhDs/3tCGz=="
	content := fmt.Sprintf("AWS_SESSION_TOKEN<<ghadelimiter_abc123\n%s\nghadelimiter_abc123\n", fakeToken)

	filePath := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(filePath, []byte(content), 0644); err != nil {
		t.Fatalf("write env file: %v", err)
	}

	values, err := parseKVFile(filePath)
	if err != nil {
		t.Fatalf("parseKVFile() error = %v", err)
	}
	if got := values["AWS_SESSION_TOKEN"]; got != fakeToken {
		t.Fatalf("AWS_SESSION_TOKEN mismatch:\n  got:  %q\n  want: %q", got, fakeToken)
	}
}

func TestParseKVFileSimpleEqualsPreservesSpecialChars(t *testing.T) {
	t.Parallel()

	fakeToken := "IQoJb3Jp+Z2luX2Vj/EBYaCXVz+LWVhc3QtMSJI/MEYCIQC5p+Fc/bVfJi3m=="
	content := fmt.Sprintf("AWS_SESSION_TOKEN=%s\nAWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE\n", fakeToken)

	filePath := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(filePath, []byte(content), 0644); err != nil {
		t.Fatalf("write env file: %v", err)
	}

	values, err := parseKVFile(filePath)
	if err != nil {
		t.Fatalf("parseKVFile() error = %v", err)
	}
	if got := values["AWS_SESSION_TOKEN"]; got != fakeToken {
		t.Fatalf("AWS_SESSION_TOKEN mismatch:\n  got:  %q\n  want: %q", got, fakeToken)
	}
	if got := values["AWS_ACCESS_KEY_ID"]; got != "AKIAIOSFODNN7EXAMPLE" {
		t.Fatalf("AWS_ACCESS_KEY_ID = %q, want AKIAIOSFODNN7EXAMPLE", got)
	}
}

func TestEngineStepToStepEnvPreservesAWSSessionToken(t *testing.T) {
	t.Parallel()

	fakeToken := "IQoJb3JpZ2luX2VjEBYaCXVzLWVhc3QtMSJI+MEY/CIQC5p+Fc/bVfJi3mEXAMPLEKEY/LhDs/3tCGz=="

	workspaceDir := t.TempDir()
	engine := newTestEngine(t, Options{
		CacheDir:     filepath.Join(workspaceDir, ".cache", "actions"),
		ToolCacheDir: filepath.Join(workspaceDir, ".cache", "tools"),
	})
	execCtx := ExecContext{
		Context:      context.Background(),
		WorkspaceDir: workspaceDir,
		WorkDir:      workspaceDir,
		BaseEnv: map[string]string{
			"PATH": os.Getenv("PATH"),
			"HOME": os.Getenv("HOME"),
		},
	}
	if err := engine.Prepare(execCtx); err != nil {
		t.Fatalf("engine.Prepare() error = %v", err)
	}

	job := model.PlanJob{ID: "aws-env-job"}

	// Simulate configure-aws-credentials writing via heredoc to GITHUB_ENV
	writeScript := `cat >> "$GITHUB_ENV" <<'ORUN_HEREDOC_END'
AWS_SESSION_TOKEN<<ghadelimiter_test
` + fakeToken + `
ghadelimiter_test
ORUN_HEREDOC_END`

	if _, err := engine.RunStep(execCtx, job, model.PlanStep{
		ID:    "set-creds",
		Run:   writeScript,
		Shell: "bash",
	}); err != nil {
		t.Fatalf("set-creds step error = %v", err)
	}

	// Read the env var and verify it's exactly the token
	output, err := engine.RunStep(execCtx, job, model.PlanStep{
		ID:    "verify-token",
		Run:   `printf '%s' "$AWS_SESSION_TOKEN"`,
		Shell: "bash",
	})
	if err != nil {
		t.Fatalf("verify-token step error = %v", err)
	}
	if output != fakeToken {
		t.Fatalf("AWS_SESSION_TOKEN corrupted between steps:\n  got:  %q\n  want: %q", output, fakeToken)
	}
}

func TestEngineEnvIsolationBetweenJobs(t *testing.T) {
	t.Parallel()

	workspaceDir := t.TempDir()
	engine := newTestEngine(t, Options{
		CacheDir:     filepath.Join(workspaceDir, ".cache", "actions"),
		ToolCacheDir: filepath.Join(workspaceDir, ".cache", "tools"),
	})
	execCtx := ExecContext{
		Context:      context.Background(),
		WorkspaceDir: workspaceDir,
		WorkDir:      workspaceDir,
		BaseEnv: map[string]string{
			"PATH": os.Getenv("PATH"),
			"HOME": os.Getenv("HOME"),
		},
	}
	if err := engine.Prepare(execCtx); err != nil {
		t.Fatalf("engine.Prepare() error = %v", err)
	}

	jobA := model.PlanJob{ID: "job-a"}
	jobB := model.PlanJob{ID: "job-b"}

	// Job A sets an env var
	if _, err := engine.RunStep(execCtx, jobA, model.PlanStep{
		ID:    "set",
		Run:   `echo "PRIVATE_VAR=from_job_a" >> "$GITHUB_ENV"`,
		Shell: "bash",
	}); err != nil {
		t.Fatalf("job-a set error = %v", err)
	}

	// Job B should not see it
	output, err := engine.RunStep(execCtx, jobB, model.PlanStep{
		ID:    "read",
		Run:   `printf '%s' "${PRIVATE_VAR:-unset}"`,
		Shell: "bash",
	})
	if err != nil {
		t.Fatalf("job-b read error = %v", err)
	}
	if output != "unset" {
		t.Fatalf("env leaked between jobs: PRIVATE_VAR = %q in job-b", output)
	}
}

// Regression (orun-secrets runner-integration §1): the resolved secret layer
// must reach step processes under the github-actions engine. It was dropped
// entirely — secrets resolved (and brokered credentials minted) successfully
// but steps never saw them. SecretEnv is the TOP layer (beats JobEnv) and is
// never expression-interpolated.
func TestEngineRunStepReceivesSecretEnvAsTopLayer(t *testing.T) {
	t.Parallel()

	workspaceDir := t.TempDir()
	engine := newTestEngine(t, Options{
		CacheDir:     filepath.Join(workspaceDir, ".cache", "actions"),
		ToolCacheDir: filepath.Join(workspaceDir, ".cache", "tools"),
	})
	execCtx := ExecContext{
		Context:      context.Background(),
		WorkspaceDir: workspaceDir,
		WorkDir:      workspaceDir,
		BaseEnv: map[string]string{
			"PATH": os.Getenv("PATH"),
			"HOME": os.Getenv("HOME"),
		},
		JobEnv: map[string]string{
			"SHADOWED": "from_job_env",
		},
		SecretEnv: map[string]string{
			"TEST_SUPABASE_API": "sbp_minted_0123456789abcdef",
			"SHADOWED":          "from_secret_env",
			// Secrets are opaque: expression-ish content must stay literal.
			"WEIRD_SECRET": "${{ not.evaluated }}",
		},
	}
	if err := engine.Prepare(execCtx); err != nil {
		t.Fatalf("engine.Prepare() error = %v", err)
	}
	t.Cleanup(func() {
		if err := engine.Cleanup(execCtx); err != nil {
			t.Fatalf("engine.Cleanup() error = %v", err)
		}
	})

	job := model.PlanJob{ID: "secret-env-job"}

	output, err := engine.RunStep(execCtx, job, model.PlanStep{
		ID:    "read-secret",
		Run:   `printf '%s|%s|%s' "$TEST_SUPABASE_API" "$SHADOWED" "$WEIRD_SECRET"`,
		Shell: "bash",
	})
	if err != nil {
		t.Fatalf("engine.RunStep() read-secret error = %v", err)
	}
	want := "sbp_minted_0123456789abcdef|from_secret_env|${{ not.evaluated }}"
	if output != want {
		t.Fatalf("read-secret output = %q, want %q", output, want)
	}
}

// Two jobs of one lane run a tool installer at the same time against the
// shared tool cache (cirrus-baseline run 38514815544: two setup-node steps
// extracting Node 22.23.3 into ~/.orun/tool-cache at once). The installer below
// writes non-atomically, like the real ones, and fails if it finds another
// job's half-finished install.
func TestEngineSerializesToolInstallersOnSharedCache(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not on PATH")
	}
	workspaceDir := t.TempDir()
	actionDir := filepath.Join(workspaceDir, ".github", "actions", "setup-tool")
	if err := os.MkdirAll(actionDir, 0755); err != nil {
		t.Fatal(err)
	}
	metadata := "name: setup-tool\nruns:\n  using: node20\n  main: index.js\n"
	script := `
const fs = require('fs'), path = require('path');
const dir = path.join(process.env.RUNNER_TOOL_CACHE, 'tool', '1.0.0');
const done = dir + '.complete';
if (fs.existsSync(done)) { console.log('cached'); process.exit(0); }
if (fs.existsSync(dir)) { console.error('found a half-written install at ' + dir); process.exit(1); }
fs.mkdirSync(dir, { recursive: true });
const until = Date.now() + 150; while (Date.now() < until) {}
fs.writeFileSync(path.join(dir, 'bin'), 'x');
fs.writeFileSync(done, '');
console.log('installed');
`
	if err := os.WriteFile(filepath.Join(actionDir, "action.yml"), []byte(metadata), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(actionDir, "index.js"), []byte(script), 0644); err != nil {
		t.Fatal(err)
	}

	engine := newTestEngine(t, Options{
		CacheDir:     filepath.Join(workspaceDir, ".cache", "actions"),
		ToolCacheDir: filepath.Join(workspaceDir, ".cache", "tools"),
	})
	execCtx := ExecContext{
		Context:      context.Background(),
		WorkspaceDir: workspaceDir,
		WorkDir:      workspaceDir,
		BaseEnv:      map[string]string{"PATH": os.Getenv("PATH"), "HOME": os.Getenv("HOME")},
	}
	if err := engine.Prepare(execCtx); err != nil {
		t.Fatal(err)
	}

	const jobs = 4
	var wg sync.WaitGroup
	errs := make([]error, jobs)
	outs := make([]string, jobs)
	for i := 0; i < jobs; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			job := model.PlanJob{ID: fmt.Sprintf("job-%d", i)}
			outs[i], errs[i] = engine.RunStep(execCtx, job, model.PlanStep{ID: "setup", Use: "./.github/actions/setup-tool"})
			_, _ = engine.FinalizeJob(execCtx, job)
		}(i)
	}
	wg.Wait()
	installed := 0
	for i, err := range errs {
		if err != nil {
			t.Fatalf("job-%d: %v\n%s", i, err, outs[i])
		}
		if strings.Contains(outs[i], "installed") {
			installed++
		}
	}
	if installed != 1 {
		t.Fatalf("want exactly one install and the rest cached, got %d installs: %q", installed, outs)
	}
}

func TestInstallsTools(t *testing.T) {
	for raw, want := range map[string]bool{
		"actions/setup-node@v4":          true,
		"pnpm/action-setup@v4":           true,
		"hashicorp/setup-terraform@v3":   true,
		"./.github/actions/setup-tool":   true,
		"actions/checkout@v4":            false,
		"actions/cache@v4":               false,
		"sourceplane/orun-action@v1.2.0": false,
	} {
		ref, err := ParseActionReference(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := installsTools(ref); got != want {
			t.Errorf("installsTools(%s) = %v, want %v", raw, got, want)
		}
	}
}

// orun#736: Terraform's plugin cache is not safe for concurrent `terraform
// init` (two inits that miss the cache write the same provider at once, and
// one reads a half-written package: "the cached package … does not match any
// of the checksums recorded in the dependency lock file"). Jobs alive at the
// same time get different cache directories; a job on its own keeps the one
// shared directory, and a finished job's directory goes to the next job.
func TestEngineGivesConcurrentJobsTheirOwnTerraformPluginCache(t *testing.T) {
	t.Parallel()

	workspaceDir := t.TempDir()
	cacheDir := filepath.Join(workspaceDir, ".cache", "actions")
	engine := newTestEngine(t, Options{
		CacheDir:     cacheDir,
		ToolCacheDir: filepath.Join(workspaceDir, ".cache", "tools"),
	})
	execCtx := ExecContext{
		Context:      context.Background(),
		WorkspaceDir: workspaceDir,
		WorkDir:      workspaceDir,
		BaseEnv:      map[string]string{"PATH": os.Getenv("PATH"), "HOME": os.Getenv("HOME")},
	}
	if err := engine.Prepare(execCtx); err != nil {
		t.Fatalf("engine.Prepare() error = %v", err)
	}
	pluginCache := func(job model.PlanJob) string {
		t.Helper()
		out, err := engine.RunStep(execCtx, job, model.PlanStep{ID: "tf", Run: `printf '%s' "$TF_PLUGIN_CACHE_DIR"`, Shell: "bash"})
		if err != nil {
			t.Fatalf("%s: %v", job.ID, err)
		}
		if info, statErr := os.Stat(out); statErr != nil || !info.IsDir() {
			t.Fatalf("%s: TF_PLUGIN_CACHE_DIR %q is not a directory: %v", job.ID, out, statErr)
		}
		return out
	}

	shared := filepath.Join(cacheDir, "shared", "terraform-plugins")
	jobA, jobB, jobC := model.PlanJob{ID: "job-a"}, model.PlanJob{ID: "job-b"}, model.PlanJob{ID: "job-c"}
	a := pluginCache(jobA)
	b := pluginCache(jobB)
	if a != shared {
		t.Fatalf("a job on its own keeps the shared cache: got %q, want %q", a, shared)
	}
	if b == a {
		t.Fatalf("two live jobs share one Terraform plugin cache: %q", a)
	}
	if _, err := engine.FinalizeJob(execCtx, jobA); err != nil {
		t.Fatalf("finalize job-a: %v", err)
	}
	if c := pluginCache(jobC); c != a {
		t.Fatalf("job-c should reuse job-a's finished cache %q, got %q", a, c)
	}
}

// A plan step's `working-directory` is resolved by the runner into the
// working directory this engine is given; the spec must not carry it a
// second time, or a relative value is joined twice (`../..` from apps/x ran
// two directories above the repository on cirrus-baseline#25).
func TestPlanStepToSpecDoesNotReapplyWorkingDirectory(t *testing.T) {
	spec := planStepToSpec(model.PlanStep{ID: "install", Run: "pnpm install", WorkingDirectory: "../.."})
	if spec.WorkingDirectory != "" {
		t.Fatalf("WorkingDirectory = %q, want empty: the runner resolved it", spec.WorkingDirectory)
	}
	if resolveWorkingDirectory("/repo", spec.WorkingDirectory, nil) != "/repo" {
		t.Fatal("the engine runs the step where the runner put it")
	}
}

func TestEngineExportsTheStoreVariablePnpmReads(t *testing.T) {
	t.Parallel()

	workspaceDir := t.TempDir()
	cacheDir := filepath.Join(workspaceDir, ".cache", "actions")
	engine := newTestEngine(t, Options{
		CacheDir:     cacheDir,
		ToolCacheDir: filepath.Join(workspaceDir, ".cache", "tools"),
	})
	execCtx := ExecContext{
		Context:      context.Background(),
		WorkspaceDir: workspaceDir,
		WorkDir:      workspaceDir,
		BaseEnv:      map[string]string{"PATH": os.Getenv("PATH")},
	}
	if err := engine.Prepare(execCtx); err != nil {
		t.Fatal(err)
	}
	out, err := engine.RunStep(execCtx, model.PlanJob{ID: "job"}, model.PlanStep{
		ID: "env", Shell: "bash",
		Run: `printf '%s|%s|%s' "$npm_config_store_dir" "$pnpm_config_store_dir" "$PNPM_CONFIG_STORE_DIR"`,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(cacheDir, "shared", "pnpm-store")
	all := want + "|" + want + "|" + want
	if runtime.GOOS == "windows" {
		// The last two names differ only in case: one variable there, which
		// Git Bash shows under one of them.
		all = want + "|" + want + "|"
	}
	if out != all {
		t.Fatalf("store variables = %q, want all three = %q (pnpm 10 reads npm_config_store_dir)", out, want)
	}
}

func TestEngineReportsToolCacheHitsFromTheCacheItself(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not on PATH")
	}
	workspaceDir := t.TempDir()
	actionDir := filepath.Join(workspaceDir, ".github", "actions", "setup-tool")
	if err := os.MkdirAll(actionDir, 0755); err != nil {
		t.Fatal(err)
	}
	metadata := "name: setup-tool\nruns:\n  using: node20\n  main: index.js\n"
	// Prints setup-helm's "has been cached at" line on both paths: the output
	// must not be what decides the hit.
	script := `
const fs = require('fs'), path = require('path');
const dir = path.join(process.env.RUNNER_TOOL_CACHE, 'tool', '1.0.0');
const done = dir + '.complete';
if (!fs.existsSync(done)) {
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, 'bin'), 'x');
  fs.writeFileSync(done, '');
}
console.log("Tool tool version '1.0.0' has been cached at " + dir);
`
	if err := os.WriteFile(filepath.Join(actionDir, "action.yml"), []byte(metadata), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(actionDir, "index.js"), []byte(script), 0644); err != nil {
		t.Fatal(err)
	}

	engine := newTestEngine(t, Options{
		CacheDir:     filepath.Join(workspaceDir, ".cache", "actions"),
		ToolCacheDir: filepath.Join(workspaceDir, ".cache", "tools"),
	})
	execCtx := ExecContext{
		Context:      context.Background(),
		WorkspaceDir: workspaceDir,
		WorkDir:      workspaceDir,
		BaseEnv:      map[string]string{"PATH": os.Getenv("PATH"), "HOME": os.Getenv("HOME")},
	}
	if err := engine.Prepare(execCtx); err != nil {
		t.Fatal(err)
	}
	setup := model.PlanStep{ID: "setup", Use: "./.github/actions/setup-tool"}

	jobA := model.PlanJob{ID: "job-a"}
	if _, err := engine.RunStep(execCtx, jobA, setup); err != nil {
		t.Fatal(err)
	}
	if hit, observed := engine.LastStepCacheHit("job-a"); !observed || hit {
		t.Fatalf("first setup: hit=%v observed=%v; the install that filled the cache is a miss", hit, observed)
	}

	jobB := model.PlanJob{ID: "job-b"}
	if _, err := engine.RunStep(execCtx, jobB, setup); err != nil {
		t.Fatal(err)
	}
	if hit, observed := engine.LastStepCacheHit("job-b"); !observed || !hit {
		t.Fatalf("second setup: hit=%v observed=%v; the tool was in the cache", hit, observed)
	}

	if _, err := engine.RunStep(execCtx, jobB, model.PlanStep{ID: "plain", Run: "true", Shell: "bash"}); err != nil {
		t.Fatal(err)
	}
	if _, observed := engine.LastStepCacheHit("job-b"); observed {
		t.Fatal("a run step has no tool-cache verdict")
	}
	for _, job := range []model.PlanJob{jobA, jobB} {
		_, _ = engine.FinalizeJob(execCtx, job)
	}
}

func TestEngineTerraformSlotsAreExclusiveAcrossEngines(t *testing.T) {
	t.Parallel()

	workspaceDir := t.TempDir()
	cacheDir := filepath.Join(workspaceDir, ".cache", "actions")
	newEngine := func() *Engine {
		return newTestEngine(t, Options{CacheDir: cacheDir, ToolCacheDir: filepath.Join(workspaceDir, ".cache", "tools")})
	}
	execCtx := ExecContext{
		Context:      context.Background(),
		WorkspaceDir: workspaceDir,
		WorkDir:      workspaceDir,
		BaseEnv:      map[string]string{"PATH": os.Getenv("PATH")},
	}
	pluginDir := func(engine *Engine, job string) string {
		t.Helper()
		out, err := engine.RunStep(execCtx, model.PlanJob{ID: job}, model.PlanStep{ID: "tf", Run: `printf '%s' "$TF_PLUGIN_CACHE_DIR"`, Shell: "bash"})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	shared := filepath.Join(cacheDir, "shared")

	// Two engines stand in for two orun processes on one machine.
	first, second := newEngine(), newEngine()
	for _, engine := range []*Engine{first, second} {
		if err := engine.Prepare(execCtx); err != nil {
			t.Fatal(err)
		}
	}
	if got := pluginDir(first, "job-a"); got != filepath.Join(shared, "terraform-plugins") {
		t.Fatalf("the first job on the machine gets slot 0: %s", got)
	}
	if got := pluginDir(second, "job-b"); got != filepath.Join(shared, "terraform-plugins-1") {
		t.Fatalf("a job in another process while slot 0 is held gets slot 1: %s", got)
	}
	if _, err := first.FinalizeJob(execCtx, model.PlanJob{ID: "job-a"}); err != nil {
		t.Fatal(err)
	}
	if got := pluginDir(second, "job-c"); got != filepath.Join(shared, "terraform-plugins") {
		t.Fatalf("once the first job ended, slot 0 is free for any process: %s", got)
	}
	for _, job := range []string{"job-b", "job-c"} {
		_, _ = second.FinalizeJob(execCtx, model.PlanJob{ID: job})
	}
}

func TestEngineSerializesToolInstallersAcrossEngines(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not on PATH")
	}
	workspaceDir := t.TempDir()
	actionDir := filepath.Join(workspaceDir, ".github", "actions", "setup-tool")
	if err := os.MkdirAll(actionDir, 0755); err != nil {
		t.Fatal(err)
	}
	metadata := "name: setup-tool\nruns:\n  using: node20\n  main: index.js\n"
	script := `
const fs = require('fs'), path = require('path');
const dir = path.join(process.env.RUNNER_TOOL_CACHE, 'tool', '1.0.0');
const done = dir + '.complete';
if (fs.existsSync(done)) { console.log('cached'); process.exit(0); }
if (fs.existsSync(dir)) { console.error('found a half-written install at ' + dir); process.exit(1); }
fs.mkdirSync(dir, { recursive: true });
const until = Date.now() + 150; while (Date.now() < until) {}
fs.writeFileSync(path.join(dir, 'bin'), 'x');
fs.writeFileSync(done, '');
console.log('installed');
`
	if err := os.WriteFile(filepath.Join(actionDir, "action.yml"), []byte(metadata), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(actionDir, "index.js"), []byte(script), 0644); err != nil {
		t.Fatal(err)
	}

	execCtx := ExecContext{
		Context:      context.Background(),
		WorkspaceDir: workspaceDir,
		WorkDir:      workspaceDir,
		BaseEnv:      map[string]string{"PATH": os.Getenv("PATH"), "HOME": os.Getenv("HOME")},
	}
	// Two engines on one tool cache stand in for two orun processes on one
	// machine: the process-local mutex covers neither; the lock file does.
	const engines, jobsPerEngine = 2, 2
	var wg sync.WaitGroup
	errs := make([]error, engines*jobsPerEngine)
	outs := make([]string, engines*jobsPerEngine)
	for i := 0; i < engines; i++ {
		engine := newTestEngine(t, Options{
			CacheDir:     filepath.Join(workspaceDir, ".cache", fmt.Sprintf("actions-%d", i)),
			ToolCacheDir: filepath.Join(workspaceDir, ".cache", "tools"),
		})
		if err := engine.Prepare(execCtx); err != nil {
			t.Fatal(err)
		}
		for j := 0; j < jobsPerEngine; j++ {
			wg.Add(1)
			go func(engine *Engine, n int) {
				defer wg.Done()
				job := model.PlanJob{ID: fmt.Sprintf("job-%d", n)}
				outs[n], errs[n] = engine.RunStep(execCtx, job, model.PlanStep{ID: "setup", Use: "./.github/actions/setup-tool"})
				_, _ = engine.FinalizeJob(execCtx, job)
			}(engine, i*jobsPerEngine+j)
		}
	}
	wg.Wait()
	installed := 0
	for n, err := range errs {
		if err != nil {
			t.Fatalf("job-%d: %v\n%s", n, err, outs[n])
		}
		if strings.Contains(outs[n], "installed") {
			installed++
		}
	}
	if installed != 1 {
		t.Fatalf("want exactly one install across the two processes, got %d: %q", installed, outs)
	}
}

func TestEngineSharesToolchainCachesUnlessTheEnvironmentNamesOne(t *testing.T) {
	t.Parallel()

	workspaceDir := t.TempDir()
	cacheDir := filepath.Join(workspaceDir, ".cache", "actions")
	engine := newTestEngine(t, Options{
		CacheDir:     cacheDir,
		ToolCacheDir: filepath.Join(workspaceDir, ".cache", "tools"),
	})
	execCtx := ExecContext{
		Context:      context.Background(),
		WorkspaceDir: workspaceDir,
		WorkDir:      workspaceDir,
		BaseEnv:      map[string]string{"PATH": os.Getenv("PATH"), "GOCACHE": "/custom/go-build"},
	}
	if err := engine.Prepare(execCtx); err != nil {
		t.Fatal(err)
	}
	out, err := engine.RunStep(execCtx, model.PlanJob{ID: "job"}, model.PlanStep{
		ID: "env", Shell: "bash",
		Run: `printf '%s|%s|%s|%s' "$GOCACHE" "$PIP_CACHE_DIR" "$XDG_CACHE_HOME" "$PLAYWRIGHT_BROWSERS_PATH"`,
	})
	if err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(cacheDir, "shared")
	want := "/custom/go-build|" + filepath.Join(shared, "pip") + "|" + filepath.Join(shared, "xdg-cache") + "|" + filepath.Join(shared, "ms-playwright")
	if out != want {
		t.Fatalf("toolchain caches = %q, want %q (an inherited value wins, the rest share the machine's)", out, want)
	}
	if info, err := os.Stat(filepath.Join(shared, "pip")); err != nil || !info.IsDir() {
		t.Fatalf("the shared directory is created: %v", err)
	}
}

// A lane's setup action runs in one job and its exports are handed to the
// others (specs/orun-cache-efficiency CE4): what it wrote to GITHUB_ENV,
// GITHUB_PATH and GITHUB_OUTPUT reaches the importing job's later steps as
// if the action had run there. An action that installs under the job's own
// RUNNER_TEMP is not shareable.
func TestEngineHandsAStepsExportsToAnotherJob(t *testing.T) {
	workspaceDir := t.TempDir()
	writeAction := func(name, metadata string) {
		dir := filepath.Join(workspaceDir, ".github", "actions", name)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "action.yml"), []byte(strings.TrimSpace(metadata)+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	writeAction("setup-tool", `
name: setup-tool
outputs:
  version:
    value: ${{ steps.install.outputs.version }}
runs:
  using: composite
  steps:
    - id: install
      shell: bash
      run: |
        echo "TOOL_HOME=$RUNNER_TOOL_CACHE/tool/1.2.3" >> "$GITHUB_ENV"
        echo "$RUNNER_TOOL_CACHE/tool/1.2.3/bin" >> "$GITHUB_PATH"
        echo "version=1.2.3" >> "$GITHUB_OUTPUT"
`)
	writeAction("setup-private", `
name: setup-private
runs:
  using: composite
  steps:
    - shell: bash
      run: echo "$RUNNER_TEMP/pnpm" >> "$GITHUB_PATH"
`)

	engine := newTestEngine(t, Options{
		CacheDir:     filepath.Join(workspaceDir, ".cache", "actions"),
		ToolCacheDir: filepath.Join(workspaceDir, ".cache", "tools"),
	})
	execCtx := ExecContext{
		Context:      context.Background(),
		WorkspaceDir: workspaceDir,
		WorkDir:      workspaceDir,
		BaseEnv:      map[string]string{"PATH": os.Getenv("PATH"), "HOME": os.Getenv("HOME")},
	}
	if err := engine.Prepare(execCtx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Cleanup(execCtx) })

	owner := model.PlanJob{ID: "owner"}
	setup := model.PlanStep{ID: "setup", Use: "./.github/actions/setup-tool"}
	if _, err := engine.RunStep(execCtx, owner, setup); err != nil {
		t.Fatalf("setup in the owner: %v", err)
	}
	exports, shareable := engine.LastStepExports("owner")
	toolCache := filepath.Join(workspaceDir, ".cache", "tools")
	if !shareable {
		t.Fatalf("exports into the tool cache are shareable: %+v", exports)
	}
	if filepath.Clean(exports.Env["TOOL_HOME"]) != filepath.Join(toolCache, "tool", "1.2.3") || len(exports.Paths) != 1 || exports.Outputs["version"] != "1.2.3" {
		t.Fatalf("the step's env, path and outputs: %+v", exports)
	}
	if _, ok := exports.Env["HOME"]; ok {
		t.Fatalf("only what the step changed is exported: %+v", exports.Env)
	}

	other := model.PlanJob{ID: "other"}
	if err := engine.ImportStepExports(execCtx, other, setup, exports); err != nil {
		t.Fatal(err)
	}
	output, err := engine.RunStep(execCtx, other, model.PlanStep{
		ID:    "verify",
		Shell: "bash",
		Run:   `printf '%s|%s|%s' "$TOOL_HOME" '${{ steps.setup.outputs.version }}' "$(tr ':' '\n' <<< "$PATH" | head -1)"`,
	})
	if err != nil {
		t.Fatalf("verify in the importing job: %v", err)
	}
	want := filepath.Join(toolCache, "tool", "1.2.3") + "|1.2.3|" + filepath.Join(toolCache, "tool", "1.2.3", "bin")
	if runtime.GOOS == "windows" {
		// Git Bash shows PATH in its own spelling (/c/Users/…), so compare
		// from the cache directory on.
		home, rest, _ := strings.Cut(output, "|")
		if filepath.Clean(home) != filepath.Join(toolCache, "tool", "1.2.3") || !strings.HasPrefix(rest, "1.2.3|/") || !strings.HasSuffix(rest, "/.cache/tools/tool/1.2.3/bin") {
			t.Fatalf("the importing job sees the owner's exports: got %q", output)
		}
	} else if output != want {
		t.Fatalf("the importing job sees the owner's exports:\n got %q\nwant %q", output, want)
	}
	if _, shareableAfterRun := engine.LastStepExports("other"); !shareableAfterRun {
		t.Fatal("a run step that exported nothing is shareable (nothing to share)")
	}

	private := model.PlanJob{ID: "private"}
	if _, err := engine.RunStep(execCtx, private, model.PlanStep{ID: "pnpm", Use: "./.github/actions/setup-private"}); err != nil {
		t.Fatal(err)
	}
	if exports, shareable := engine.LastStepExports("private"); shareable || len(exports.Paths) != 1 {
		t.Fatalf("a PATH entry under the job's RUNNER_TEMP is the job's alone: %+v shareable=%v", exports, shareable)
	}
	for _, job := range []model.PlanJob{owner, other, private} {
		if _, err := engine.FinalizeJob(execCtx, job); err != nil {
			t.Fatal(err)
		}
	}
	if _, shareable := engine.LastStepExports("gone"); shareable {
		t.Fatal("a job with no state has nothing to share")
	}
}
