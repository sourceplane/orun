package provenance

import (
	"context"
	"os/exec"
	"testing"
)

// In a session that reaches GitHub through the platform's gateway, git's
// address for github.com is the gateway's, and the repository is still named.
func TestOriginRepoThroughTheGateway(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "https://github.com/acme/shop.git"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	t.Setenv("ORUN_GITHUB_API_URL", "http://git.orun.internal/github")
	t.Setenv("ORUN_TOKEN_FILE", "")
	t.Setenv("ORUN_SESSION_TOKEN", "obp_pass")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.http://git.orun.internal/git/.insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/")
	owner, repo, err := (&Pen{Workdir: dir}).originRepo(context.Background())
	if err != nil || owner != "acme" || repo != "shop" {
		t.Fatalf("got %s/%s, %v", owner, repo, err)
	}
}
