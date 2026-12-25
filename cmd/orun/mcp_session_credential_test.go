package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sourceplane/orun/internal/remotestate"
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
	// The file wins over a stored login, so a login is not the fix.
	rep.penMounted = false
	for _, said := range []string{rep.connectionInfo().Fix, mcpServeLine(rep)} {
		if strings.Contains(said, "auth login") || !strings.Contains(said, "ORUN_TOKEN_FILE") {
			t.Errorf("advice %q, want it to name ORUN_TOKEN_FILE and not a login", said)
		}
	}
	if src, check := doctorAuth(context.Background(), "https://api.example.test", "ws_1"); src != nil || check.ok {
		t.Errorf("doctor passed a missing token file: %+v", check)
	}
}

// The profile route answers only to a browser session. Probing it made the
// doctor report "the credential was rejected" for a credential that works.
func TestDoctorProbesARouteThatAnswersAnyCredential(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/identity/me" && r.Header.Get("Authorization") == "Bearer rotated-token" {
			_, _ = w.Write([]byte(`{"data":{"subjectId":"sp_1","displayName":null}}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"unauthenticated","message":"Invalid token format"}}`))
	}))
	defer api.Close()

	probe := func(token string) doctorCheck {
		client := remotestate.NewClientWithScope(api.URL, "test", remotestate.NewStaticTokenSource(token), remotestate.Scope{OrgID: "ws_1"})
		return doctorBackendProbes(context.Background(), client, api.URL)[0]
	}
	if check := probe("rotated-token"); !check.ok {
		t.Errorf("a working credential was reported as failing: %s", check.line)
	}
	if check := probe("dead-token"); check.ok {
		t.Error("a dead credential passed")
	}
}
