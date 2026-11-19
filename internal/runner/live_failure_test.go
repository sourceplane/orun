package runner

import (
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/sourceplane/orun/internal/executor"
	"github.com/sourceplane/orun/internal/model"
)

type firstStepFails struct{}

func (firstStepFails) Name() string                       { return "fake" }
func (firstStepFails) Prepare(executor.ExecContext) error { return nil }
func (firstStepFails) Cleanup(executor.ExecContext) error { return nil }
func (firstStepFails) RunStep(executor.ExecContext, model.PlanJob, model.PlanStep) (string, error) {
	return "devin-bots.md: missing summary\n", errors.New("command exited with code 1")
}

// replayScreen applies the escape sequences the live region emits (cursor up,
// erase to end of screen; styling is dropped) and returns the lines a terminal
// would be left showing.
func replayScreen(t *testing.T, out string) []string {
	t.Helper()
	lines := []string{""}
	row := 0
	for i := 0; i < len(out); i++ {
		switch c := out[i]; {
		case c == '\x1b' && i+1 < len(out) && out[i+1] == '[':
			j := i + 2
			for j < len(out) && (out[j] < '@' || out[j] > '~') {
				j++
			}
			if j == len(out) {
				t.Fatalf("unterminated escape sequence in %q", out[i:])
			}
			arg := out[i+2 : j]
			switch out[j] {
			case 'A':
				n, _ := strconv.Atoi(arg)
				if row -= n; row < 0 {
					t.Fatalf("cursor moved above the first line (%q)", out[i:j+1])
				}
			case 'J':
				lines = append(lines[:row], "")
			case 'm':
			default:
				t.Fatalf("unexpected escape sequence %q", out[i:j+1])
			}
			i = j
		case c == '\n':
			row++
			if row == len(lines) {
				lines = append(lines, "")
			}
		case c == '\r':
		default:
			lines[row] += out[i : i+1]
		}
	}
	return lines
}

// A job that fails on its first step, with a dependent job left waiting, must
// not leave a frame of the live region ("Status: … 1 running") on the final
// screen. Stdout and stderr share the screen, as they do on a terminal.
func TestLiveRegion_FirstStepFailureLeavesNoStaleFrame(t *testing.T) {
	for _, concurrency := range []int{1, 2} {
		t.Run("concurrency="+strconv.Itoa(concurrency), func(t *testing.T) {
			plan := &model.Plan{Jobs: []model.PlanJob{
				{ID: "blog.staging.ship", Name: "Ship", Component: "blog", Environment: "staging",
					Steps: []model.PlanStep{{ID: "check", Name: "check", Run: "false"}}},
				{ID: "blog.production.ship", Name: "Ship", Component: "blog", Environment: "production",
					DependsOn: []string{"blog.staging.ship"},
					Steps:     []model.PlanStep{{ID: "check", Name: "check", Run: "true"}}},
			}}
			var out strings.Builder
			var mu sync.Mutex
			screen := writerFunc(func(p []byte) (int, error) {
				mu.Lock()
				defer mu.Unlock()
				return out.Write(p)
			})
			r := NewRunner(t.TempDir(), false, screen, screen, false, "", false, false,
				firstStepFails{}, executor.RuntimeContext{}, "exec_live", concurrency, nil, "")
			r.forceLiveTTY = true
			_ = r.Run(plan)

			mu.Lock()
			raw := out.String()
			mu.Unlock()
			final := strings.Join(replayScreen(t, raw), "\n")
			for _, stale := range []string{"Status:", "Progress:", "Active", "running", "queued"} {
				if strings.Contains(final, stale) {
					t.Errorf("final screen still shows live-region text %q:\n%s", stale, final)
				}
			}
			want := []string{"devin-bots.md: missing summary", "step check", "error command exited with code 1", "✗ Failed in", "1 failed · 1 waiting"}
			if concurrency > 1 {
				want = append(want, "blog.production.ship not run: upstream blog.staging.ship did not succeed")
			}
			for _, w := range want {
				if !strings.Contains(final, w) {
					t.Errorf("final screen is missing %q:\n%s", w, final)
				}
			}
		})
	}
}
