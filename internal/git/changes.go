package git

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// ChangeDetector detects files that have changed in git
type ChangeDetector struct {
	options ChangeOptions
}

// ChangeOptions defines Nx-style criteria for selecting changed files.
// Priority follows Nx semantics:
// 1) files
// 2) uncommitted
// 3) untracked
// 4) base + head
// 5) base only (committed + uncommitted + untracked)
// 6) default base (main) + current workspace changes
type ChangeOptions struct {
	Base        string
	Head        string
	Files       []string
	Uncommitted bool
	Untracked   bool
	// Dir is the directory git runs in, and the one the returned paths are
	// relative to. Component paths are relative to the intent's directory, so a
	// caller that matches against them sets it to that directory. Empty is the
	// process's own directory. It does not rewrite Files.
	Dir string
}

// NewChangeDetector creates a new change detector
func NewChangeDetector(baseBranch string) *ChangeDetector {
	return NewChangeDetectorWithOptions(ChangeOptions{Base: baseBranch})
}

// NewChangeDetectorWithOptions creates a new change detector with explicit options.
func NewChangeDetectorWithOptions(options ChangeOptions) *ChangeDetector {
	return &ChangeDetector{
		options: options,
	}
}

// GetChangedFiles returns files based on Nx-style affected resolution.
func (cd *ChangeDetector) GetChangedFiles() ([]string, error) {
	options := cd.options

	if len(options.Files) > 0 {
		return normalizeFiles(options.Files), nil
	}

	if options.Uncommitted {
		return normalizeFiles(getUncommittedFiles(options.Dir)), nil
	}

	if options.Untracked {
		return normalizeFiles(getUntrackedFiles(options.Dir)), nil
	}

	base := options.Base
	head := options.Head

	if base == "" {
		base = "main"
	}

	if base != "" && head != "" {
		return normalizeFiles(getFilesUsingBaseAndHead(options.Dir, base, head)), nil
	}

	if base != "" {
		files := append([]string{}, getFilesUsingBaseAndHead(options.Dir, base, "HEAD")...)
		files = append(files, getUncommittedFiles(options.Dir)...)
		files = append(files, getUntrackedFiles(options.Dir)...)
		return normalizeFiles(files), nil
	}

	return []string{}, nil
}

// GetChangedFilesAtRoot returns every changed file in the repository, relative
// to its root, so files outside Dir are in it. It is empty when the caller named
// the files (Files), and outside a repository.
func (cd *ChangeDetector) GetChangedFilesAtRoot() ([]string, error) {
	options := cd.options
	if len(options.Files) > 0 {
		return []string{}, nil
	}
	root := strings.TrimSpace(runGitOutput(options.Dir, "rev-parse", "--show-toplevel"))
	if root == "" {
		return []string{}, nil
	}
	options.Dir = root
	return NewChangeDetectorWithOptions(options).GetChangedFiles()
}

func getUncommittedFiles(dir string) []string {
	unstaged := parseGitOutput(dir, "diff", "--name-only", "--no-renames", "--relative", "HEAD", ".")
	staged := parseGitOutput(dir, "diff", "--cached", "--name-only", "--no-renames", "--relative")
	return append(unstaged, staged...)
}

func getUntrackedFiles(dir string) []string {
	return parseGitOutput(dir, "ls-files", "--others", "--exclude-standard")
}

func getMergeBase(dir string, base string, head string) string {
	mergeBase := strings.TrimSpace(runGitOutput(dir, "merge-base", base, head))
	if mergeBase != "" {
		return mergeBase
	}

	forkPoint := strings.TrimSpace(runGitOutput(dir, "merge-base", "--fork-point", base, head))
	if forkPoint != "" {
		return forkPoint
	}

	// Try origin/base as a fallback in CI where local branch is unavailable.
	if !strings.HasPrefix(base, "origin/") {
		originBase := "origin/" + base
		mergeBase = strings.TrimSpace(runGitOutput(dir, "merge-base", originBase, head))
		if mergeBase != "" {
			return mergeBase
		}
		forkPoint = strings.TrimSpace(runGitOutput(dir, "merge-base", "--fork-point", originBase, head))
		if forkPoint != "" {
			return forkPoint
		}
	}

	return base
}

func getFilesUsingBaseAndHead(dir string, base string, head string) []string {
	resolvedBase := getMergeBase(dir, base, head)
	if resolvedBase == "" {
		resolvedBase = base
	}
	return parseGitOutput(dir, "diff", "--name-only", "--no-renames", "--relative", resolvedBase, head)
}

func parseGitOutput(dir string, args ...string) []string {
	output := runGitOutput(dir, args...)
	if strings.TrimSpace(output) == "" {
		return []string{}
	}

	lines := strings.Split(strings.TrimSpace(output), "\n")
	result := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			result = append(result, line)
		}
	}

	return result
}

func runGitOutput(dir string, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(output)
}

func normalizeFiles(files []string) []string {
	set := make(map[string]struct{}, len(files))
	for _, file := range files {
		file = strings.TrimSpace(file)
		if file == "" {
			continue
		}
		set[file] = struct{}{}
	}

	result := make([]string, 0, len(set))
	for file := range set {
		result = append(result, file)
	}
	sort.Strings(result)

	return result
}

// IsPathChanged checks if any files under a given path have changed
func (cd *ChangeDetector) IsPathChanged(path string) (bool, error) {
	if path == "" || path == "./" {
		// Root path - check all changes
		files, err := cd.GetChangedFiles()
		return len(files) > 0, err
	}

	files, err := cd.GetChangedFiles()
	if err != nil {
		return false, err
	}

	// Normalize path (remove trailing slash)
	path = strings.TrimSuffix(path, "/")

	for _, file := range files {
		// Check if file is under this path
		if strings.HasPrefix(file, path+"/") || file == path {
			return true, nil
		}
	}

	return false, nil
}

// GetChangedFilesUnderPath returns files that have changed under a specific path
func (cd *ChangeDetector) GetChangedFilesUnderPath(path string) ([]string, error) {
	if path == "" || path == "./" {
		return cd.GetChangedFiles()
	}

	files, err := cd.GetChangedFiles()
	if err != nil {
		return []string{}, err
	}

	path = strings.TrimSuffix(path, "/")
	var result []string

	for _, file := range files {
		if strings.HasPrefix(file, path+"/") || file == path {
			result = append(result, file)
		}
	}

	return result, nil
}

// IsIntentFileChanged checks if the intent file itself has changed
func (cd *ChangeDetector) IsIntentFileChanged(intentFile string) (bool, error) {
	files, err := cd.GetChangedFiles()
	if err != nil {
		return false, err
	}

	// Normalize the intentFile path (handle both absolute and relative)
	var intentPaths []string
	intentPaths = append(intentPaths, intentFile)

	// Also check just the filename in case path differs
	intentPaths = append(intentPaths, filepath.Base(intentFile))

	for _, file := range files {
		for _, intentPath := range intentPaths {
			if file == intentPath || strings.HasSuffix(file, "/"+intentPath) || strings.HasSuffix(file, "\\"+intentPath) {
				return true, nil
			}
		}
	}
	return false, nil
}

// IsAnyPathChanged checks if any files under any of the given paths have changed
func (cd *ChangeDetector) IsAnyPathChanged(paths []string) (bool, error) {
	for _, path := range paths {
		if path == "" || path == "./" {
			continue
		}
		changed, err := cd.IsPathChanged(path)
		if err != nil {
			return false, err
		}
		if changed {
			return true, nil
		}
	}
	return false, nil
}

// ValidateOptions validates affected-like option combinations.
func ValidateOptions(options ChangeOptions) error {
	if len(options.Files) > 0 {
		if options.Uncommitted || options.Untracked || options.Base != "" || options.Head != "" {
			return fmt.Errorf("--files conflicts with --uncommitted, --untracked, --base, and --head")
		}
		return nil
	}

	if options.Uncommitted && (options.Untracked || options.Base != "" || options.Head != "") {
		return fmt.Errorf("--uncommitted conflicts with --untracked, --base, and --head")
	}

	if options.Untracked && (options.Uncommitted || options.Base != "" || options.Head != "") {
		return fmt.Errorf("--untracked conflicts with --uncommitted, --base, and --head")
	}

	if options.Head != "" && options.Base == "" {
		return fmt.Errorf("--head requires --base")
	}

	return nil
}
