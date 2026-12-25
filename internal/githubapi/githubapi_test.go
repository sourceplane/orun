package githubapi

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestBase(t *testing.T) {
	t.Setenv("ORUN_TOKEN_FILE", "")
	t.Setenv("ORUN_SESSION_TOKEN", "obp_pass")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	t.Setenv(BaseEnv, "")
	if Base() != DefaultBase || GatewayEnv() != nil {
		t.Fatalf("got %s %v", Base(), GatewayEnv())
	}
	t.Setenv(BaseEnv, " http://git.orun.internal/github/ ")
	given := strings.Join(GatewayEnv(), "\n")
	if Base() != "http://git.orun.internal/github" || !strings.Contains(given, "ORUN_SESSION_TOKEN=obp_pass") || !strings.Contains(given, "GIT_CONFIG_COUNT=0") || !strings.Contains(given, BaseEnv+"=") || strings.Contains(given, "PATH=") {
		t.Fatalf("got %s %v", Base(), GatewayEnv())
	}
	// Set for flows from an Enterprise server: every other call stays put.
	t.Setenv("ORUN_SESSION_TOKEN", "")
	if Base() != DefaultBase || GatewayEnv() != nil {
		t.Fatalf("got %s %v", Base(), GatewayEnv())
	}
}

func TestGatewayPass(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("obp_new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, base, token, file, want string
	}{
		{"a pass and a gateway", "http://g/github", "obp_boot", "", "obp_boot"},
		{"the file's is the current one", "http://g/github", "obp_boot", file, "obp_new"},
		{"no gateway", "", "obp_boot", "", ""},
		{"a session token is never sent to an address from the environment", "http://g/github", "eyJhbGciOi", "", ""},
		{"nothing", "http://g/github", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(BaseEnv, tc.base)
			t.Setenv("ORUN_SESSION_TOKEN", tc.token)
			t.Setenv("ORUN_TOKEN_FILE", tc.file)
			got, ok := GatewayPass()
			if got != tc.want || ok != (tc.want != "") {
				t.Fatalf("got %q %v", got, ok)
			}
			want := []string{"remote", "get-url", "origin"}
			if ok {
				want = []string{"config", "--get", "remote.origin.url"}
			}
			if !reflect.DeepEqual(OriginURLArgs(), want) {
				t.Fatalf("got %v", OriginURLArgs())
			}
		})
	}
}
