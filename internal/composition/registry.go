package composition

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"github.com/sourceplane/orun/internal/cachehome"
	"github.com/sourceplane/orun/internal/fslock"
	"github.com/sourceplane/orun/internal/hostos"
	"github.com/sourceplane/orun/internal/model"
	"gopkg.in/yaml.v3"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
)

const (
	compositionKind        = "Composition"
	compositionPackageKind = "CompositionPackage"
	componentSchemaKind    = "ComponentSchema"
	jobTemplateKind        = "JobTemplate"
	executionProfileKind   = "ExecutionProfile"
	stackKind              = "Stack"
	lockAPIVersion         = "sourceplane.io/v1alpha1"
	lockKind               = "CompositionLock"
	legacySourceName       = "legacy-config-dir"
	legacySourceKind       = "legacy-dir"
	lockFilePath           = ".orun/compositions.lock.yaml"
)

// Composition is the resolved internal representation used by planning and validation.
type Composition struct {
	Key               string
	Name              string
	Description       string
	DefaultJobName    string
	DefaultProfile    string
	ExecutionProfiles map[string]model.ExecutionProfile
	ParameterSchema   map[string]interface{}
	Jobs              []model.JobSpec
	JobMap            map[string]*model.JobSpec
	Schema            *jsonschema.Schema
	JobRegistryName   string
	JobRegistryDesc   string
	SourceName        string
	SourceKind        string
	SourceRef         string
	SourcePath        string
	ExportPath        string
	ResolvedDigest    string
}

// Registry holds resolved compositions and the sources they came from.
type Registry struct {
	Types       map[string]*Composition
	ByKey       map[string]*Composition
	Jobs        *model.JobRegistry
	Bindings    map[string]*model.JobBinding
	Sources     []model.ResolvedCompositionSource
	SourceRoots map[string]string
}

type sourcePackage struct {
	declared         model.CompositionSource
	manifest         model.CompositionPackage
	resolvedRoot     string
	resolvedMetadata model.ResolvedCompositionSource
	compositions     map[string]*Composition
	index            int
}

// LoadRegistry resolves declared composition sources from intent and falls back to the legacy config dir when needed.
func LoadRegistry(intent *model.Intent, intentPath, legacyConfigDir string) (*Registry, error) {
	if intent == nil {
		return nil, fmt.Errorf("intent cannot be nil")
	}

	baseDir := filepath.Dir(intentPath)
	if baseDir == "" {
		baseDir = "."
	}

	var legacyRegistry *Registry
	var err error
	if strings.TrimSpace(legacyConfigDir) != "" {
		legacyRegistry, err = LoadFromDir(legacyConfigDir)
		if err != nil {
			return nil, err
		}
	}

	if len(intent.Compositions.Sources) == 0 {
		if legacyRegistry != nil {
			annotateIntentWithRegistry(intent, legacyRegistry)
			return legacyRegistry, nil
		}
		return nil, fmt.Errorf("intent does not declare compositions and no legacy --config-dir fallback was provided")
	}

	packages, err := resolveDeclaredSources(baseDir, intent.Compositions)
	if err != nil {
		return nil, err
	}

	selectedTypes, err := selectDefaultCompositions(packages, intent.Compositions.Resolution)
	if err != nil {
		return nil, err
	}

	registry := newRegistry()
	for _, sourcePackage := range packages {
		registry.Sources = append(registry.Sources, sourcePackage.resolvedMetadata)
		registry.SourceRoots[sourcePackage.declared.Name] = sourcePackage.resolvedRoot
	}

	for typeName, composition := range selectedTypes {
		registry.Types[typeName] = composition
		registry.ByKey[composition.Key] = composition
		registry.Jobs.Jobs = append(registry.Jobs.Jobs, composition.Jobs...)
	}

	if legacyRegistry != nil {
		registry.Sources = append(registry.Sources, legacyRegistry.Sources...)
	}

	if err := annotateIntentWithResolvedCompositions(intent, registry, packages, legacyRegistry); err != nil {
		return nil, err
	}

	return registry, nil
}

// LoadFromDir loads legacy folder-shaped compositions from a config dir.
func LoadFromDir(configDir string) (*Registry, error) {
	isRecursive := strings.Contains(configDir, "*")

	var searchPaths []string
	if isRecursive {
		matches, err := filepath.Glob(configDir)
		if err != nil {
			return nil, fmt.Errorf("failed to evaluate glob pattern %s: %w", configDir, err)
		}
		if len(matches) == 0 {
			return nil, fmt.Errorf("glob pattern %s matched no directories", configDir)
		}
		searchPaths = matches
	} else {
		info, err := os.Stat(configDir)
		if err != nil {
			return nil, fmt.Errorf("failed to access config directory %s: %w", configDir, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("config path is not a directory: %s", configDir)
		}
		searchPaths = []string{configDir}
	}

	registry := newRegistry()

	jobFiles := make(map[string]string)
	schemaFiles := make(map[string]string)
	for _, basePath := range searchPaths {
		if isRecursive {
			err := filepath.Walk(basePath, func(path string, info os.FileInfo, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if info.IsDir() {
					return nil
				}

				filename := info.Name()
				if filename != "job.yaml" && filename != "compositions.yaml" && filename != "schema.yaml" {
					return nil
				}

				typeName := filepath.Base(filepath.Dir(path))
				if filename == "job.yaml" || filename == "compositions.yaml" {
					jobFiles[path] = typeName
				} else {
					schemaFiles[typeName] = path
				}
				return nil
			})
			if err != nil {
				return nil, fmt.Errorf("failed to walk directory %s: %w", basePath, err)
			}
			continue
		}

		entries, err := os.ReadDir(basePath)
		if err != nil {
			return nil, fmt.Errorf("failed to read directory %s: %w", basePath, err)
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}

			typeName := entry.Name()
			typeDir := filepath.Join(basePath, typeName)
			// Prefer compositions.yaml (new filename) but accept job.yaml for backward compat.
			jobPath := filepath.Join(typeDir, "compositions.yaml")
			if _, err := os.Stat(jobPath); err != nil {
				jobPath = filepath.Join(typeDir, "job.yaml")
			}
			if _, err := os.Stat(jobPath); err == nil {
				jobFiles[jobPath] = typeName
			}
			schemaPath := filepath.Join(typeDir, "schema.yaml")
			if _, err := os.Stat(schemaPath); err == nil {
				schemaFiles[typeName] = schemaPath
			}
		}
	}

	if len(jobFiles) == 0 {
		return nil, fmt.Errorf("no compositions.yaml files found in config path: %s", configDir)
	}

	digest, err := hashDirectories(searchPaths)
	if err != nil {
		return nil, fmt.Errorf("failed to hash legacy composition source %s: %w", configDir, err)
	}

	jobPaths := make([]string, 0, len(jobFiles))
	for jobPath := range jobFiles {
		jobPaths = append(jobPaths, jobPath)
	}
	sort.Strings(jobPaths)

	resolvedExports := make([]string, 0, len(jobPaths))
	for _, jobPath := range jobPaths {
		typeName := jobFiles[jobPath]
		schemaPath, exists := schemaFiles[typeName]
		if !exists {
			return nil, fmt.Errorf("missing schema.yaml for job registry type %s (job at %s)", typeName, jobPath)
		}

		jobRegistry, err := loadLegacyJobRegistry(jobPath, typeName)
		if err != nil {
			return nil, err
		}
		schemaObj, err := loadYAMLMap(schemaPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read schema definition for type %s: %w", typeName, err)
		}
		schema, err := compileSchema(typeName, schemaObj)
		if err != nil {
			return nil, fmt.Errorf("failed to compile schema for type %s: %w", typeName, err)
		}

		composition := &Composition{
			Key:             legacyCompositionKey(typeName),
			Name:            typeName,
			DefaultJobName:  jobRegistry.Jobs[0].Name,
			ParameterSchema: schemaObj,
			Jobs:            jobRegistry.Jobs,
			JobMap:          make(map[string]*model.JobSpec),
			Schema:          schema,
			JobRegistryName: jobRegistry.Metadata.Name,
			JobRegistryDesc: jobRegistry.Metadata.Description,
			SourceName:      legacySourceName,
			SourceKind:      legacySourceKind,
			SourcePath:      configDir,
			ResolvedDigest:  digest,
		}

		for i := range composition.Jobs {
			composition.JobMap[composition.Jobs[i].Name] = &composition.Jobs[i]
		}

		registry.Types[typeName] = composition
		registry.ByKey[composition.Key] = composition
		registry.Jobs.Jobs = append(registry.Jobs.Jobs, composition.Jobs...)
		resolvedExports = appendIfMissing(resolvedExports, typeName)
	}

	sort.Strings(resolvedExports)
	registry.Sources = append(registry.Sources, model.ResolvedCompositionSource{
		Name:           legacySourceName,
		Kind:           legacySourceKind,
		Path:           configDir,
		ResolvedDigest: digest,
		Exports:        resolvedExports,
	})

	return registry, nil
}

// ValidateComponentAgainstComposition validates a component against the resolved schema selected for it.
func (reg *Registry) ValidateComponentAgainstComposition(component *model.Component) error {
	composition, err := reg.resolveForComponent(component)
	if err != nil {
		return err
	}
	if composition.Schema == nil {
		return fmt.Errorf("schema not loaded for composition %s", composition.Name)
	}

	validationObj := map[string]interface{}{
		"name":       component.Name,
		"type":       component.Type,
		"parameters": component.Parameters,
		"inputs":     component.Parameters,
		"domain":     component.Domain,
		"labels":     component.Labels,
	}

	if err := composition.Schema.Validate(validationObj); err != nil {
		return fmt.Errorf("component %s failed validation against type %s: %w", component.Name, component.Type, err)
	}

	return nil
}

// ValidateAllComponents validates all normalized components against their resolved schemas.
func (reg *Registry) ValidateAllComponents(normalized *model.NormalizedIntent) error {
	for _, component := range normalized.Components {
		if err := reg.ValidateComponentAgainstComposition(&component); err != nil {
			return err
		}
	}
	return nil
}

// WriteLockFile writes the resolved composition lock next to the intent.
func WriteLockFile(intentPath string, sources []model.ResolvedCompositionSource) error {
	lock := model.CompositionLock{
		APIVersion: lockAPIVersion,
		Kind:       lockKind,
		Sources:    make([]model.CompositionLockSource, 0, len(sources)),
	}

	for _, source := range sources {
		lock.Sources = append(lock.Sources, model.CompositionLockSource{
			Name:           source.Name,
			Kind:           source.Kind,
			Ref:            source.Ref,
			Path:           source.Path,
			ResolvedDigest: source.ResolvedDigest,
			Exports:        append([]string(nil), source.Exports...),
		})
	}

	data, err := yaml.Marshal(lock)
	if err != nil {
		return fmt.Errorf("failed to marshal composition lock: %w", err)
	}

	lockPath := LockFilePath(intentPath)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return fmt.Errorf("failed to create lock directory: %w", err)
	}
	if err := os.WriteFile(lockPath, data, 0o644); err != nil {
		return fmt.Errorf("failed to write composition lock: %w", err)
	}
	return nil
}

// LockFilePath returns the default lock-file path for an intent file.
func LockFilePath(intentPath string) string {
	baseDir := filepath.Dir(intentPath)
	if baseDir == "" {
		baseDir = "."
	}
	return filepath.Join(baseDir, filepath.FromSlash(lockFilePath))
}

func resolveDeclaredSources(baseDir string, config model.CompositionConfig) ([]*sourcePackage, error) {
	if err := validateSourceConfiguration(config); err != nil {
		return nil, err
	}

	packages := make([]*sourcePackage, 0, len(config.Sources))
	for index, source := range config.Sources {
		resolved, err := resolveSourcePackage(baseDir, source, index)
		if err != nil {
			return nil, err
		}
		packages = append(packages, resolved)
	}
	return packages, nil
}

func validateSourceConfiguration(config model.CompositionConfig) error {
	seen := make(map[string]struct{}, len(config.Sources))
	for _, source := range config.Sources {
		if strings.TrimSpace(source.Name) == "" {
			return fmt.Errorf("composition source name is required")
		}
		if _, exists := seen[source.Name]; exists {
			return fmt.Errorf("duplicate composition source name: %s", source.Name)
		}
		seen[source.Name] = struct{}{}

		switch source.Kind {
		case "dir", "archive":
			if strings.TrimSpace(source.Path) == "" {
				return fmt.Errorf("composition source %s kind=%s requires path", source.Name, source.Kind)
			}
		case "oci":
			if strings.TrimSpace(source.Ref) == "" {
				return fmt.Errorf("composition source %s kind=oci requires ref", source.Name)
			}
		default:
			return fmt.Errorf("unsupported composition source kind %q for source %s", source.Kind, source.Name)
		}
	}

	for _, sourceName := range config.Resolution.Precedence {
		if _, exists := seen[sourceName]; !exists {
			return fmt.Errorf("composition resolution precedence references unknown source %s", sourceName)
		}
	}
	for compositionType, sourceName := range config.Resolution.Bindings {
		if _, exists := seen[sourceName]; !exists {
			return fmt.Errorf("composition binding %s references unknown source %s", compositionType, sourceName)
		}
	}

	return nil
}

func selectDefaultCompositions(packages []*sourcePackage, resolution model.CompositionResolution) (map[string]*Composition, error) {
	exportsByType := make(map[string][]*Composition)
	for _, sourcePackage := range packages {
		for compositionType, composition := range sourcePackage.compositions {
			exportsByType[compositionType] = append(exportsByType[compositionType], composition)
		}
	}

	orderedSources, err := resolutionOrder(packages, resolution.Precedence)
	if err != nil {
		return nil, err
	}

	rankBySource := make(map[string]int, len(orderedSources))
	for index, sourcePackage := range orderedSources {
		rankBySource[sourcePackage.declared.Name] = index
	}

	selected := make(map[string]*Composition, len(exportsByType))
	for compositionType, candidates := range exportsByType {
		bindingSource, hasBinding := resolution.Bindings[compositionType]
		if hasBinding {
			chosen := compositionFromSource(candidates, bindingSource)
			if chosen == nil {
				return nil, fmt.Errorf("composition binding %s=%s does not match an exported composition", compositionType, bindingSource)
			}
			selected[compositionType] = chosen
			continue
		}

		if len(candidates) == 1 {
			selected[compositionType] = candidates[0]
			continue
		}

		if len(resolution.Precedence) == 0 {
			sourceNames := make([]string, 0, len(candidates))
			for _, candidate := range candidates {
				sourceNames = append(sourceNames, candidate.SourceName)
			}
			sort.Strings(sourceNames)
			return nil, fmt.Errorf("composition type %s is exported by multiple sources (%s); declare resolution.precedence or a binding", compositionType, strings.Join(sourceNames, ", "))
		}

		sort.SliceStable(candidates, func(i, j int) bool {
			return rankBySource[candidates[i].SourceName] < rankBySource[candidates[j].SourceName]
		})
		selected[compositionType] = candidates[0]
	}

	return selected, nil
}

func resolutionOrder(packages []*sourcePackage, precedence []string) ([]*sourcePackage, error) {
	byName := make(map[string]*sourcePackage, len(packages))
	for _, sourcePackage := range packages {
		byName[sourcePackage.declared.Name] = sourcePackage
	}

	ordered := make([]*sourcePackage, 0, len(packages))
	seen := make(map[string]struct{}, len(packages))
	for _, sourceName := range precedence {
		sourcePackage, exists := byName[sourceName]
		if !exists {
			return nil, fmt.Errorf("composition precedence references unknown source %s", sourceName)
		}
		if _, exists := seen[sourceName]; exists {
			continue
		}
		ordered = append(ordered, sourcePackage)
		seen[sourceName] = struct{}{}
	}

	for _, sourcePackage := range packages {
		if _, exists := seen[sourcePackage.declared.Name]; exists {
			continue
		}
		ordered = append(ordered, sourcePackage)
	}

	return ordered, nil
}

func annotateIntentWithResolvedCompositions(intent *model.Intent, registry *Registry, packages []*sourcePackage, legacyRegistry *Registry) error {
	packagesByName := make(map[string]*sourcePackage, len(packages))
	for _, sourcePackage := range packages {
		packagesByName[sourcePackage.declared.Name] = sourcePackage
	}

	for index := range intent.Components {
		component := &intent.Components[index]
		resolved, err := resolveComponentSelection(component, registry.Types, packagesByName, legacyRegistry)
		if err != nil {
			return err
		}
		component.ResolvedComposition = resolved.Key
		component.ResolvedCompositionSource = resolved.SourceName
		if _, exists := registry.ByKey[resolved.Key]; !exists {
			registry.ByKey[resolved.Key] = resolved
		}
		if _, exists := registry.Types[component.Type]; !exists && resolved.Name == component.Type {
			registry.Types[component.Type] = resolved
		}
	}

	return nil
}

func resolveComponentSelection(component *model.Component, selectedTypes map[string]*Composition, packagesByName map[string]*sourcePackage, legacyRegistry *Registry) (*Composition, error) {
	if component.CompositionRef != nil {
		sourceName := strings.TrimSpace(component.CompositionRef.Source)
		if sourceName == "" {
			return nil, fmt.Errorf("component %s compositionRef.source must reference a declared source", component.Name)
		}
		sourcePackage, exists := packagesByName[sourceName]
		if !exists {
			return nil, fmt.Errorf("component %s compositionRef.source %s is not declared", component.Name, sourceName)
		}

		compositionName := strings.TrimSpace(component.CompositionRef.Name)
		if compositionName == "" {
			compositionName = component.Type
		}
		resolved, exists := sourcePackage.compositions[compositionName]
		if !exists {
			return nil, fmt.Errorf("component %s requested composition %s from source %s, but that export was not found", component.Name, compositionName, sourceName)
		}
		return resolved, nil
	}

	if resolved, exists := selectedTypes[component.Type]; exists {
		return resolved, nil
	}
	if legacyRegistry != nil {
		if resolved, exists := legacyRegistry.Types[component.Type]; exists {
			return resolved, nil
		}
	}

	return nil, fmt.Errorf("component type not found: %s", component.Type)
}

func annotateIntentWithRegistry(intent *model.Intent, registry *Registry) {
	for index := range intent.Components {
		component := &intent.Components[index]
		if resolved, exists := registry.Types[component.Type]; exists {
			component.ResolvedComposition = resolved.Key
			component.ResolvedCompositionSource = resolved.SourceName
		}
	}
}

func (reg *Registry) resolveForComponent(component *model.Component) (*Composition, error) {
	if component.ResolvedComposition != "" {
		if resolved, exists := reg.ByKey[component.ResolvedComposition]; exists {
			return resolved, nil
		}
	}
	if resolved, exists := reg.Types[component.Type]; exists {
		return resolved, nil
	}
	return nil, fmt.Errorf("component type not found: %s", component.Type)
}

func resolveSourcePackage(baseDir string, source model.CompositionSource, index int) (*sourcePackage, error) {
	switch source.Kind {
	case "dir":
		return resolveDirectorySource(baseDir, source, index)
	case "archive":
		return resolveArchiveSource(baseDir, source, index)
	case "oci":
		return resolveOCISource(baseDir, source, index)
	default:
		return nil, fmt.Errorf("unsupported composition source kind %q", source.Kind)
	}
}

func resolveDirectorySource(baseDir string, source model.CompositionSource, index int) (*sourcePackage, error) {
	absPath := resolveRelativePath(baseDir, source.Path)
	info, err := os.Stat(absPath)
	if err != nil {
		return nil, fmt.Errorf("failed to access composition source %s: %w", source.Name, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("composition source %s path is not a directory: %s", source.Name, source.Path)
	}

	digest, err := hashDirectory(absPath)
	if err != nil {
		return nil, fmt.Errorf("failed to hash composition source %s: %w", source.Name, err)
	}
	if source.Digest != "" && source.Digest != digest {
		return nil, fmt.Errorf("composition source %s digest mismatch: expected %s, got %s", source.Name, source.Digest, digest)
	}

	// Loaded in place: the digest validates the source and feeds the lock,
	// and the package is read where it is. Copying it into the cache gave a
	// new full copy per edit and nothing ever removed one
	// (specs/orun-cache-efficiency F5).
	return loadPackageSource(absPath, source, digest, index)
}

func resolveArchiveSource(baseDir string, source model.CompositionSource, index int) (*sourcePackage, error) {
	absPath := resolveRelativePath(baseDir, source.Path)
	info, err := os.Stat(absPath)
	if err != nil {
		return nil, fmt.Errorf("failed to access composition archive %s: %w", source.Name, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("composition source %s archive path is a directory: %s", source.Name, source.Path)
	}

	digest, err := hashFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("failed to hash composition archive %s: %w", source.Name, err)
	}
	if source.Digest != "" && source.Digest != digest {
		return nil, fmt.Errorf("composition source %s digest mismatch: expected %s, got %s", source.Name, source.Digest, digest)
	}

	cacheDir, err := ensureCachedArchive(absPath, digest)
	if err != nil {
		return nil, fmt.Errorf("failed to extract composition archive %s: %w", source.Name, err)
	}
	return loadPackageSource(cacheDir, source, digest, index)
}

func resolveOCISource(baseDir string, source model.CompositionSource, index int) (*sourcePackage, error) {
	remoteRef := normalizeOCIRef(source.Ref)
	if remoteRef == "" {
		return nil, fmt.Errorf("composition source %s ref cannot be empty", source.Name)
	}

	// A source the lockfile pins is taken at its locked digest: from the
	// cache when it holds it, else pulled by digest; the tag is not resolved
	// against the registry on every plan (specs/orun-sync-efficiency F12).
	// An explicit `digest:` on the source that disagrees with the lock keeps
	// the resolving path, where the mismatch is reported.
	if pinned := lockedOCIDigest(baseDir, source); pinned != "" && (source.Digest == "" || source.Digest == pinned) {
		if dir, ok := cachedOCIDir(pinned); ok {
			return loadPackageSource(dir, source, pinned, index)
		}
		if cacheDir, err := ensureCachedOCI(refAtDigest(remoteRef, pinned), pinned); err == nil {
			return loadPackageSource(cacheDir, source, pinned, index)
		}
	}

	resolvedDigest, err := resolveOCIDigest(remoteRef)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve oci composition source %s: %w", source.Name, err)
	}
	if source.Digest != "" && source.Digest != resolvedDigest {
		return nil, fmt.Errorf("composition source %s digest mismatch: expected %s, got %s", source.Name, source.Digest, resolvedDigest)
	}

	cacheDir, err := ensureCachedOCI(remoteRef, resolvedDigest)
	if err != nil {
		return nil, fmt.Errorf("failed to pull oci composition source %s: %w", source.Name, err)
	}
	return loadPackageSource(cacheDir, source, resolvedDigest, index)
}

func loadPackageSource(rootDir string, source model.CompositionSource, digest string, index int) (*sourcePackage, error) {
	manifest, err := loadManifestFromRoot(rootDir, source.Name)
	if err != nil {
		return nil, err
	}
	if err := validatePackageManifest(source.Name, *manifest); err != nil {
		return nil, err
	}

	resolved := &sourcePackage{
		declared:     source,
		manifest:     *manifest,
		resolvedRoot: rootDir,
		compositions: make(map[string]*Composition),
		resolvedMetadata: model.ResolvedCompositionSource{
			Name:           source.Name,
			Kind:           source.Kind,
			Path:           source.Path,
			Ref:            source.Ref,
			ResolvedDigest: digest,
			Exports:        make([]string, 0, len(manifest.Spec.Exports)),
		},
		index: index,
	}

	for _, export := range manifest.Spec.Exports {
		composition, err := loadExportedComposition(rootDir, source, *manifest, export, digest)
		if err != nil {
			return nil, err
		}
		resolved.compositions[export.Composition] = composition
		resolved.resolvedMetadata.Exports = append(resolved.resolvedMetadata.Exports, export.Composition)
	}

	sort.Strings(resolved.resolvedMetadata.Exports)
	return resolved, nil
}

// loadManifestFromRoot reads stack.yaml (preferred) or orun.yaml from rootDir,
// converting a Stack manifest to the internal CompositionPackage representation.
func loadManifestFromRoot(rootDir, sourceName string) (*model.CompositionPackage, error) {
	if data, err := os.ReadFile(filepath.Join(rootDir, "stack.yaml")); err == nil {
		pkg, convErr := stackYAMLToCompositionPackage(data, rootDir)
		if convErr != nil {
			return nil, fmt.Errorf("failed to parse stack.yaml for source %s: %w", sourceName, convErr)
		}
		return pkg, nil
	}
	data, err := os.ReadFile(filepath.Join(rootDir, "orun.yaml"))
	if err != nil {
		return nil, fmt.Errorf("failed to read package manifest for source %s: %w", sourceName, err)
	}
	var manifest model.CompositionPackage
	if err := yaml.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("failed to parse package manifest for source %s: %w", sourceName, err)
	}
	return &manifest, nil
}

func validatePackageManifest(sourceName string, manifest model.CompositionPackage) error {
	if manifest.Kind != compositionPackageKind {
		return fmt.Errorf("composition source %s manifest must have kind %s", sourceName, compositionPackageKind)
	}
	if strings.TrimSpace(manifest.Metadata.Name) == "" {
		return fmt.Errorf("composition source %s manifest must set metadata.name", sourceName)
	}
	if len(manifest.Spec.Exports) == 0 {
		return fmt.Errorf("composition source %s must export at least one composition", sourceName)
	}

	seen := make(map[string]struct{}, len(manifest.Spec.Exports))
	for _, export := range manifest.Spec.Exports {
		if strings.TrimSpace(export.Composition) == "" {
			return fmt.Errorf("composition source %s contains an export without a composition name", sourceName)
		}
		if strings.TrimSpace(export.Path) == "" {
			return fmt.Errorf("composition source %s export %s is missing a path", sourceName, export.Composition)
		}
		if _, exists := seen[export.Composition]; exists {
			return fmt.Errorf("composition source %s exports duplicate composition %s", sourceName, export.Composition)
		}
		seen[export.Composition] = struct{}{}
	}

	return nil
}

func loadExportedComposition(rootDir string, source model.CompositionSource, manifest model.CompositionPackage, export model.CompositionExport, digest string) (*Composition, error) {
	compositionPath := filepath.Join(rootDir, filepath.FromSlash(export.Path))
	data, err := os.ReadFile(compositionPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read composition %s from source %s: %w", export.Composition, source.Name, err)
	}

	var document model.CompositionDocument
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, fmt.Errorf("failed to parse composition %s from source %s: %w", export.Composition, source.Name, err)
	}
	if err := validateCompositionDocument(source.Name, export.Composition, document); err != nil {
		return nil, err
	}

	compositionDir := filepath.Dir(compositionPath)

	parameterSchema := document.Spec.ParameterSchema
	if parameterSchema == nil && document.Spec.SchemaRef != nil {
		loaded, err := loadComponentSchemaFromDir(compositionDir, document.Spec.SchemaRef.Name)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve schemaRef %s for composition %s: %w", document.Spec.SchemaRef.Name, export.Composition, err)
		}
		parameterSchema = loaded
	}

	jobs, err := resolveCompositionJobs(compositionDir, document.Spec.Jobs)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve jobs for composition %s from source %s: %w", export.Composition, source.Name, err)
	}

	profiles := document.Spec.ExecutionProfiles
	if profiles == nil && len(document.Spec.Profiles) > 0 {
		profiles, err = resolveCompositionProfiles(compositionDir, document.Spec.Profiles)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve profiles for composition %s from source %s: %w", export.Composition, source.Name, err)
		}
	}

	schema, err := compileSchema(document.Spec.Type, parameterSchema)
	if err != nil {
		return nil, fmt.Errorf("failed to compile input schema for composition %s from source %s: %w", export.Composition, source.Name, err)
	}

	composition := &Composition{
		Key:               compositionKey(source.Name, export.Composition),
		Name:              export.Composition,
		Description:       document.Spec.Description,
		DefaultJobName:    document.Spec.DefaultJob,
		DefaultProfile:    document.Spec.DefaultProfile,
		ExecutionProfiles: profiles,
		ParameterSchema:   parameterSchema,
		Jobs:              jobs,
		JobMap:            make(map[string]*model.JobSpec),
		Schema:            schema,
		JobRegistryName:   manifest.Metadata.Name,
		JobRegistryDesc:   manifest.Metadata.Description,
		SourceName:        source.Name,
		SourceKind:        source.Kind,
		SourceRef:         source.Ref,
		SourcePath:        source.Path,
		ExportPath:        export.Path,
		ResolvedDigest:    digest,
	}

	for i := range composition.Jobs {
		composition.JobMap[composition.Jobs[i].Name] = &composition.Jobs[i]
	}

	return composition, nil
}

func resolveCompositionJobs(compositionDir string, entries []model.CompositionJobEntry) ([]model.JobSpec, error) {
	jobs := make([]model.JobSpec, 0, len(entries))
	for _, entry := range entries {
		if entry.TemplateRef != nil {
			jobSpec, err := loadJobTemplateFromDir(compositionDir, entry.TemplateRef.Name, entry.Name)
			if err != nil {
				return nil, err
			}
			jobs = append(jobs, *jobSpec)
		} else {
			jobs = append(jobs, entry.ToJobSpec())
		}
	}
	return jobs, nil
}

func resolveCompositionProfiles(compositionDir string, entries []model.CompositionProfileEntry) (map[string]model.ExecutionProfile, error) {
	profiles := make(map[string]model.ExecutionProfile, len(entries))
	for _, entry := range entries {
		if entry.ProfileRef != nil {
			profile, err := loadExecutionProfileFromDir(compositionDir, entry.ProfileRef.Name)
			if err != nil {
				return nil, err
			}
			profiles[entry.Name] = *profile
		}
	}
	return profiles, nil
}

func loadComponentSchemaFromDir(compositionDir, name string) (map[string]interface{}, error) {
	candidates := []string{
		filepath.Join(compositionDir, "schema.yaml"),
		filepath.Join(compositionDir, name+".yaml"),
	}
	for _, path := range candidates {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var doc model.ComponentSchemaDocument
		if err := yaml.Unmarshal(data, &doc); err != nil {
			continue
		}
		if doc.Kind == componentSchemaKind && (doc.Metadata.Name == name || name == "") {
			return doc.Spec.Schema, nil
		}
	}
	return nil, fmt.Errorf("ComponentSchema %q not found in %s", name, compositionDir)
}

func loadJobTemplateFromDir(compositionDir, name, jobName string) (*model.JobSpec, error) {
	candidates := []string{
		filepath.Join(compositionDir, "jobs", name+".yaml"),
		filepath.Join(compositionDir, name+".yaml"),
	}
	for _, path := range candidates {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var doc model.JobTemplateDocument
		if err := yaml.Unmarshal(data, &doc); err != nil {
			continue
		}
		if doc.Kind == jobTemplateKind && doc.Metadata.Name == name {
			return &model.JobSpec{
				Name:         jobName,
				Description:  doc.Spec.Description,
				RunsOn:       doc.Spec.RunsOn,
				Timeout:      doc.Spec.Timeout,
				Retries:      doc.Spec.Retries,
				Resources:    doc.Spec.Resources,
				Steps:        doc.Spec.Steps,
				Inputs:       doc.Spec.Inputs,
				Labels:       doc.Spec.Labels,
				Capabilities: doc.Spec.Capabilities,
			}, nil
		}
	}
	return nil, fmt.Errorf("JobTemplate %q not found in %s", name, compositionDir)
}

func loadExecutionProfileFromDir(compositionDir, name string) (*model.ExecutionProfile, error) {
	candidates := []string{
		filepath.Join(compositionDir, "profiles", name+".yaml"),
		filepath.Join(compositionDir, name+".yaml"),
	}
	for _, path := range candidates {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var doc model.ExecutionProfileDocument
		if err := yaml.Unmarshal(data, &doc); err != nil {
			continue
		}
		if doc.Kind == executionProfileKind && doc.Metadata.Name == name {
			return &model.ExecutionProfile{
				Description:    doc.Spec.Description,
				Policies:       doc.Spec.Policies,
				Jobs:           doc.Spec.Jobs,
				SecretBindings: doc.Spec.SecretBindings,
				Materialize:    doc.Spec.Materialize,
			}, nil
		}
	}
	return nil, fmt.Errorf("ExecutionProfile %q not found in %s", name, compositionDir)
}

func validateCompositionDocument(sourceName, exportName string, document model.CompositionDocument) error {
	if document.Kind != compositionKind {
		return fmt.Errorf("composition source %s export %s must have kind %s", sourceName, exportName, compositionKind)
	}
	if strings.TrimSpace(document.Metadata.Name) == "" {
		return fmt.Errorf("composition source %s export %s must set metadata.name", sourceName, exportName)
	}
	if document.Metadata.Name != exportName {
		return fmt.Errorf("composition source %s export %s metadata.name must match the export name", sourceName, exportName)
	}
	if strings.TrimSpace(document.Spec.Type) == "" {
		return fmt.Errorf("composition source %s export %s must set spec.type", sourceName, exportName)
	}
	if document.Spec.Type != document.Metadata.Name {
		return fmt.Errorf("composition source %s export %s must keep spec.type equal to metadata.name", sourceName, exportName)
	}
	if len(document.Spec.ParameterSchema) == 0 && document.Spec.SchemaRef == nil {
		return fmt.Errorf("composition source %s export %s must define spec.parameterSchema or spec.schemaRef", sourceName, exportName)
	}
	if len(document.Spec.Jobs) == 0 {
		return fmt.Errorf("composition source %s export %s must define at least one job", sourceName, exportName)
	}
	if strings.TrimSpace(document.Spec.DefaultJob) == "" {
		return fmt.Errorf("composition source %s export %s must define spec.defaultJob", sourceName, exportName)
	}

	jobNameSeen := make(map[string]struct{}, len(document.Spec.Jobs))
	jobStepIDs := make(map[string]map[string]struct{}, len(document.Spec.Jobs))
	defaultJobExists := false
	for _, job := range document.Spec.Jobs {
		if job.Name == document.Spec.DefaultJob {
			defaultJobExists = true
		}
		if _, exists := jobNameSeen[job.Name]; exists {
			return fmt.Errorf("composition %s has duplicate job name %q", exportName, job.Name)
		}
		jobNameSeen[job.Name] = struct{}{}

		if job.TemplateRef != nil {
			continue
		}

		stepIDs := make(map[string]struct{}, len(job.Steps))
		for _, step := range job.Steps {
			sid := stepID(step)
			if _, exists := stepIDs[sid]; exists {
				return fmt.Errorf("composition %s job %q has duplicate step id %q", exportName, job.Name, sid)
			}
			stepIDs[sid] = struct{}{}
		}
		jobStepIDs[job.Name] = stepIDs
	}
	if !defaultJobExists {
		return fmt.Errorf("composition source %s export %s defaultJob %s is not present in spec.jobs", sourceName, exportName, document.Spec.DefaultJob)
	}

	if len(document.Spec.Profiles) == 0 {
		if err := validateExecutionProfiles(exportName, document.Spec, jobNameSeen, jobStepIDs); err != nil {
			return err
		}
	}

	return nil
}

func stepID(step model.Step) string {
	if step.ID != "" {
		return step.ID
	}
	return step.Name
}

func validateExecutionProfiles(compositionName string, spec model.CompositionDocumentSpec, jobNames map[string]struct{}, jobStepIDs map[string]map[string]struct{}) error {
	if len(spec.ExecutionProfiles) == 0 {
		return nil
	}

	if strings.TrimSpace(spec.DefaultProfile) == "" {
		return fmt.Errorf("composition %s defines executionProfiles but spec.defaultProfile is empty", compositionName)
	}
	if _, exists := spec.ExecutionProfiles[spec.DefaultProfile]; !exists {
		return fmt.Errorf("composition %s defaultProfile %q does not exist in spec.executionProfiles", compositionName, spec.DefaultProfile)
	}

	for profileName, profile := range spec.ExecutionProfiles {
		if len(profile.Jobs) == 0 {
			return fmt.Errorf("composition %s profile %q must select at least one job", compositionName, profileName)
		}
		for jobName, jobSpec := range profile.Jobs {
			if _, exists := jobNames[jobName]; !exists {
				return fmt.Errorf("composition %s profile %q references unknown job %q", compositionName, profileName, jobName)
			}
			if len(jobSpec.StepsEnabled) == 0 && len(jobSpec.IncludeCapabilities) == 0 {
				return fmt.Errorf("composition %s profile %q job %q must specify stepsEnabled or includeCapabilities", compositionName, profileName, jobName)
			}
			if len(jobSpec.StepsEnabled) > 0 {
				stepSeen := make(map[string]struct{}, len(jobSpec.StepsEnabled))
				validSteps := jobStepIDs[jobName]
				for _, sid := range jobSpec.StepsEnabled {
					if validSteps != nil {
						if _, exists := validSteps[sid]; !exists {
							return fmt.Errorf("composition %s profile %q job %q enables unknown step %q", compositionName, profileName, jobName, sid)
						}
					}
					if _, exists := stepSeen[sid]; exists {
						return fmt.Errorf("composition %s profile %q job %q has duplicate stepsEnabled %q", compositionName, profileName, jobName, sid)
					}
					stepSeen[sid] = struct{}{}
				}
			}
		}
	}

	return nil
}

func compileSchema(typeName string, schemaObj map[string]interface{}) (*jsonschema.Schema, error) {
	jsonData, err := json.Marshal(schemaObj)
	if err != nil {
		return nil, err
	}

	schemaURI := fmt.Sprintf("profiles://%s/schema.json", typeName)
	compiler := jsonschema.NewCompiler()
	compiler.LoadURL = func(url string) (io.ReadCloser, error) {
		if url == schemaURI {
			return io.NopCloser(bytes.NewReader(jsonData)), nil
		}
		return nil, fmt.Errorf("external schema reference not supported: %s", url)
	}

	return compiler.Compile(schemaURI)
}

func loadYAMLMap(path string) (map[string]interface{}, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var result map[string]interface{}
	if err := yaml.Unmarshal(data, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func loadLegacyJobRegistry(path, typeName string) (*model.JobRegistry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read job definition for type %s: %w", typeName, err)
	}

	var registry model.JobRegistry
	if err := yaml.Unmarshal(data, &registry); err != nil {
		return nil, fmt.Errorf("failed to parse job registry definition for type %s: %w", typeName, err)
	}
	if len(registry.Jobs) == 0 {
		return nil, fmt.Errorf("no jobs defined in job registry for type %s", typeName)
	}
	return &registry, nil
}

func compositionFromSource(candidates []*Composition, sourceName string) *Composition {
	for _, candidate := range candidates {
		if candidate.SourceName == sourceName {
			return candidate
		}
	}
	return nil
}

func compositionKey(sourceName, compositionName string) string {
	return sourceName + ":" + compositionName
}

func legacyCompositionKey(compositionName string) string {
	return compositionKey(legacySourceName, compositionName)
}

func newRegistry() *Registry {
	return &Registry{
		Types: make(map[string]*Composition),
		ByKey: make(map[string]*Composition),
		Jobs: &model.JobRegistry{
			APIVersion: "sourceplane.io/v1",
			Kind:       "JobRegistry",
			Jobs:       []model.JobSpec{},
		},
		Bindings:    make(map[string]*model.JobBinding),
		Sources:     make([]model.ResolvedCompositionSource, 0),
		SourceRoots: make(map[string]string),
	}
}

func appendIfMissing(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func resolveRelativePath(baseDir, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Clean(filepath.Join(baseDir, path))
}

func cacheRoot() (string, error) {
	root := cachehome.Compositions()
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	return root, nil
}

// cachedEntryHit reports whether the cache directory holds a package: either
// manifest filename marks it.
func cachedEntryHit(cacheDir string) bool {
	if _, err := os.Stat(filepath.Join(cacheDir, "stack.yaml")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "orun.yaml")); err == nil {
		return true
	}
	return false
}

// compositionFillLockWait bounds the wait for another process's fill of the
// same entry: a pull or an extraction, not a download of an action.
var compositionFillLockWait = 10 * time.Minute

// fillCacheEntry returns the cache directory for a digest, filling it
// through fill when it holds no package. The fill is held under a lock every
// orun process respects, built beside the entry and renamed into place, and
// never replaces an entry that passes the hit test: before CE5 two processes
// resolving the same new digest each deleted the other's live entry
// (specs/orun-cache-efficiency F5). A hit, found or just filled, is stamped
// as used for `orun cache`.
func fillCacheEntry(root, cacheDir string, fill func(tempDir string) error) (string, error) {
	if cachedEntryHit(cacheDir) {
		cachehome.Touch(cacheDir)
		return cacheDir, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), compositionFillLockWait)
	defer cancel()
	lock, err := fslock.Acquire(ctx, cacheDir+".lock")
	if err != nil {
		return "", fmt.Errorf("wait for the composition cache lock %s: %w", cacheDir+".lock", err)
	}
	defer lock.Release()
	if cachedEntryHit(cacheDir) { // filled while this process waited
		cachehome.Touch(cacheDir)
		return cacheDir, nil
	}

	tempDir, err := os.MkdirTemp(root, filepath.Base(cacheDir)+"-tmp-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tempDir)
	if err := fill(tempDir); err != nil {
		return "", err
	}
	// Only a leftover that failed the hit test is removed here: a passing
	// entry returned above, under the lock.
	if err := os.RemoveAll(cacheDir); err != nil {
		return "", err
	}
	if err := hostos.Rename(tempDir, cacheDir); err != nil {
		return "", err
	}
	cachehome.Touch(cacheDir)
	return cacheDir, nil
}

func ensureCachedArchive(archivePath, digest string) (string, error) {
	root, err := cacheRoot()
	if err != nil {
		return "", err
	}
	cacheDir := filepath.Join(root, strings.TrimPrefix(digest, "sha256:"))
	return fillCacheEntry(root, cacheDir, func(tempDir string) error {
		return extractTarGz(archivePath, tempDir)
	})
}

// lockedOCIDigest is the digest the lockfile beside the intent recorded for
// this source (same name, kind and ref), "" when there is no lock or no
// matching entry.
func lockedOCIDigest(baseDir string, source model.CompositionSource) string {
	if strings.TrimSpace(baseDir) == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(baseDir, filepath.FromSlash(lockFilePath)))
	if err != nil {
		return ""
	}
	var lock model.CompositionLock
	if yaml.Unmarshal(data, &lock) != nil {
		return ""
	}
	for _, entry := range lock.Sources {
		if entry.Name == source.Name && entry.Kind == "oci" && normalizeOCIRef(entry.Ref) == normalizeOCIRef(source.Ref) {
			if d := strings.TrimSpace(entry.ResolvedDigest); strings.HasPrefix(d, "sha256:") {
				return d
			}
		}
	}
	return ""
}

// refAtDigest is the reference pinned to a digest: repo@sha256:…, whatever
// tag or digest the reference carried.
func refAtDigest(remoteRef, digest string) string {
	return stripRefTagOrDigest(remoteRef) + "@" + digest
}

// cachedOCIDir is the cache directory holding a pulled composition at this
// digest, when it holds one (either manifest filename marks the hit).
func cachedOCIDir(digest string) (string, bool) {
	root, err := cacheRoot()
	if err != nil {
		return "", false
	}
	cacheDir := filepath.Join(root, strings.TrimPrefix(digest, "sha256:"))
	if cachedEntryHit(cacheDir) {
		cachehome.Touch(cacheDir)
		return cacheDir, true
	}
	return cacheDir, false
}

func ensureCachedOCI(remoteRef, digest string) (string, error) {
	root, err := cacheRoot()
	if err != nil {
		return "", err
	}
	cacheDir := filepath.Join(root, strings.TrimPrefix(digest, "sha256:"))
	return fillCacheEntry(root, cacheDir, func(tempDir string) error {
		if err := fetchAndExtractOCICompositionsLayer(remoteRef, tempDir); err != nil {
			return fmt.Errorf("failed to pull OCI compositions layer: %w", err)
		}
		return nil
	})
}

// newOCIRepository creates a remote.Repository for the given ref. It reads
// credentials from the Docker config file only (plaintext auths), avoiding
// native credential helpers (e.g. osxkeychain) that trigger OS permission
// dialogs. Anonymous token auth is used when no file-based credentials exist.
func newOCIRepository(repoRef string) (*remote.Repository, error) {
	repo, err := remote.NewRepository(repoRef)
	if err != nil {
		return nil, fmt.Errorf("invalid OCI ref %q: %w", repoRef, err)
	}
	repo.Client = &auth.Client{
		Client:     &http.Client{},
		Cache:      auth.NewCache(),
		Credential: fileCredentialFunc(),
	}
	return repo, nil
}

// fileCredentialFunc returns a CredentialFunc that reads credentials from the
// Docker config file without invoking native credential helpers.
func fileCredentialFunc() func(context.Context, string) (auth.Credential, error) {
	return func(ctx context.Context, hostport string) (auth.Credential, error) {
		configPath, err := dockerConfigPath()
		if err != nil {
			return auth.EmptyCredential, nil
		}
		store, err := credentials.NewFileStore(configPath)
		if err != nil {
			return auth.EmptyCredential, nil
		}
		return store.Get(ctx, hostport)
	}
}

// dockerConfigPath returns the Docker config.json path.
func dockerConfigPath() (string, error) {
	if dir := os.Getenv("DOCKER_CONFIG"); dir != "" {
		return filepath.Join(dir, "config.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".docker", "config.json"), nil
}

// fetchAndExtractOCICompositionsLayer fetches the compositions layer from an OCI artifact
// using the oras-go library (no external oras CLI required) and extracts it into destDir.
// It prefers compositionsLayerMediaType, falls back to compositionPackageLayerType.
func fetchAndExtractOCICompositionsLayer(remoteRef, destDir string) error {
	repoRef := stripRefTagOrDigest(remoteRef)
	ref := normalizeOCIRef(remoteRef)

	ctx := context.Background()
	repo, err := newOCIRepository(repoRef)
	if err != nil {
		return err
	}

	// Fetch manifest to pick the compositions layer.
	_, manifestReader, err := repo.FetchReference(ctx, ref)
	if err != nil {
		return fmt.Errorf("failed to fetch manifest for %s: %w", remoteRef, err)
	}
	manifestData, err := io.ReadAll(manifestReader)
	if err != nil {
		return fmt.Errorf("failed to read manifest for %s: %w", remoteRef, err)
	}

	layerDigest, err := pickCompositionsLayerDigest(manifestData)
	if err != nil {
		return err
	}

	// Fetch the layer blob.
	_, blobReader, err := repo.Blobs().FetchReference(ctx, layerDigest)
	if err != nil {
		return fmt.Errorf("failed to fetch OCI blob %s: %w", layerDigest, err)
	}
	defer blobReader.Close()

	return extractTarGzReader(blobReader, destDir)
}

// pickCompositionsLayerDigest parses a raw OCI manifest JSON and returns the digest of
// the best layer: compositionsLayerMediaType first, then compositionPackageLayerType,
// then the first layer of any media type.
func pickCompositionsLayerDigest(manifestJSON []byte) (string, error) {
	var doc struct {
		Layers []struct {
			Digest    string `json:"digest"`
			MediaType string `json:"mediaType"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(manifestJSON, &doc); err != nil {
		return "", fmt.Errorf("failed to parse manifest JSON: %w", err)
	}
	layers := doc.Layers
	if len(layers) == 0 {
		return "", fmt.Errorf("OCI manifest has no layers")
	}
	for _, l := range layers {
		if l.MediaType == compositionsLayerMediaType {
			return l.Digest, nil
		}
	}
	for _, l := range layers {
		if l.MediaType == compositionPackageLayerType {
			return l.Digest, nil
		}
	}
	return layers[0].Digest, nil
}

// stripRefTagOrDigest removes the :tag or @digest suffix from an OCI ref,
// returning just the registry+repo portion.
func stripRefTagOrDigest(ref string) string {
	ref = strings.TrimPrefix(ref, "oci://")
	if idx := strings.LastIndex(ref, "@"); idx != -1 {
		return ref[:idx]
	}
	if idx := strings.LastIndex(ref, ":"); idx != -1 {
		// Ensure there's a / after the colon position to distinguish tag from port.
		if strings.ContainsRune(ref[idx:], '/') {
			return ref
		}
		return ref[:idx]
	}
	return ref
}

// extractTarGzReader reads a tar+gzip stream and extracts all regular files into destDir.
func extractTarGzReader(r io.Reader, destDir string) error {
	gr, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("failed to create gzip reader: %w", err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("tar read error: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		target := filepath.Join(destDir, filepath.FromSlash(hdr.Name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, hdr.FileInfo().Mode())
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, tr); err != nil {
			f.Close()
			return err
		}
		f.Close()
	}
	return nil
}

// resolveOCIDigest fetches the manifest for remoteRef and returns its digest.
func resolveOCIDigest(remoteRef string) (string, error) {
	ctx := context.Background()
	ref := normalizeOCIRef(remoteRef)

	repoRef := stripRefTagOrDigest(ref)
	repo, err := newOCIRepository(repoRef)
	if err != nil {
		return "", err
	}

	// Registries throw transient 5xx/timeouts; a single-shot resolve took
	// down a whole apply (and poisoned its retry) over a GHCR 503 that
	// cleared seconds later. Three attempts with backoff; non-transient
	// errors (404, auth) fail on the first try.
	var desc ocispec.Descriptor
	for attempt := 1; ; attempt++ {
		desc, err = repo.Resolve(ctx, ref)
		if err == nil {
			break
		}
		msg := err.Error()
		transient := strings.Contains(msg, "503") || strings.Contains(msg, "502") ||
			strings.Contains(msg, "500") || strings.Contains(msg, "timeout") ||
			strings.Contains(msg, "connection reset") || strings.Contains(msg, "EOF")
		if !transient || attempt >= 3 {
			return "", fmt.Errorf("failed to resolve OCI ref %s: %w", remoteRef, err)
		}
		time.Sleep(time.Duration(attempt*3) * time.Second)
	}
	return desc.Digest.String(), nil
}
