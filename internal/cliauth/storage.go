package cliauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/sourceplane/orun/internal/hostos"
)

const (
	keychainService = "io.sourceplane.orun"
	keychainAccount = "cli-session"
)

var (
	userHomeDir = os.UserHomeDir
	lookPath    = exec.LookPath
	execCommand = exec.Command
)

// CredentialStore persists CLI session credentials.
type CredentialStore interface {
	Load() (*Credentials, error)
	Save(*Credentials) error
	Clear() error
}

// DefaultCredentialStore returns the standard keychain-or-file credential store.
func DefaultCredentialStore() CredentialStore {
	return &defaultCredentialStore{
		keychain: &keychainCredentialStore{},
		file:     &fileCredentialStore{},
	}
}

func configPath() (string, error) {
	base, err := configBaseDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "config.yaml"), nil
}

func credentialsPath() (string, error) {
	base, err := configBaseDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "credentials.json"), nil
}

func configBaseDir() (string, error) {
	home, err := userHomeDir()
	if err != nil {
		return "", fmt.Errorf("determine user home directory: %w", err)
	}
	return filepath.Join(home, ".orun"), nil
}

func ensureConfigDir() (string, error) {
	base, err := configBaseDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", fmt.Errorf("create %s: %w", base, err)
	}
	return base, nil
}

// LoadConfig reads ~/.orun/config.yaml.
func LoadConfig() (*Config, error) {
	path, err := configPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &Config{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &cfg, nil
}

// SaveConfig writes ~/.orun/config.yaml.
func SaveConfig(cfg *Config) error {
	if cfg == nil {
		cfg = &Config{}
	}
	if _, err := ensureConfigDir(); err != nil {
		return err
	}
	path, err := configPath()
	if err != nil {
		return err
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// SelectedWorkspace reads the working workspace chosen with `orun workspace
// use`. It is consulted on the resolution path of every workspace-scoped
// command, so it never fails the caller: an unreadable or absent config is
// simply "nothing selected".
func SelectedWorkspace() WorkspaceSelection {
	cfg, err := LoadConfig()
	if err != nil || cfg == nil {
		return WorkspaceSelection{}
	}
	return cfg.Workspace
}

// SelectWorkspace persists the working workspace, preserving the rest of the
// config file. Passing an empty id clears the selection.
func SelectWorkspace(sel WorkspaceSelection) error {
	cfg, err := LoadConfig()
	if err != nil {
		return err
	}
	if cfg == nil {
		cfg = &Config{}
	}
	cfg.Workspace = WorkspaceSelection{
		ID:    strings.TrimSpace(sel.ID),
		Slug:  strings.TrimSpace(sel.Slug),
		SetAt: strings.TrimSpace(sel.SetAt),
	}
	return SaveConfig(cfg)
}

// SaveSession stores session credentials and updates the default backend URL.
func SaveSession(creds *Credentials) error {
	if creds == nil {
		return fmt.Errorf("missing credentials")
	}
	if err := DefaultCredentialStore().Save(creds); err != nil {
		return err
	}
	if strings.TrimSpace(creds.BackendURL) == "" {
		return nil
	}
	cfg, err := LoadConfig()
	if err != nil {
		return err
	}
	setConfigBackendURL(cfg, strings.TrimSpace(creds.BackendURL))
	return SaveConfig(cfg)
}

// setConfigBackendURL writes the backend URL to the preferred cloud.url field
// and keeps the deprecated backend.url alias in sync when it was already set,
// so existing tooling that reads backend.url keeps working for one release.
func setConfigBackendURL(cfg *Config, url string) {
	if cfg == nil || strings.TrimSpace(url) == "" {
		return
	}
	url = strings.TrimSpace(url)
	cfg.Cloud.URL = url
	if strings.TrimSpace(cfg.Backend.URL) != "" {
		cfg.Backend.URL = url
	}
}

// ResolvedBackendURL returns the configured backend URL, preferring the cloud
// block and falling back to the deprecated backend.url alias.
func (c *Config) ResolvedBackendURL() string {
	if c == nil {
		return ""
	}
	if u := strings.TrimSpace(c.Cloud.URL); u != "" {
		return u
	}
	return strings.TrimSpace(c.Backend.URL)
}

// UsesDeprecatedBackendURL reports whether the resolved backend URL came only
// from the deprecated backend.url alias (cloud.url unset). Callers can use this
// to emit the one-line deprecation warning (design §8).
func (c *Config) UsesDeprecatedBackendURL() bool {
	if c == nil {
		return false
	}
	return strings.TrimSpace(c.Cloud.URL) == "" && strings.TrimSpace(c.Backend.URL) != ""
}

// LoadSession reads stored CLI session credentials, applying the one-time
// org-model migration (allowedNamespaceIds → orgs) on read.
func LoadSession() (*Credentials, error) {
	creds, err := DefaultCredentialStore().Load()
	if err != nil {
		return nil, err
	}
	if creds == nil {
		return nil, nil
	}
	if migrateCredentialsOrgs(creds) {
		// Best-effort rewrite so the migration runs once; ignore write errors
		// (the in-memory creds are already migrated for this process).
		_ = DefaultCredentialStore().Save(creds)
	}
	return creds, nil
}

// migrateCredentialsOrgs populates Orgs from a legacy credentials file that
// carries only allowedNamespaceIds. Returns true when it mutated creds (and a
// rewrite is warranted). AllowedNamespaceIDs is kept for back-compat with the
// OSS backend (retired in OC6).
func migrateCredentialsOrgs(creds *Credentials) bool {
	if creds == nil || len(creds.Orgs) > 0 || len(creds.AllowedNamespaceIDs) == 0 {
		return false
	}
	orgs := make([]OrgRef, 0, len(creds.AllowedNamespaceIDs))
	for _, id := range creds.AllowedNamespaceIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		orgs = append(orgs, OrgRef{ID: id})
	}
	if len(orgs) == 0 {
		return false
	}
	creds.Orgs = orgs
	return true
}

// ClearSession removes stored CLI session credentials.
func ClearSession() error {
	return DefaultCredentialStore().Clear()
}

// UpsertRepoLink stores or updates a repo link in ~/.orun/config.yaml.
func UpsertRepoLink(link RepoLink) error {
	cfg, err := LoadConfig()
	if err != nil {
		return err
	}
	updated := false
	for i := range cfg.Repos {
		if sameRepoLink(cfg.Repos[i], link) {
			cfg.Repos[i] = link
			updated = true
			break
		}
	}
	if !updated {
		cfg.Repos = append(cfg.Repos, link)
	}
	setConfigBackendURL(cfg, strings.TrimSpace(link.BackendURL))
	return SaveConfig(cfg)
}

// RemoveRepoLink drops a stored repo link for the backend/remote/repo tuple
// from ~/.orun/config.yaml. It is a no-op (returns nil) when no link matches.
func RemoveRepoLink(backendURL, gitRemote, repoFullName string) error {
	cfg, err := LoadConfig()
	if err != nil {
		return err
	}
	target := RepoLink{BackendURL: backendURL, GitRemote: gitRemote, RepoFullName: repoFullName}
	kept := cfg.Repos[:0]
	removed := false
	for _, link := range cfg.Repos {
		if sameRepoLink(link, target) {
			removed = true
			continue
		}
		kept = append(kept, link)
	}
	if !removed {
		return nil
	}
	cfg.Repos = kept
	return SaveConfig(cfg)
}

// FindRepoLink returns a stored repo link for the backend/remote/repo tuple.
func FindRepoLink(backendURL, gitRemote, repoFullName string) (*RepoLink, error) {
	cfg, err := LoadConfig()
	if err != nil {
		return nil, err
	}
	backendURL = strings.TrimSpace(backendURL)
	gitRemote = strings.TrimSpace(gitRemote)
	repoFullName = strings.TrimSpace(repoFullName)
	for i := range cfg.Repos {
		link := cfg.Repos[i]
		if backendURL != "" && !sameURL(link.BackendURL, backendURL) {
			continue
		}
		if repoFullName != "" && strings.EqualFold(link.RepoFullName, repoFullName) {
			return &link, nil
		}
		if gitRemote != "" && sameURL(link.GitRemote, gitRemote) {
			return &link, nil
		}
	}
	return nil, nil
}

// SaveBootstrapMetadata stores non-secret backend init metadata in ~/.orun/config.yaml.
// It also sets backend.url when backendURL is non-empty, so auth/cloud/run commands
// can find the default backend without extra flags.
func SaveBootstrapMetadata(meta BackendBootstrap, backendURL string) error {
	cfg, err := LoadConfig()
	if err != nil {
		return err
	}
	cfg.BackendBootstrap = &meta
	setConfigBackendURL(cfg, strings.TrimSpace(backendURL))
	return SaveConfig(cfg)
}

// LoadBootstrapMetadata returns the stored backend bootstrap metadata, or nil if none.
func LoadBootstrapMetadata() (*BackendBootstrap, error) {
	cfg, err := LoadConfig()
	if err != nil {
		return nil, err
	}
	return cfg.BackendBootstrap, nil
}

// ClearBootstrapMetadata removes stored backend bootstrap metadata.
func ClearBootstrapMetadata() error {
	cfg, err := LoadConfig()
	if err != nil {
		return err
	}
	cfg.BackendBootstrap = nil
	return SaveConfig(cfg)
}

// FindRepoLinkByNamespaceID returns a stored repo link matching backendURL and
// namespaceID. Used when we only know the namespace ID, not the slug or remote.
func FindRepoLinkByNamespaceID(backendURL, namespaceID string) (*RepoLink, error) {
	cfg, err := LoadConfig()
	if err != nil {
		return nil, err
	}
	backendURL = strings.TrimSpace(backendURL)
	namespaceID = strings.TrimSpace(namespaceID)
	for i := range cfg.Repos {
		link := cfg.Repos[i]
		if backendURL != "" && !sameURL(link.BackendURL, backendURL) {
			continue
		}
		if namespaceID != "" && link.NamespaceID == namespaceID {
			return &link, nil
		}
	}
	return nil, nil
}

func sameRepoLink(a, b RepoLink) bool {
	if strings.TrimSpace(a.RepoFullName) != "" && strings.EqualFold(a.RepoFullName, b.RepoFullName) && sameURL(a.BackendURL, b.BackendURL) {
		return true
	}
	return strings.TrimSpace(a.GitRemote) != "" && sameURL(a.GitRemote, b.GitRemote) && sameURL(a.BackendURL, b.BackendURL)
}

func sameURL(a, b string) bool {
	return strings.EqualFold(strings.TrimRight(strings.TrimSpace(a), "/"), strings.TrimRight(strings.TrimSpace(b), "/"))
}

type defaultCredentialStore struct {
	keychain *keychainCredentialStore
	file     *fileCredentialStore
}

// Load/Save/Clear hold the cross-process store lock (shared read, exclusive
// write): the keychain update (`security -U`) has a delete/re-add window and
// the keychain→file fallback is a two-step transition — an unguarded reader in
// either window sees "not logged in", or worse, stale credentials whose
// rotating refresh token was already spent (redeeming it revokes the family).

func (s *defaultCredentialStore) Load() (*Credentials, error) {
	var creds *Credentials
	err := withStoreLock(false, func() error {
		var loadErr error
		creds, loadErr = s.loadLocked()
		return loadErr
	})
	return creds, err
}

func (s *defaultCredentialStore) loadLocked() (*Credentials, error) {
	if s.keychain.available() {
		creds, err := s.keychain.Load()
		if err == nil {
			return creds, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return s.file.Load()
}

func (s *defaultCredentialStore) Save(creds *Credentials) error {
	return withStoreLock(true, func() error {
		if s.keychain.available() {
			if err := s.keychain.Save(creds); err == nil {
				_ = s.file.Clear()
				return nil
			}
			// Keychain rejected the write (locked, denied, transient): fall back
			// to the file — and best-effort drop the keychain entry, which now
			// holds SUPERSEDED credentials. Load prefers the keychain, so a
			// surviving stale entry would shadow the fresh file and the next
			// refresh would redeem an already-spent rotating token, revoking the
			// whole session family.
			_ = s.keychain.Clear()
		}
		return s.file.Save(creds)
	})
}

func (s *defaultCredentialStore) Clear() error {
	return withStoreLock(true, func() error {
		var errs []error
		if s.keychain.available() {
			if err := s.keychain.Clear(); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
		if err := s.file.Clear(); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
		if len(errs) == 0 {
			return nil
		}
		return errs[0]
	})
}

type keychainCredentialStore struct{}

// keychainUsable memoizes the default-keychain probe: every credential
// operation consults available(), and the probe shells out.
var keychainUsable = struct {
	once sync.Once
	ok   bool
}{}

func (s *keychainCredentialStore) available() bool {
	// ORUN_CREDENTIAL_STORE picks the store explicitly: "file" for
	// environments where the keychain misbehaves, "keychain" to force it
	// (skipping the usability probe), empty/"auto" for the default.
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ORUN_CREDENTIAL_STORE"))) {
	case "file":
		return false
	case "keychain":
		return runtime.GOOS == "darwin"
	}
	// A TEST BINARY NEVER REACHES THE DEVELOPER'S KEYCHAIN unless it names
	// the keychain explicitly (above). The keychain does not follow $HOME, so
	// the t.Setenv("HOME", t.TempDir()) every session test relies on isolated
	// only the FILE store: a test that saved a fake session or cleared one
	// (cmd/orun's personal-org tests do both) wrote to the real login item of
	// whoever ran `go test` on a Mac, and a refresh test that expects a
	// revocation deletes it. Whether that happened depended on which test in
	// the process probed first, since the probe is memoized. It showed up as
	// a developer's `orun auth login` vanishing mid-session.
	if testing.Testing() {
		return false
	}
	if runtime.GOOS != "darwin" {
		return false
	}
	if _, err := lookPath("security"); err != nil {
		return false
	}
	// A reachable `security` binary is NOT a usable keychain. In contexts
	// with no default keychain (isolated HOME, launchd/CI sessions), a
	// keychain write makes securityd throw a BLOCKING GUI dialog ("A
	// keychain cannot be found to store …") on the console user's screen —
	// and a failed or shadowed write loses the single-use rotating refresh
	// token, revoking the whole session family. Probe the default keychain
	// non-interactively and fall back to the file store when there is none.
	keychainUsable.once.Do(func() {
		keychainUsable.ok = execCommand("security", "default-keychain", "-d", "user").Run() == nil
	})
	return keychainUsable.ok
}

func (s *keychainCredentialStore) Load() (*Credentials, error) {
	cmd := execCommand("security", "find-generic-password", "-a", keychainAccount, "-s", keychainService, "-w")
	output, err := cmd.Output()
	if err != nil {
		return nil, os.ErrNotExist
	}
	var creds Credentials
	if err := json.Unmarshal(output, &creds); err != nil {
		return nil, fmt.Errorf("parse credentials from keychain: %w", err)
	}
	return &creds, nil
}

func (s *keychainCredentialStore) Save(creds *Credentials) error {
	data, err := json.Marshal(creds)
	if err != nil {
		return fmt.Errorf("marshal credentials: %w", err)
	}
	cmd := execCommand("security", "add-generic-password", "-a", keychainAccount, "-s", keychainService, "-U", "-w", string(data))
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("save credentials to keychain: %v (%s)", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func (s *keychainCredentialStore) Clear() error {
	cmd := execCommand("security", "delete-generic-password", "-a", keychainAccount, "-s", keychainService)
	if output, err := cmd.CombinedOutput(); err != nil {
		if strings.Contains(strings.ToLower(string(output)), "could not be found") {
			return os.ErrNotExist
		}
		return fmt.Errorf("delete credentials from keychain: %v (%s)", err, strings.TrimSpace(string(output)))
	}
	return nil
}

type fileCredentialStore struct{}

func (s *fileCredentialStore) Load() (*Credentials, error) {
	path, err := credentialsPath()
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	// Refuse to read credentials that are group/other-readable: a 0600 file is
	// enforced on write, so looser permissions mean the file was tampered with
	// or copied insecurely. Surface a fix-it message rather than silently
	// trusting it. (No-op on Windows, where Unix perm bits are not meaningful.)
	if hostos.PrivateModes {
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			return nil, fmt.Errorf(
				"%s is world/group-readable (mode %#o); refusing to read it. Fix with: chmod 600 %s",
				path, perm, path)
		}
	}
	data, err := hostos.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var creds Credentials
	if err := json.Unmarshal(data, &creds); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &creds, nil
}

func (s *fileCredentialStore) Save(creds *Credentials) error {
	if _, err := ensureConfigDir(); err != nil {
		return err
	}
	path, err := credentialsPath()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal credentials: %w", err)
	}
	// Atomic replace (temp + rename): a concurrent reader must never observe a
	// truncated credentials file — a torn read parses as "not logged in" or, if
	// it drops only the refresh token, as a session that cannot renew.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".credentials-*.json")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write %s: %w", path, err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := hostos.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

func (s *fileCredentialStore) Clear() error {
	path, err := credentialsPath()
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return os.ErrNotExist
		}
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}
