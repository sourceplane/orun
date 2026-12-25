// Package githubapi says where GitHub's REST API is and what opens it, for
// every caller in orun.
//
// In a platform sandbox that holds no GitHub token, git and the API are reached
// through a gateway: ORUN_GITHUB_API_URL names its API, GIT_CONFIG_* sends git
// there, and the session's own pass opens both. The gateway adds the
// repository's token outside the box, so none is asked for or kept here.
package githubapi

import (
	"os"
	"strings"
)

// DefaultBase is GitHub's own.
const DefaultBase = "https://api.github.com"

// BaseEnv overrides the API's address: the platform's gateway, a GitHub
// Enterprise server, or a test's.
const BaseEnv = "ORUN_GITHUB_API_URL"

// passPrefix marks a credential that opens one session from one sandbox.
const passPrefix = "obp_"

// Base is the API's address, without a trailing slash.
func Base() string {
	if v := strings.TrimRight(strings.TrimSpace(os.Getenv(BaseEnv)), "/"); v != "" {
		return v
	}
	return DefaultBase
}

// GatewayPass is what opens the gateway, and whether this process goes through
// one. Only a pass counts: a real session token is never sent to an address
// that an environment variable names.
func GatewayPass() (string, bool) {
	if strings.TrimSpace(os.Getenv(BaseEnv)) == "" {
		return "", false
	}
	token := ""
	if path := strings.TrimSpace(os.Getenv("ORUN_TOKEN_FILE")); path != "" {
		if b, err := os.ReadFile(path); err == nil {
			token = strings.TrimSpace(string(b))
		}
	}
	if token == "" {
		token = strings.TrimSpace(os.Getenv("ORUN_SESSION_TOKEN"))
	}
	if !strings.HasPrefix(token, passPrefix) {
		return "", false
	}
	return token, true
}

// OriginURLArgs is the git command that prints origin's address. `remote
// get-url` applies url.<base>.insteadOf, which people use for short names of
// their own; through the gateway it would answer the gateway's address, so
// there the address is read as it is written.
func OriginURLArgs() []string {
	if _, ok := GatewayPass(); ok {
		return []string{"config", "--get", "remote.origin.url"}
	}
	return []string{"remote", "get-url", "origin"}
}
