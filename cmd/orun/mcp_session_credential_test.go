package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sourceplane/orun/internal/testfx/homefx"
)

// sandboxMCPEnv applies the environment serve gives the harness, which the
// harness hands on to `orun mcp serve`: a session token file, and no login.
func sandboxMCPEnv(t *testing.T, tokenFile string) {
	t.Helper()
	homefx.Set(t, t.TempDir())
	getenv := func(k string) string {
		for _, kv := range sandboxEnv {
			if name, v, ok := strings.Cut(kv, "="); ok && name == k {
				return v
			}
		}
		return ""
	}
	applyEnv(t, append(append([]string{}, sandboxEnv...), harnessPlatformEnv(getenv, tokenFile)...))
}

// Every agent session reported "no local session; run `orun auth login`" and
// ran without the platform tools: the credential resolved from
// ORUN_TOKEN_FILE, and the mount report then looked for a stored login.
func TestAnAgentSessionMountsThePlatformPlane(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "session-token")
	if err := os.WriteFile(tokenFile, []byte("rotated-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sandboxMCPEnv(t, tokenFile)

	client, rep := buildMcpMountReport(context.Background(), "", "")
	if client == nil || !rep.platformMounted {
		t.Fatalf("platform plane did not mount: %q", rep.platformReason)
	}
	if rep.authState != "ok" || rep.authSource != "ORUN_TOKEN_FILE" {
		t.Errorf("auth = %q from %q, want ok from ORUN_TOKEN_FILE", rep.authState, rep.authSource)
	}
	if rep.workspace != "ws_1" {
		t.Errorf("workspace = %q, want the session's", rep.workspace)
	}
	if info := rep.connectionInfo(); info.Fix != "" {
		t.Errorf("a working session is told to %q", info.Fix)
	}

	src, check := doctorAuth(context.Background(), "https://api.example.test", "ws_1")
	if src == nil || !check.ok || !strings.Contains(check.line, "ORUN_TOKEN_FILE") {
		t.Errorf("doctor disagrees with serve: %+v", check)
	}
	if strings.Contains(check.line, "rotated-token") {
		t.Error("doctor printed the credential")
	}
}

// A token file that cannot be read says so, rather than claiming a login.
func TestAMissingSessionTokenFileIsReported(t *testing.T) {
	sandboxMCPEnv(t, filepath.Join(t.TempDir(), "absent"))

	client, rep := buildMcpMountReport(context.Background(), "", "")
	if client != nil || rep.platformMounted {
		t.Fatal("mounted the platform plane without a credential")
	}
	if rep.authState != "error" || !strings.Contains(rep.authDetail, "ORUN_TOKEN_FILE") {
		t.Errorf("auth = %q (%q), want an error naming ORUN_TOKEN_FILE", rep.authState, rep.authDetail)
	}
	if src, check := doctorAuth(context.Background(), "https://api.example.test", "ws_1"); src != nil || check.ok {
		t.Errorf("doctor passed a missing token file: %+v", check)
	}
}
