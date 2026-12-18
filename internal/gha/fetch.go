package gha

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sourceplane/orun/internal/cachehome"
	"github.com/sourceplane/orun/internal/hostos"
)

var shaPattern = regexp.MustCompile(`^[a-fA-F0-9]{40}$`)

// The action cache's time bounds (specs/orun-cache-efficiency CE0). A
// download is bounded by progress, not by a wall-clock total: it fails when
// no byte has arrived for downloadIdleTimeout, and a slow link that keeps
// moving completes. A process waiting for another's download of the same
// action waits actionFetchLockWait, longer than any download the idle bound
// lets through, and reclaims a lock whose holder stopped refreshing it.
var (
	downloadIdleTimeout = 30 * time.Second
	refResolveTimeout   = 30 * time.Second
	actionFetchLockWait = 10 * time.Minute
	lockTouchInterval   = 5 * time.Second
	lockStaleAfter      = 60 * time.Second
)

// How long a resolved ref is trusted on disk before it is resolved again
// (specs/orun-cache-efficiency CE1). A SHA never changes; a tag such as v4 is
// moved to each new minor release, a branch on every push. Within a process
// a ref is resolved once whatever its age, and a resolve that fails keeps
// serving the entry on disk, with a note, so an offline machine still runs.
var (
	refTagTTL    = 24 * time.Hour
	refBranchTTL = time.Hour
)

var versionTagPattern = regexp.MustCompile(`^v?\d+(\.\d+){0,3}([-+.][A-Za-z0-9.-]+)?$`)

// refTTL is how long a resolved ref is trusted: a version-shaped tag for
// refTagTTL, anything else (a branch, a named tag) for refBranchTTL.
func refTTL(ref string) time.Duration {
	if versionTagPattern.MatchString(strings.TrimSpace(ref)) {
		return refTagTTL
	}
	return refBranchTTL
}

type resolvedAction struct {
	Reference   ActionReference
	ResolvedRef string
	CacheDir    string
	ActionDir   string
	Metadata    *ActionMetadata
}

func (e *Engine) resolveAction(ctx context.Context, baseDir string, apiURL string, token string, raw string) (*resolvedAction, error) {
	reference, err := ParseActionReference(raw)
	if err != nil {
		return nil, err
	}

	switch reference.Kind {
	case referenceKindLocal:
		actionDir := filepath.Clean(filepath.Join(baseDir, reference.Local))
		metadata, _, err := LoadActionMetadata(actionDir)
		if err != nil {
			return nil, err
		}
		return &resolvedAction{Reference: reference, ActionDir: actionDir, Metadata: metadata}, nil
	case referenceKindRemote:
		return e.fetchRemoteAction(ctx, apiURL, token, reference)
	default:
		return &resolvedAction{Reference: reference}, nil
	}
}

func (e *Engine) fetchRemoteAction(ctx context.Context, apiURL string, token string, reference ActionReference) (*resolvedAction, error) {
	resolvedRef, err := e.resolveRemoteRef(ctx, apiURL, token, reference)
	if err != nil {
		return nil, err
	}

	actionKey := reference.CachePath() + "@" + resolvedRef + "#" + reference.Path
	e.actionCacheMu.RLock()
	if cached := e.actionCache[actionKey]; cached != nil {
		e.actionCacheMu.RUnlock()
		return cached, nil
	}
	e.actionCacheMu.RUnlock()

	result, err, _ := e.actionFetchSF.Do(actionKey, func() (interface{}, error) {
		e.actionCacheMu.RLock()
		if cached := e.actionCache[actionKey]; cached != nil {
			e.actionCacheMu.RUnlock()
			return cached, nil
		}
		e.actionCacheMu.RUnlock()

		cacheDir := filepath.Join(e.cacheDir, reference.CachePath(), resolvedRef)
		markerPath := filepath.Join(cacheDir, ".ready")
		lockPath := cacheDir + ".lock"

		if _, err := os.Stat(markerPath); err == nil {
			loaded, err := e.loadCachedAction(reference, resolvedRef, cacheDir)
			if err != nil {
				return nil, err
			}
			cachehome.Touch(cacheDir)
			e.actionCacheMu.Lock()
			e.actionCache[actionKey] = loaded
			e.actionCacheMu.Unlock()
			return loaded, nil
		}

		if err := os.MkdirAll(filepath.Dir(cacheDir), 0755); err != nil {
			return nil, fmt.Errorf("create cache parent for %s: %w", reference.Repository(), err)
		}

		if err := withLock(lockPath, actionFetchLockWait, func() error {
			if _, err := os.Stat(markerPath); err == nil {
				return nil
			}

			tempDir := cacheDir + ".tmp"
			_ = os.RemoveAll(tempDir)
			if err := os.MkdirAll(tempDir, 0755); err != nil {
				return fmt.Errorf("create temp cache directory: %w", err)
			}

			// By the resolved SHA, never by the tag or branch as written: the
			// directory named by a SHA holds that commit even if the ref moved
			// between the resolve and the download.
			archiveURL := strings.TrimRight(apiURL, "/") + "/repos/" + reference.Repository() + "/tarball/" + resolvedRef
			if err := e.downloadAndExtractTarball(ctx, archiveURL, token, tempDir); err != nil {
				_ = os.RemoveAll(tempDir)
				return err
			}

			if err := os.WriteFile(filepath.Join(tempDir, ".ready"), []byte(resolvedRef), 0644); err != nil {
				_ = os.RemoveAll(tempDir)
				return fmt.Errorf("write cache marker: %w", err)
			}

			_ = os.RemoveAll(cacheDir)
			if err := os.Rename(tempDir, cacheDir); err != nil {
				_ = os.RemoveAll(tempDir)
				return fmt.Errorf("promote cached action: %w", err)
			}
			return nil
		}); err != nil {
			return nil, err
		}

		loaded, err := e.loadCachedAction(reference, resolvedRef, cacheDir)
		if err != nil {
			return nil, err
		}
		e.actionCacheMu.Lock()
		e.actionCache[actionKey] = loaded
		e.actionCacheMu.Unlock()
		return loaded, nil
	})
	if err != nil {
		return nil, err
	}
	return result.(*resolvedAction), nil
}

func (e *Engine) loadCachedAction(reference ActionReference, resolvedRef string, cacheDir string) (*resolvedAction, error) {
	actionDir := cacheDir
	if reference.Path != "" {
		actionDir = filepath.Join(cacheDir, filepath.FromSlash(reference.Path))
	}

	metadata, _, err := LoadActionMetadata(actionDir)
	if err != nil {
		return nil, err
	}

	return &resolvedAction{
		Reference:   reference,
		ResolvedRef: resolvedRef,
		CacheDir:    cacheDir,
		ActionDir:   actionDir,
		Metadata:    metadata,
	}, nil
}

func (e *Engine) resolveRemoteRef(ctx context.Context, apiURL string, token string, reference ActionReference) (string, error) {
	if shaPattern.MatchString(reference.Ref) {
		return strings.ToLower(reference.Ref), nil
	}

	cacheKey := reference.Repository() + "@" + reference.Ref
	e.refCacheMu.RLock()
	if sha, ok := e.refCache[cacheKey]; ok {
		e.refCacheMu.RUnlock()
		return sha, nil
	}
	e.refCacheMu.RUnlock()
	remember := func(sha string) {
		e.refCacheMu.Lock()
		e.refCache[cacheKey] = sha
		e.refCacheMu.Unlock()
	}

	entry, onDisk := e.readRefFromDisk(reference)
	if onDisk && !e.refreshActions && time.Since(entry.resolvedAt) <= refTTL(reference.Ref) {
		remember(entry.sha)
		return entry.sha, nil
	}

	result, err, _ := e.refResolveSF.Do(cacheKey, func() (interface{}, error) {
		e.refCacheMu.RLock()
		if sha, ok := e.refCache[cacheKey]; ok {
			e.refCacheMu.RUnlock()
			return sha, nil
		}
		e.refCacheMu.RUnlock()

		sha, err := e.resolveRemoteRefAPI(ctx, apiURL, token, reference)
		if err != nil {
			if onDisk {
				// Offline, rate-limited, or the API is down: the version this
				// machine resolved before still runs; say so once per process.
				e.warnf("could not resolve %s@%s (%v); using the version resolved %s ago",
					reference.Repository(), reference.Ref, err, time.Since(entry.resolvedAt).Round(time.Minute))
				remember(entry.sha)
				return entry.sha, nil
			}
			return "", err
		}
		remember(sha)
		e.writeRefToDisk(reference, sha)
		return sha, nil
	})
	if err != nil {
		return "", err
	}
	return result.(string), nil
}

func (e *Engine) resolveRemoteRefAPI(ctx context.Context, apiURL string, token string, reference ActionReference) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, refResolveTimeout)
	defer cancel()
	url := strings.TrimRight(apiURL, "/") + "/repos/" + reference.Repository() + "/commits/" + reference.Ref
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("create ref resolution request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "orun")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	response, err := e.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("resolve %s@%s: %w", reference.Repository(), reference.Ref, err)
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return "", fmt.Errorf("resolve %s@%s: unexpected status %d: %s", reference.Repository(), reference.Ref, response.StatusCode, strings.TrimSpace(string(body)))
	}

	var payload struct {
		SHA string `json:"sha"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return "", fmt.Errorf("decode resolved ref for %s@%s: %w", reference.Repository(), reference.Ref, err)
	}
	if !shaPattern.MatchString(payload.SHA) {
		return "", fmt.Errorf("resolve %s@%s returned invalid sha %q", reference.Repository(), reference.Ref, payload.SHA)
	}
	return strings.ToLower(payload.SHA), nil
}

func (e *Engine) downloadAndExtractTarball(ctx context.Context, archiveURL string, token string, destination string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, archiveURL, nil)
	if err != nil {
		return fmt.Errorf("create tarball request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "orun")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	response, err := e.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("download tarball: %w", err)
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return fmt.Errorf("download tarball: unexpected status %d: %s", response.StatusCode, strings.TrimSpace(string(body)))
	}

	// Bounded by progress: the body may take as long as it takes while bytes
	// keep arriving; a stall of downloadIdleTimeout cancels it.
	body := newProgressReader(response.Body, downloadIdleTimeout, cancel)
	defer body.Close()
	if err := extractTarGzStream(body, destination); err != nil {
		if body.stalled.Load() {
			return fmt.Errorf("download tarball: no data received for %s", downloadIdleTimeout)
		}
		return err
	}
	return nil
}

// progressReader cancels a download that stops making progress: every read
// that returns bytes pushes the deadline out by idle; a deadline that passes
// cancels the request's context and marks the reader stalled, so the caller
// can report the stall rather than a bare cancellation.
type progressReader struct {
	r       io.ReadCloser
	idle    time.Duration
	timer   *time.Timer
	stalled atomic.Bool
}

func newProgressReader(r io.ReadCloser, idle time.Duration, cancel context.CancelFunc) *progressReader {
	p := &progressReader{r: r, idle: idle}
	p.timer = time.AfterFunc(idle, func() {
		p.stalled.Store(true)
		cancel()
	})
	return p
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.timer.Reset(p.idle)
	}
	return n, err
}

func (p *progressReader) Close() error {
	p.timer.Stop()
	return p.r.Close()
}

// extractTarGzStream extracts a GitHub repository tarball (one top-level
// directory, dropped) from r into destination.
func extractTarGzStream(r io.Reader, destination string) error {
	gzipReader, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("open action tarball: %w", err)
	}
	defer gzipReader.Close()

	// Links are made after every file is in place: no file is ever written
	// through one, and Windows needs to see what a link points at to make it.
	var links []archiveLink
	tarReader := tar.NewReader(gzipReader)
	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read action tar entry: %w", err)
		}

		name := strings.TrimPrefix(header.Name, "./")
		parts := strings.SplitN(name, "/", 2)
		if len(parts) != 2 {
			continue
		}
		relativePath := parts[1]
		if relativePath == "" {
			continue
		}
		if !filepath.IsLocal(filepath.FromSlash(relativePath)) {
			return fmt.Errorf("action tar entry %q is outside the action", header.Name)
		}

		targetPath := filepath.Join(destination, filepath.FromSlash(relativePath))
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(targetPath, os.FileMode(header.Mode)); err != nil {
				return fmt.Errorf("create extracted directory %s: %w", targetPath, err)
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
				return fmt.Errorf("create parent directory for %s: %w", targetPath, err)
			}
			file, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(header.Mode))
			if err != nil {
				return fmt.Errorf("create extracted file %s: %w", targetPath, err)
			}
			if _, err := io.Copy(file, tarReader); err != nil {
				_ = file.Close()
				return fmt.Errorf("write extracted file %s: %w", targetPath, err)
			}
			if err := file.Close(); err != nil {
				return fmt.Errorf("close extracted file %s: %w", targetPath, err)
			}
		case tar.TypeSymlink:
			links = append(links, archiveLink{path: filepath.FromSlash(relativePath), target: filepath.FromSlash(header.Linkname)})
		}
	}

	return extractLinks(destination, links)
}

// archiveLink is a symlink entry: its path in the action and what it names.
type archiveLink struct{ path, target string }

// extractLinks makes an archive's links. One that leads outside the action, or
// to nothing, is left out: the action cannot have meant a file of this
// machine, and repositories do carry such links among their test fixtures.
func extractLinks(destination string, links []archiveLink) error {
	if len(links) == 0 {
		return nil
	}
	real, err := filepath.EvalSymlinks(destination)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", destination, err)
	}
	// root refuses to make a directory through a link that leads outside.
	root, err := os.OpenRoot(real)
	if err != nil {
		return fmt.Errorf("open %s: %w", real, err)
	}
	defer root.Close()

	// A link may name another link that comes later, so go round until a pass
	// makes none.
	for len(links) > 0 {
		var waiting []archiveLink
		for _, link := range links {
			if err := root.MkdirAll(filepath.Dir(link.path), 0755); err != nil {
				return fmt.Errorf("create parent directory for symlink %s: %w", link.path, err)
			}
			parent, err := filepath.EvalSymlinks(filepath.Join(real, filepath.Dir(link.path)))
			if err != nil {
				return fmt.Errorf("resolve the directory of symlink %s: %w", link.path, err)
			}
			if filepath.IsAbs(link.target) || !insideDir(real, parent) {
				continue
			}
			// Not filepath.Join: it would cancel "link/.." on paper, where the
			// system goes through the link first.
			resolved, err := filepath.EvalSymlinks(parent + string(filepath.Separator) + link.target)
			if err != nil {
				waiting = append(waiting, link)
				continue
			}
			if !insideDir(real, resolved) {
				continue
			}
			if err := hostos.Symlink(link.target, filepath.Join(parent, filepath.Base(link.path))); err != nil && !os.IsExist(err) {
				return fmt.Errorf("create extracted symlink %s: %w", link.path, err)
			}
		}
		if len(waiting) == len(links) {
			return nil
		}
		links = waiting
	}
	return nil
}

// insideDir reports whether path is dir or below it; both are resolved.
func insideDir(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel)
}

var refSlugPattern = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func (e *Engine) refDiskPath(reference ActionReference) string {
	slug := refSlugPattern.ReplaceAllString(reference.Ref, "_")
	if slug == "" {
		return ""
	}
	return filepath.Join(e.cacheDir, reference.CachePath(), "refs", slug)
}

// refEntry is a resolved ref on disk: the SHA and when it was resolved. An
// entry written before the time was recorded has a zero resolvedAt, so it is
// resolved again once and then carries one.
type refEntry struct {
	sha        string
	resolvedAt time.Time
}

// readRefFromDisk returns the ref's entry, honoured only while the action
// directory it names is complete (its .ready marker exists).
func (e *Engine) readRefFromDisk(reference ActionReference) (refEntry, bool) {
	path := e.refDiskPath(reference)
	if path == "" {
		return refEntry{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return refEntry{}, false
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 || !shaPattern.MatchString(fields[0]) {
		return refEntry{}, false
	}
	entry := refEntry{sha: strings.ToLower(fields[0])}
	if len(fields) > 1 {
		if unix, err := strconv.ParseInt(fields[1], 10, 64); err == nil && unix > 0 {
			entry.resolvedAt = time.Unix(unix, 0)
		}
	}
	cacheDir := filepath.Join(e.cacheDir, reference.CachePath(), entry.sha)
	if _, err := os.Stat(filepath.Join(cacheDir, ".ready")); err != nil {
		return refEntry{}, false
	}
	return entry, true
}

// writeRefToDisk records the SHA a ref resolved to and when.
func (e *Engine) writeRefToDisk(reference ActionReference, sha string) {
	path := e.refDiskPath(reference)
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(fmt.Sprintf("%s %d\n", sha, time.Now().Unix())), 0644); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

// warnf hands a note to the engine's owner (stderr, for orun run); nothing
// when no sink was given.
func (e *Engine) warnf(format string, args ...interface{}) {
	if e.warn != nil {
		e.warn(fmt.Sprintf(format, args...))
	}
}

// withLock runs fn holding the lock file at lockPath, which other orun
// processes on the machine contend for. The holder records its pid and
// refreshes the file's mtime every lockTouchInterval while fn runs; a waiter
// that finds a lock untouched for lockStaleAfter knows its holder died
// (killed mid-download, out of memory, Ctrl-C) and reclaims it, so one crash
// never blocks every later run on the machine. The reclaim is a rename, so
// of several waiters only one takes the stale file and the holder that
// replaces it is never deleted by another.
func withLock(lockPath string, timeout time.Duration, fn func() error) error {
	deadline := time.Now().Add(timeout)
	for {
		file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if err == nil {
			_, _ = fmt.Fprintf(file, "%d %d\n", os.Getpid(), time.Now().Unix())
			_ = file.Close()
			stop := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				ticker := time.NewTicker(lockTouchInterval)
				defer ticker.Stop()
				for {
					select {
					case <-stop:
						return
					case <-ticker.C:
						now := time.Now()
						_ = os.Chtimes(lockPath, now, now)
					}
				}
			}()
			fnErr := fn()
			close(stop)
			<-done
			_ = os.Remove(lockPath)
			return fnErr
		}
		if !os.IsExist(err) {
			return fmt.Errorf("acquire lock %s: %w", lockPath, err)
		}
		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > lockStaleAfter {
			stale := lockPath + ".stale"
			if os.Rename(lockPath, stale) == nil {
				_ = os.Remove(stale)
			}
			continue
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for action cache lock %s", lockPath)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
