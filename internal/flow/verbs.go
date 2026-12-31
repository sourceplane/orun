package flow

import (
	"bytes"
	"context"
	"fmt"
	"github.com/sourceplane/orun/internal/githubapi"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/sourceplane/orun/internal/hostos"
)

// streamMu serializes streamed step-output lines across concurrently running
// steps so lines from parallel steps never interleave mid-line.
var streamMu sync.Mutex

// lineStream tees step output to the engine log line-by-line, prefixed with
// the step name, while the buffered capture keeps the full text for
// outputs/until evaluation. Without this, live progress was invisible — a
// preflight that legitimately polls for ten minutes read as a hang, and a
// failed step never showed WHY on the terminal.
type lineStream struct {
	dst     io.Writer
	prefix  string
	partial bytes.Buffer
}

func (l *lineStream) Write(p []byte) (int, error) {
	if l.dst == nil || l.dst == io.Discard {
		return len(p), nil
	}
	l.partial.Write(p)
	for {
		b := l.partial.Bytes()
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			break
		}
		line := string(b[:i])
		l.partial.Next(i + 1)
		l.emit(line)
	}
	return len(p), nil
}

func (l *lineStream) emit(line string) {
	streamMu.Lock()
	fmt.Fprintf(l.dst, "    %s │ %s\n", l.prefix, line)
	streamMu.Unlock()
}

// flush emits any trailing partial line once the process has exited.
func (l *lineStream) flush() {
	if l.dst == nil || l.dst == io.Discard || l.partial.Len() == 0 {
		return
	}
	l.emit(l.partial.String())
	l.partial.Reset()
}

// runExec is the run: verb (design §6): argv only — never a shell — with an
// env allowlist over a fixed hygienic base, an explicit cwd defaulting to the
// step's run dir, and the exit/stdout/stderr triple as the step result. A `;`
// or `$( )` in an argument is a literal; anyone needing a shell writes
// ["bash", "-lc", ...] explicitly and owns that choice visibly in review.
// Output is captured for the step result AND streamed line-by-line to log.
func runExec(ctx context.Context, s *Step, vars map[string]any, runDir string, st *StepState, log io.Writer, source *SourceMeta) error {
	argv := make([]string, len(s.Run))
	for i, a := range s.Run {
		v, err := Interpolate(a, vars)
		if err != nil {
			return fmt.Errorf("run[%d]: %w", i, err)
		}
		argv[i] = fmt.Sprintf("%v", v)
	}
	if argv[0] == "" {
		return fmt.Errorf("run: empty argv[0]")
	}

	cwd := runDir
	if s.Cwd != "" {
		v, err := Interpolate(s.Cwd, vars)
		if err != nil {
			return fmt.Errorf("cwd: %w", err)
		}
		cwd = fmt.Sprintf("%v", v)
		if !filepath.IsAbs(cwd) {
			abs, err := filepath.Abs(cwd)
			if err != nil {
				return err
			}
			cwd = abs
		}
	}

	// Hygienic base (WA0 decision): PATH/HOME/TMPDIR (and on Windows the
	// system's own, SystemRoot and the like) pass through — without them no
	// real tool runs — plus exactly the declared keys. Nothing else
	// is inherited; credentials travel via connection:, never ambient env.
	env := []string{}
	for _, k := range hostos.BaseEnvNames() {
		if v, ok := os.LookupEnv(k); ok {
			if k == "PATH" {
				// Steps that call `orun` must get THE binary running this
				// workflow, not whatever stale install shadows it on PATH —
				// a version-skewed nested orun fails in ways that read as
				// flow bugs ("unknown flag: --org" mid-preflight, live). A
				// shim dir holding an `orun` symlink to os.Executable() is
				// prepended; everything else on PATH is untouched.
				if shim := selfShimDir(runDir); shim != "" {
					v = shim + string(os.PathListSeparator) + v
				}
			}
			env = append(env, k+"="+v)
		}
	}
	// A remotely fetched flow's origin is ambient, non-secret context every
	// step may need — a self-pinning flow fetches its own baseline at
	// EXACTLY the commit the flow file came from.
	if source != nil {
		if source.Repo != "" {
			env = append(env, "ORUN_FLOW_SOURCE_REPO="+source.Repo)
		}
		if source.Ref != "" {
			env = append(env, "ORUN_FLOW_SOURCE_REF="+source.Ref)
		}
		if source.SHA != "" {
			env = append(env, "ORUN_FLOW_SOURCE_SHA="+source.SHA)
		}
		if source.URL != "" {
			env = append(env, "ORUN_FLOW_SOURCE_URL="+source.URL)
		}
	}
	// envInherit: named host variables passed through by explicit declaration
	// — the allowlist philosophy intact (visible in review, nothing ambient),
	// for channels that are process-inherited by nature (SSH_AUTH_SOCK et al).
	for _, k := range s.EnvInherit {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
		// A session that holds no GitHub token reaches GitHub another way: a
		// step that asked for the token gets that.
		if k == "GITHUB_TOKEN" || k == "GH_TOKEN" {
			env = append(env, githubapi.GatewayEnv()...)
		}
	}
	for k, raw := range s.Env {
		v, err := Interpolate(raw, vars)
		if err != nil {
			return fmt.Errorf("env.%s: %w", k, err)
		}
		env = append(env, fmt.Sprintf("%s=%v", k, v))
	}

	// Windows starts neither a #! script nor /bin/sh by itself.
	argv, err := hostos.ResolveArgv(argv, cwd)
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // declared argv, no shell (design §6)
	cmd.Dir = cwd
	cmd.Env = env
	// Timeout must kill the whole process TREE, and Wait must not block on
	// pipes an orphan still holds: group-kill on cancel (unix), and WaitDelay
	// as the portable backstop that force-closes the pipes if anything
	// survives the kill.
	setProcGroup(cmd)
	cmd.WaitDelay = 10 * time.Second
	var stdout, stderr bytes.Buffer
	outStream := &lineStream{dst: log, prefix: s.Name}
	errStream := &lineStream{dst: log, prefix: s.Name}
	cmd.Stdout = io.MultiWriter(&limitWriter{w: &stdout}, outStream)
	cmd.Stderr = io.MultiWriter(&limitWriter{w: &stderr}, errStream)

	err = cmd.Run()
	outStream.flush()
	errStream.flush()
	st.Stdout, st.Stderr = stdout.String(), stderr.String()
	st.ExitCode = cmd.ProcessState.ExitCode()
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("run: timed out (killed): %s", argv[0])
	}
	if err != nil {
		if _, ok := err.(*exec.ExitError); ok {
			return &ExitErr{Argv0: argv[0], Code: st.ExitCode, StderrTail: tailOf(st.Stderr)}
		}
		return fmt.Errorf("run: %w", err)
	}
	return nil
}

// selfShimDir lazily creates <runDir>/.orun-bin/orun as a symlink to the
// executable running this workflow and returns the directory, or "" when the
// executable cannot be resolved (steps then fall back to plain PATH lookup).
// One shim per run dir; concurrent steps share it.
var shimMu sync.Mutex

func selfShimDir(runDir string) string {
	self, err := os.Executable()
	if err != nil || self == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}
	dir := filepath.Join(runDir, ".orun-bin")
	// PATH entries must be absolute — a relative entry resolves against each
	// step's own cwd and silently never matches.
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	name := "orun"
	if runtime.GOOS == "windows" {
		name = "orun.exe"
	}
	link := filepath.Join(dir, name)
	shimMu.Lock()
	defer shimMu.Unlock()
	if target, err := os.Stat(link); err == nil {
		if me, err := os.Stat(self); err == nil && os.SameFile(target, me) {
			return dir
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	_ = os.Remove(link)
	if err := hostos.Symlink(self, link); err != nil {
		return ""
	}
	return dir
}

// ExitErr is a run: step's non-zero exit — distinct from "could not execute"
// so poll: can treat it as an evaluable attempt (gh pr checks exits non-zero
// while checks are pending) rather than a terminal fault.
type ExitErr struct {
	Argv0      string
	Code       int
	StderrTail string
}

func (e *ExitErr) Error() string {
	return fmt.Sprintf("run: %s exited %d: %s", e.Argv0, e.Code, e.StderrTail)
}

// limitWriter caps captured output at 4 MiB per stream — a step result is a
// sealed run fact, not a log sink.
type limitWriter struct {
	w io.Writer
	n int
}

func (l *limitWriter) Write(p []byte) (int, error) {
	const max = 4 << 20
	if l.n >= max {
		return len(p), nil
	}
	if l.n+len(p) > max {
		p = p[:max-l.n]
	}
	l.n += len(p)
	_, err := l.w.Write(p)
	return len(p), err
}

func tailOf(s string) string {
	const n = 400
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}
