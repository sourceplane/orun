// Package remotestate provides the HTTP client, token resolution, plan
// conversion, and run-ID derivation for orun-backend remote state.
package remotestate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/sourceplane/orun/internal/cliauth"
	"github.com/sourceplane/orun/internal/hostos"
)

const (
	// refreshSkew refreshes the access token this long before its expiry, so a
	// command (or a long-running `run`) doesn't start work with a token that
	// expires mid-flight. The access token is ~15m; a 60s skew refreshes in the
	// final ~7% of its life — frequent enough to avoid mid-request expiry,
	// infrequent enough not to churn the rotating refresh token.
	refreshSkew = 60 * time.Second
)

// TokenSource resolves the bearer token for backend requests.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// DefaultOIDCAudience is the frozen OIDC audience the CLI requests and the
// platform exchange endpoint requires (design §8 / DV5). It MUST NOT churn.
const DefaultOIDCAudience = "orun-cloud"

// OIDCTokenSource resolves a platform bearer for CI by exchanging a GitHub
// Actions OIDC token for a short-lived workflow access token at
// POST /v1/auth/oidc/exchange (OV3). The exchange also resolves the repo's
// bound (org, project); ResolvedScope exposes it so the caller can scope the
// state client. The minted token is cached until shortly before its expiry.
//
// When BackendURL is empty the source degrades to returning GitHub's raw OIDC
// token (the pre-OV3 behavior) — kept so unit tests and a self-hosted backend
// without the exchange endpoint still function.
type OIDCTokenSource struct {
	Audience   string
	BackendURL string
	// Org is the optional claimed org (slug or org_…) from intent.yaml/--org,
	// sent to disambiguate a repo linked across multiple orgs.
	Org        string
	httpClient *http.Client
	// tokenRetryWaits are the pauses between attempts at GitHub's token
	// endpoint (nil: defaultTokenRetryWaits). Tests shorten them.
	tokenRetryWaits []time.Duration

	mu        sync.Mutex
	token     string
	expiry    time.Time
	orgID     string
	projectID string
}

// NewOIDCTokenSource returns an OIDCTokenSource using the given audience
// (DefaultOIDCAudience when empty). No backend exchange is configured; use
// NewOIDCExchangeSource for the CI golden path.
func NewOIDCTokenSource(audience string) *OIDCTokenSource {
	if audience == "" {
		audience = DefaultOIDCAudience
	}
	return &OIDCTokenSource{
		Audience:   audience,
		httpClient: &http.Client{Timeout: 10 * time.Second},
	}
}

// NewOIDCExchangeSource returns an OIDCTokenSource that exchanges the GitHub
// OIDC token (audience defaulted to DefaultOIDCAudience) at backendURL, claiming
// org when set.
func NewOIDCExchangeSource(audience, backendURL, org string) *OIDCTokenSource {
	s := NewOIDCTokenSource(audience)
	s.BackendURL = strings.TrimRight(strings.TrimSpace(backendURL), "/")
	s.Org = strings.TrimSpace(org)
	return s
}

// Token returns a platform workflow access token, performing (and caching) the
// OIDC exchange as needed. With no BackendURL it returns the raw GitHub OIDC
// token.
func (o *OIDCTokenSource) Token(ctx context.Context) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.token != "" && !tokenExpired(o.expiry) {
		return o.token, nil
	}

	ghJWT, err := o.githubOIDCToken(ctx)
	if err != nil {
		return "", err
	}
	if o.BackendURL == "" {
		// No exchange endpoint configured — surface the raw OIDC token.
		return ghJWT, nil
	}

	exch, err := retryTransient(ctx, o.retryWaits(), func() (*oidcExchangeResponse, error) { return o.exchangeOnce(ctx, ghJWT) })
	if err != nil {
		return "", err
	}
	o.token = exch.AccessToken
	o.orgID = exch.OrgID
	o.projectID = exch.ProjectID
	if exp, perr := time.Parse(time.RFC3339, exch.ExpiresAt); perr == nil {
		o.expiry = exp
	} else {
		o.expiry = time.Time{}
	}
	return o.token, nil
}

// ResolvedScope returns the (org, project) the exchange bound this token to.
// Both are empty until a successful exchange.
func (o *OIDCTokenSource) ResolvedScope() (orgID, projectID string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.orgID, o.projectID
}

// oidcExchangeResponse mirrors the platform OV3 exchange envelope.
type oidcExchangeResponse struct {
	AccessToken string `json:"accessToken"`
	TokenType   string `json:"tokenType"`
	ExpiresAt   string `json:"expiresAt"`
	OrgID       string `json:"orgId"`
	ProjectID   string `json:"projectId"`
}

// exchangeOnce POSTs the GitHub OIDC token to /v1/auth/oidc/exchange and
// returns the minted workflow token + resolved scope. A request that got no
// answer, or a 429/5xx, is errRetryable and Token retries it (v2.86.3): a lane
// whose exchange timed out failed before it claimed a job.
func (o *OIDCTokenSource) exchangeOnce(ctx context.Context, ghJWT string) (*oidcExchangeResponse, error) {
	body, _ := json.Marshal(struct {
		Token string `json:"token"`
		Org   string `json:"org,omitempty"`
	}{Token: ghJWT, Org: o.Org})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.BackendURL+"/v1/auth/oidc/exchange", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("building OIDC exchange request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set(contractVersionHeader, ContractVersion)

	resp, err := o.httpClient.Do(req)
	if err != nil {
		err = fmt.Errorf("requesting OIDC exchange: %w", err)
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, errRetryable{err}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		data, _ := io.ReadAll(resp.Body)
		if apiErr := decodeErrorEnvelope(data, resp.StatusCode); apiErr != nil {
			err = fmt.Errorf("OIDC exchange rejected: %w", apiErr)
		} else {
			err = fmt.Errorf("OIDC exchange returned status %d", resp.StatusCode)
		}
		if retryableStatus(resp.StatusCode) {
			return nil, errRetryable{err}
		}
		return nil, err
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading OIDC exchange response: %w", err)
	}
	var out oidcExchangeResponse
	if err := decodeSuccessBody(data, &out); err != nil {
		return nil, fmt.Errorf("decoding OIDC exchange response: %w", err)
	}
	if out.AccessToken == "" {
		return nil, fmt.Errorf("OIDC exchange response missing accessToken")
	}
	return &out, nil
}

// defaultTokenRetryWaits: up to four attempts at each of the two requests that
// get a CI run its credentials (GitHub's token endpoint, then Orunbase's
// exchange), 1 s, 2 s and 4 s apart. On a spot runner each has gone more than
// the client's 10 s without answering (orun-cloud saas-live-runs LR13), and a
// lane that gives up there fails before it claims a job.
var defaultTokenRetryWaits = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}

// errRetryable marks a request failure worth another attempt: no answer (a
// timeout, a reset connection) or a 429 or 5xx.
type errRetryable struct{ err error }

func (e errRetryable) Error() string { return e.err.Error() }
func (e errRetryable) Unwrap() error { return e.err }

func retryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || code >= 500
}

func (o *OIDCTokenSource) retryWaits() []time.Duration {
	if o.tokenRetryWaits != nil {
		return o.tokenRetryWaits
	}
	return defaultTokenRetryWaits
}

// retryTransient calls once until it succeeds, fails with an error that is not
// errRetryable, or has been tried len(waits)+1 times, pausing waits[i] before
// attempt i+2. An error after retries names the attempts; the pauses end when
// ctx does.
func retryTransient[T any](ctx context.Context, waits []time.Duration, once func() (T, error)) (T, error) {
	for attempt := 0; ; attempt++ {
		out, err := once()
		var retryable errRetryable
		if err == nil || !errors.As(err, &retryable) || attempt >= len(waits) {
			if err != nil && attempt > 0 {
				return out, fmt.Errorf("%w (after %d attempts)", err, attempt+1)
			}
			return out, err
		}
		select {
		case <-ctx.Done():
			return out, fmt.Errorf("%w (gave up retrying: %v)", err, ctx.Err())
		case <-time.After(waits[attempt]):
		}
	}
}

// githubOIDCToken fetches a fresh OIDC token from the GitHub Actions token
// endpoint for the configured audience, retrying a request that got no answer
// or a 429/5xx. A missing environment, a malformed answer or any other status
// fail at once: retrying cannot change them.
func (o *OIDCTokenSource) githubOIDCToken(ctx context.Context) (string, error) {
	return retryTransient(ctx, o.retryWaits(), func() (string, error) { return o.githubOIDCTokenOnce(ctx) })
}

// githubOIDCTokenOnce is one request to the GitHub Actions token endpoint.
func (o *OIDCTokenSource) githubOIDCTokenOnce(ctx context.Context) (string, error) {
	requestURL := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL")
	requestToken := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	if requestURL == "" || requestToken == "" {
		return "", fmt.Errorf(
			"GitHub Actions OIDC token not available: " +
				"ACTIONS_ID_TOKEN_REQUEST_URL and ACTIONS_ID_TOKEN_REQUEST_TOKEN must be set; " +
				"add `id-token: write` to your workflow permissions")
	}

	u, err := url.Parse(requestURL)
	if err != nil {
		return "", fmt.Errorf("invalid ACTIONS_ID_TOKEN_REQUEST_URL: %w", err)
	}
	q := u.Query()
	q.Set("audience", o.Audience)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", fmt.Errorf("building OIDC token request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+requestToken)
	req.Header.Set("Accept", "application/json")

	resp, err := o.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("requesting OIDC token: %w", err)
		}
		return "", errRetryable{fmt.Errorf("requesting OIDC token: %w", err)}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("OIDC token request returned status %d", resp.StatusCode)
		if retryableStatus(resp.StatusCode) {
			return "", errRetryable{err}
		}
		return "", err
	}

	var result struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decoding OIDC token response: %w", err)
	}
	if result.Value == "" {
		return "", fmt.Errorf("OIDC token response missing value field")
	}
	return result.Value, nil
}

// StaticTokenSource returns a pre-configured bearer token as-is.
type StaticTokenSource struct {
	token string
}

// NewStaticTokenSource wraps a fixed bearer token (e.g. from ORUN_TOKEN).
func NewStaticTokenSource(token string) *StaticTokenSource {
	return &StaticTokenSource{token: token}
}

// Token returns the static token or an error if it is empty.
func (s *StaticTokenSource) Token(_ context.Context) (string, error) {
	if s.token == "" {
		return "", fmt.Errorf("ORUN_TOKEN is not set")
	}
	return s.token, nil
}

// FileTokenSource reads a bearer token from a file on every call
// (orun-grounded-sessions GS2).
//
// A grounded sandbox's credential ROTATES — `orun agent serve` refreshes the
// session token roughly every 15 minutes and rewrites the file. A value cached
// at process start would therefore be stale by the time a long-lived tool call
// used it, which is precisely the failure a static env var would have. Reading
// at call time is the whole point: the file IS the rotation carrier.
type FileTokenSource struct {
	Path string
}

// NewFileTokenSource reads the bearer from path on each Token() call.
func NewFileTokenSource(path string) *FileTokenSource {
	return &FileTokenSource{Path: path}
}

// Token reads and returns the current token. The file must not be readable by
// group or other — the same discipline the stored CLI session enforces.
func (s *FileTokenSource) Token(_ context.Context) (string, error) {
	info, err := os.Stat(s.Path)
	if err != nil {
		return "", fmt.Errorf("ORUN_TOKEN_FILE %s: %w", s.Path, err)
	}
	if perm := info.Mode().Perm(); hostos.PrivateModes && perm&0o077 != 0 {
		return "", fmt.Errorf("ORUN_TOKEN_FILE %s is readable by group/other (mode %o); refusing to use it", s.Path, perm)
	}
	b, err := os.ReadFile(s.Path)
	if err != nil {
		return "", fmt.Errorf("ORUN_TOKEN_FILE %s: %w", s.Path, err)
	}
	token := strings.TrimSpace(string(b))
	if token == "" {
		return "", fmt.Errorf("ORUN_TOKEN_FILE %s is empty", s.Path)
	}
	return token, nil
}

// SessionTokenSource resolves and refreshes a local Orun CLI session token.
// The access token last read from the store is reused for sessionReuseFor
// while it is not near expiry: a run makes a request every few seconds per
// job, and each one read and parsed the session (a file, or the keychain)
// again (specs/orun-sync-efficiency F10). A login made or revoked elsewhere
// is seen within sessionReuseFor.
type SessionTokenSource struct {
	BackendURL string
	Version    string

	mu     sync.Mutex
	token  string
	expiry time.Time
	readAt time.Time
}

// sessionReuseFor is how long a token read from the session store serves
// requests before the store is consulted again.
const sessionReuseFor = 30 * time.Second

// refreshGroup coalesces concurrent refreshes within a single process: when
// many goroutines (e.g. a `run` firing parallel state requests) hit an expired
// access token at once, exactly one performs the rotating-refresh redemption
// and the rest share its result. Keyed by backend URL. The cross-process race
// (two orun invocations) is handled by the file lock in refreshOnce.
var refreshGroup singleflight.Group

// Token returns the current access token, refreshing it if needed. The refresh
// token is rotating and single-use: RefreshSession persists the new one. If the
// platform reports the token family revoked (single-use reuse, or a console-side
// revoke), RefreshSession clears the local session and returns
// cliauth.ErrSessionRevoked; this surfaces it as a single actionable error
// ("run `orun auth login`") rather than per-call spam.
//
// Concurrency: a rotating, single-use refresh token MUST be redeemed exactly
// once. Token serializes refresh across goroutines (singleflight) and across
// processes (an advisory file lock in refreshOnce), and re-checks the stored
// token after winning the lock, so siblings reuse a freshly rotated token
// instead of replaying a spent one (which would trip reuse-detection and revoke
// the whole session).
func (s *SessionTokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	if s.token != "" && time.Since(s.readAt) < sessionReuseFor && !tokenExpired(s.expiry) {
		t := s.token
		s.mu.Unlock()
		return t, nil
	}
	s.mu.Unlock()

	creds, err := cliauth.LoadSession()
	if err != nil {
		return "", err
	}
	if creds == nil {
		return "", os.ErrNotExist
	}
	if creds.AccessToken != "" && !tokenExpired(creds.AccessExpiryTime()) {
		s.remember(creds.AccessToken, creds.AccessExpiryTime())
		return creds.AccessToken, nil
	}
	if strings.TrimSpace(creds.RefreshToken) == "" {
		return "", cliauth.ErrSessionRevoked
	}

	token, err, _ := refreshGroup.Do(s.BackendURL, func() (interface{}, error) {
		return s.refreshOnce(ctx)
	})
	if err != nil {
		return "", err
	}
	// The refreshed token's expiry is read with the session next time.
	s.remember(token.(string), time.Time{})
	return token.(string), nil
}

func (s *SessionTokenSource) remember(token string, expiry time.Time) {
	s.mu.Lock()
	s.token, s.expiry, s.readAt = token, expiry, time.Now()
	s.mu.Unlock()
}

// refreshOnce performs a single, serialized refresh via the shared critical
// section in cliauth (cross-process lock → re-read → skip-or-redeem →
// persist): a sibling process may have rotated the token while we waited, in
// which case its fresh access token is returned without redeeming our
// (now-spent) refresh token.
func (s *SessionTokenSource) refreshOnce(ctx context.Context) (string, error) {
	refreshed, err := cliauth.RefreshSessionLocked(ctx, s.BackendURL, s.Version, refreshSkew)
	if err != nil {
		if errors.Is(err, cliauth.ErrSessionRevoked) {
			// Session already cleared by RefreshSession; do not wrap so the
			// caller sees the single actionable message.
			return "", cliauth.ErrSessionRevoked
		}
		if errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		return "", fmt.Errorf("refresh Orun login: %w", err)
	}
	if refreshed.AccessToken == "" {
		return "", fmt.Errorf("refreshed Orun login did not return an access token")
	}
	return refreshed.AccessToken, nil
}

// ResolveOptions controls token and namespace resolution.
type ResolveOptions struct {
	BackendURL   string
	Version      string
	Interactive  bool
	RequireLogin bool
	NamespaceID  string
	// Org is the claimed org (slug or org_…) from --org/ORUN_ORG/intent.yaml,
	// passed to the OIDC exchange to disambiguate a repo linked across orgs.
	Org string
}

// ResolvedAuth describes the selected auth source and optional local namespace.
type ResolvedAuth struct {
	TokenSource  TokenSource
	NamespaceID  string
	GitHubLogin  string
	ResolvedMode string
}

// ResolveAuth returns the appropriate remote-state auth information.
func ResolveAuth(ctx context.Context, opts ResolveOptions) (*ResolvedAuth, error) {
	if isGitHubActionsOIDC() {
		return &ResolvedAuth{
			TokenSource:  NewOIDCExchangeSource(DefaultOIDCAudience, opts.BackendURL, opts.Org),
			ResolvedMode: "oidc",
		}, nil
	}
	if token := strings.TrimSpace(os.Getenv("ORUN_TOKEN")); token != "" {
		return &ResolvedAuth{
			TokenSource:  NewStaticTokenSource(token),
			NamespaceID:  strings.TrimSpace(opts.NamespaceID),
			ResolvedMode: "static",
		}, nil
	}
	// GS2: a grounded sandbox authenticates as its own session. serve writes
	// every token rotation to this file, so reading it per call keeps every
	// in-sandbox `orun` verb on a live credential — and the lease that kills
	// the session kills this too, with no extra revocation path.
	if path := strings.TrimSpace(os.Getenv("ORUN_TOKEN_FILE")); path != "" {
		return &ResolvedAuth{
			TokenSource:  NewFileTokenSource(path),
			NamespaceID:  strings.TrimSpace(opts.NamespaceID),
			ResolvedMode: "file",
		}, nil
	}
	if strings.TrimSpace(opts.BackendURL) == "" {
		return nil, fmt.Errorf("missing backend URL for local Orun session auth")
	}
	creds, err := cliauth.LoadSession()
	if err != nil && errors.Is(err, os.ErrNotExist) {
		// No session stored — the file store reports it as ErrNotExist (the
		// keychain as nil, nil, handled below). Either way: genuinely no login.
		creds, err = nil, nil
	}
	if err != nil {
		// A store that could not be READ is not a store that is empty: this is a
		// keychain that refused or timed out, a held store lock, or a corrupt
		// credentials file. Calling that "no local Orun login found" sent people to
		// log in again over a login that was still there (it read that way during
		// the 2026-09-18 logout investigation: `auth status` showed the user and
		// `auth token`, a moment later, said there was no login at all).
		return nil, fmt.Errorf("read the stored Orun login: %w (the login may still be valid; retry, or set ORUN_CREDENTIAL_STORE=file if the keychain keeps failing)", err)
	}
	if creds == nil {
		if opts.Interactive {
			return nil, fmt.Errorf("no local Orun login found; run `orun auth login` or `orun auth login --device`")
		}
		return nil, fmt.Errorf("no local Orun login found; run `orun auth login --device` or set ORUN_TOKEN")
	}
	if strings.TrimSpace(creds.BackendURL) != "" && !sameURL(creds.BackendURL, opts.BackendURL) {
		return nil, fmt.Errorf("stored Orun login targets %s; run `orun auth login --backend-url %s`", creds.BackendURL, opts.BackendURL)
	}
	namespaceID := strings.TrimSpace(opts.NamespaceID)
	if namespaceID != "" && !containsString(creds.AllowedNamespaceIDs, namespaceID) {
		cfgLink, linkErr := cliauth.FindRepoLinkByNamespaceID(opts.BackendURL, namespaceID)
		if linkErr == nil && cfgLink != nil {
			// cached link confirms this namespace; JWT claims may lag a re-login.
		} else {
			return nil, fmt.Errorf("current Orun login is not authorized for namespace %s; run `orun auth login` again or relink the repo", namespaceID)
		}
	}
	return &ResolvedAuth{
		TokenSource: &SessionTokenSource{
			BackendURL: opts.BackendURL,
			Version:    opts.Version,
		},
		NamespaceID:  namespaceID,
		GitHubLogin:  creds.GitHubLogin,
		ResolvedMode: "session",
	}, nil
}

// ResolveTokenSource returns the remote-state token source plus local namespace.
func ResolveTokenSource(ctx context.Context, opts ResolveOptions) (TokenSource, string, string, error) {
	resolved, err := ResolveAuth(ctx, opts)
	if err != nil {
		return nil, "", "", err
	}
	return resolved.TokenSource, resolved.NamespaceID, resolved.GitHubLogin, nil
}

// isGitHubActionsOIDC reports whether OIDC token acquisition is possible.
func isGitHubActionsOIDC() bool {
	return os.Getenv("GITHUB_ACTIONS") == "true" &&
		os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL") != "" &&
		os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN") != ""
}

func tokenExpired(exp time.Time) bool {
	if exp.IsZero() {
		return false
	}
	return time.Now().Add(refreshSkew).After(exp)
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func sameURL(a, b string) bool {
	return strings.EqualFold(strings.TrimRight(strings.TrimSpace(a), "/"), strings.TrimRight(strings.TrimSpace(b), "/"))
}
