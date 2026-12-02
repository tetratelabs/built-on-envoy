// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

// Package extensions defines types for managing extension manifests.
package extensions

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/mod/semver"
	"gopkg.in/yaml.v3"

	"github.com/tetratelabs/built-on-envoy/cli/internal/xdg"
	rootext "github.com/tetratelabs/built-on-envoy/extensions"
)

type (
	// Manifest represents the metadata of an Envoy extension.
	Manifest struct {
		Name    string `yaml:"name" json:"name"`
		Version string `yaml:"version,omitempty" json:"version,omitempty"`
		// Parent references a parent extension whose version will be used.
		// When set, the version field can be omitted.
		Parent string `yaml:"parent,omitempty" json:"parent,omitempty"`
		// ExtensionSet indicates this manifest defines a set of extensions.
		ExtensionSet    bool         `yaml:"extensionSet,omitempty" json:"extensionSet,omitempty"`
		Categories      []string     `yaml:"categories" json:"categories"`
		Author          string       `yaml:"author" json:"author"`
		Featured        bool         `yaml:"featured" json:"featured,omitempty"`
		Description     string       `yaml:"description" json:"description"`
		LongDescription string       `yaml:"longDescription" json:"longDescription"`
		Type            Type         `yaml:"type" json:"type"`
		FilterTypes     []FilterType `yaml:"filterType,omitempty" json:"filterType,omitempty"`
		Tags            []string     `yaml:"tags" json:"tags"`
		License         string       `yaml:"license" json:"license"`
		Examples        []Example    `yaml:"examples" json:"examples"`
		MinEnvoyVersion string       `yaml:"minEnvoyVersion,omitempty" json:"minEnvoyVersion,omitempty"`
		MaxEnvoyVersion string       `yaml:"maxEnvoyVersion,omitempty" json:"maxEnvoyVersion,omitempty"`

		// ComposerVersion specifies the compatible Composer dynamic module version
		// for Composer go plugins.
		ComposerVersion   string             `yaml:"composerVersion,omitempty" json:"composerVersion,omitempty"`
		Lua               *Lua               `yaml:"lua,omitempty" json:"lua,omitempty"`
		ExtProc           *ExtProc           `yaml:"extProc,omitempty" json:"extProc,omitempty"`
		NativeHTTPFilters *NativeHTTPFilters `yaml:"nativeHttpFilters,omitempty" json:"nativeHttpFilters,omitempty"`

		// Path to the manifest file in the local filesystem.
		Path string `yaml:"-" json:"-"`
		// Remote indicates whether this manifest is from a remote extension.
		// This is set by the extension Downloader when fetching remote manifests.
		Remote bool `yaml:"-" json:"-"`
		// RemoteRef is the initial reference (e.g. "name:version") the extension
		// was fetched with.
		RemoteRef string `yaml:"-" json:"-"`
		// SourceRegistry is the OCI registry the extension was fetched from.
		// Set by the Downloader for remote extensions.
		SourceRegistry string `yaml:"-" json:"-"`
		// SourceTag is the resolved version tag the extension was fetched with.
		// Set by the Downloader for remote extensions.
		SourceTag string `yaml:"-" json:"-"`
		// CShared indicates the extension was built as an independent c-shared library
		// (via the main/ directory) rather than as a Go plugin (via standalone/).
		// Set by BuildExtensionFromPath when the extension has a main/ directory.
		CShared bool `yaml:"-" json:"-"`
		// Debug indicates the extension was built for debugging (no optimizations, full debug info).
		// Debug builds are stored in a separate cache slot so they are never picked up by regular runs.
		Debug bool `yaml:"-" json:"-"`
	}

	// Example represents an example usage of an extension.
	Example struct {
		Title           string                  `yaml:"title" json:"title"`
		Description     string                  `yaml:"description" json:"description"`
		Code            string                  `yaml:"code,omitempty" json:"code,omitempty"`
		Config          *map[string]any         `yaml:"config,omitempty" json:"config,omitempty"`
		PreStart        []ExampleCommand        `yaml:"preStart,omitempty" json:"preStart,omitempty"`
		Commands        []ExampleCommand        `yaml:"commands,omitempty" json:"commands,omitempty"`
		Comparison      []ExampleComparisonRule `yaml:"comparison,omitempty" json:"comparison,omitempty"`
		VolatileHeaders []string                `yaml:"volatileHeaders,omitempty" json:"volatileHeaders,omitempty"`
		ElideOutput     bool                    `yaml:"elideOutput,omitempty" json:"elideOutput,omitempty"`
	}

	// ExampleCommand stores argument boundaries for execution and transcript rendering.
	ExampleCommand struct {
		Comment      string        `yaml:"comment,omitempty" json:"comment,omitempty"`
		Argv         []string      `yaml:"argv" json:"argv"`
		ExpectedExit int           `yaml:"expectedExit,omitempty" json:"expectedExit,omitempty"`
		Retry        *ExampleRetry `yaml:"retry,omitempty" json:"retry,omitempty"`
	}

	// ExampleRetry bounds capture retries without concealing command failures.
	ExampleRetry struct {
		HTTPStatus  int `yaml:"httpStatus" json:"httpStatus"`
		MaxAttempts int `yaml:"maxAttempts" json:"maxAttempts"`
	}

	// ExampleComparisonRule scopes volatile values without suppressing format changes.
	ExampleComparisonRule struct {
		Type    string `yaml:"type" json:"type"`
		Pattern string `yaml:"pattern" json:"pattern"`
	}

	// Type represents the type of an Envoy extension.
	Type string

	// FilterType represents which Envoy filter chain an extension plugs into (i.e. HTTP, network, UDP listener).
	FilterType string

	// Lua configuration for manifests that define Lua extensions
	Lua struct {
		Inline string `yaml:"inline,omitempty" json:"inline,omitempty"`
		Path   string `yaml:"path,omitempty" json:"path,omitempty"`
	}

	// ExtProc configuration for manifests that define ext_proc extensions.
	ExtProc struct {
		// GRPCPort is the port the ext_proc gRPC server listens on. Defaults to 50051.
		GRPCPort int `yaml:"grpcPort,omitempty" json:"grpcPort,omitempty"`
		// FailureModeAllow configures whether Envoy allows requests through on ext_proc failure.
		FailureModeAllow bool `yaml:"failureModeAllow,omitempty" json:"failureModeAllow,omitempty"`
		// MessageTimeout is the per-message timeout (e.g. "200ms").
		MessageTimeout string `yaml:"messageTimeout,omitempty" json:"messageTimeout,omitempty"`
		// ProcessingMode controls which phases are sent to the processor.
		ProcessingMode *ExtProcProcessingMode `yaml:"processingMode,omitempty" json:"processingMode,omitempty"`
	}

	// ExtProcProcessingMode controls which HTTP phases are forwarded to the ext_proc server.
	ExtProcProcessingMode struct {
		RequestHeaderMode  string `yaml:"requestHeaderMode,omitempty" json:"requestHeaderMode,omitempty"`
		ResponseHeaderMode string `yaml:"responseHeaderMode,omitempty" json:"responseHeaderMode,omitempty"`
		RequestBodyMode    string `yaml:"requestBodyMode,omitempty" json:"requestBodyMode,omitempty"`
		ResponseBodyMode   string `yaml:"responseBodyMode,omitempty" json:"responseBodyMode,omitempty"`
	}

	// NativeHTTPFilters declares native Envoy HTTP filters that BOE must emit
	// in the HCM filter chain together with this extension's generated HTTP filter.
	NativeHTTPFilters struct {
		// Before lists native Envoy HTTP filters to emit before this extension's
		// generated HTTP filter, in the order listed. Each entry is the YAML form
		// of an `envoy.config.core.v3.TypedExtensionConfig`-shaped HTTP filter:
		// a name and a typed_config carrying an Envoy proto identified by `@type`.
		Before []map[string]any `yaml:"before,omitempty" json:"before,omitempty"`
		// After lists native Envoy HTTP filters to emit after this extension's
		// generated HTTP filter, in the order listed. Same format as Before.
		After []map[string]any `yaml:"after,omitempty" json:"after,omitempty"`
	}

	// ManifestIndexEntry represents manifest entry in the manifest index JSON that is used
	// as the source of truth of manifests and served in the public site.
	ManifestIndexEntry struct {
		*Manifest  `yaml:",inline" json:",inline"`
		SourcePath string `yaml:"sourcePath" json:"sourcePath"`
	}
)

// SupportsEnvoyVersion checks if the extension supports the given Envoy version.
func (m *Manifest) SupportsEnvoyVersion(version string) bool {
	if version == "dev" || version == "dev-latest" {
		return true
	}
	envoySemver := "v" + version
	if m.MinEnvoyVersion != "" && semver.Compare(envoySemver, "v"+m.MinEnvoyVersion) < 0 {
		return false
	}
	if m.MaxEnvoyVersion != "" && semver.Compare(envoySemver, "v"+m.MaxEnvoyVersion) > 0 {
		return false
	}
	return true
}

// EnvoyConstraints returns a human-readable string of Envoy version constraints.
func (m *Manifest) EnvoyConstraints() string {
	constraints := ""
	if m.MinEnvoyVersion != "" {
		constraints += fmt.Sprintf(">= %s", m.MinEnvoyVersion)
	}
	if m.MaxEnvoyVersion != "" {
		if constraints != "" {
			constraints += " && "
		}
		constraints += fmt.Sprintf("<= %s", m.MaxEnvoyVersion)
	}
	return constraints
}

// ImplicitMaxEnvoyVersion computes an implicit max Envoy version from a min version.
// Given a semver like "1.33.0", it returns "1.34.0" (major.(minor+1).0).
// This adhere to the principles outlined in the Envoy documentation: https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/advanced/dynamic_modules#compatibility
func ImplicitMaxEnvoyVersion(minVersion string) string {
	parts := strings.SplitN(minVersion, ".", 3)
	if len(parts) < 2 {
		return ""
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s.%d.0", parts[0], minor+1)
}

// UnmarshalYAML implements yaml.Unmarshaler to handle backward-compatible
// deserialization of the filterType field. Old manifests may set filterType to a
// single string (e.g. `filterType: http`) rather than a list. This method
// transparently promotes the scalar to a one-element sequence before standard
// struct decoding.
func (m *Manifest) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(value.Content); i += 2 {
			if value.Content[i].Value == "filterType" {
				v := value.Content[i+1]
				if v.Kind == yaml.ScalarNode {
					value.Content[i+1] = &yaml.Node{
						Kind:    yaml.SequenceNode,
						Content: []*yaml.Node{v},
					}
				}
				break
			}
		}
	}
	// Use a type alias to avoid infinite recursion when decoding.
	type manifestAlias Manifest
	var alias manifestAlias
	if err := value.Decode(&alias); err != nil {
		return err
	}
	*m = Manifest(alias)
	return nil
}

// UnmarshalYAML validates source fields before omitempty can hide empty or null inputs.
func (e *Example) UnmarshalYAML(value *yaml.Node) error {
	var source map[string]any
	if err := value.Decode(&source); err != nil {
		return err
	}
	data, err := json.Marshal(source)
	if err != nil {
		return fmt.Errorf("marshal example for validation: %w", err)
	}
	var input any
	if err := json.Unmarshal(data, &input); err != nil {
		return fmt.Errorf("decode example for validation: %w", err)
	}
	if err := exampleSchema.Validate(input); err != nil {
		return fmt.Errorf("invalid example: %w", err)
	}
	type exampleAlias Example
	var decoded exampleAlias
	if err := value.Decode(&decoded); err != nil {
		return err
	}
	*e = Example(decoded)
	return nil
}

// ApplyDefaults applies default values to the manifest fields.
func (m *Manifest) ApplyDefaults() {
	if len(m.FilterTypes) == 0 {
		m.FilterTypes = []FilterType{FilterTypeHTTP}
	}
	if m.MinEnvoyVersion != "" && m.MaxEnvoyVersion == "" {
		m.MaxEnvoyVersion = ImplicitMaxEnvoyVersion(m.MinEnvoyVersion)
	}
}

const (
	// TypeLua represents a Lua extension.
	TypeLua Type = "lua"
	// TypeWasm represents a Wasm extension.
	TypeWasm Type = "wasm"
	// TypeRust represents a Rust extension.
	TypeRust Type = "rust"
	// TypeExtProc represents an ext_proc extension.
	TypeExtProc Type = "ext_proc"
	// TypeGo represents a Go extension.
	TypeGo Type = "go"
	// TypeComposer represents a Composer extension that bundles together
	// multiple Go extensions.
	TypeComposer Type = "composer"

	// GoPluginLoaderName is the reserved extension name users pass to
	// --extension to drive the composer's goplugin-loader filter directly. It
	// is also the Envoy filter name registered by the composer.
	GoPluginLoaderName = "goplugin-loader"
	// ComposerBundle is the dynamic-module name of the composer host that loads
	// bundle-hosted extensions (see Manifest.Bundle).
	ComposerBundle = "composer"
	// ComposerLiteBundle is the lite version of the composer bundle that only includes the goplugin-loader
	// and no other extensions.
	ComposerLiteBundle = "composer-lite"

	// FilterTypeHTTP represents an HTTP filter extension (default).
	FilterTypeHTTP FilterType = "http"
	// FilterTypeNetwork represents a network filter extension.
	FilterTypeNetwork FilterType = "network"
	// FilterTypeListener represents a listener filter extension.
	FilterTypeListener FilterType = "listener"
	// FilterTypeUDPListener represents a UDP listener filter extension.
	FilterTypeUDPListener FilterType = "udp_listener"
	// FilterTypeHeaderFormatter represents an HTTP/1 stateful header formatter extension.
	FilterTypeHeaderFormatter FilterType = "header_formatter"

	schemaURL = "manifest.schema.json"
)

var (
	manifestSchema *jsonschema.Schema
	exampleSchema  *jsonschema.Schema
)

var (
	// ErrDuplicateManifestName is returned when there are duplicate manifest names.
	ErrDuplicateManifestName = fmt.Errorf("duplicate manifest name")
	// ErrOpenManifestFile is returned when a manifest file cannot be opened.
	ErrOpenManifestFile = fmt.Errorf("failed to open manifest file")
	// ErrReadManifestFile is returned when a manifest file cannot be read.
	ErrReadManifestFile = fmt.Errorf("failed to read manifest file")
	// ErrParseManifestFile is returned when a manifest file cannot be parsed.
	ErrParseManifestFile = fmt.Errorf("failed to parse manifest file")
	// ErrParentManifestNotFound is returned when a parent manifest cannot be found.
	ErrParentManifestNotFound = fmt.Errorf("parent manifest not found")
	// ErrInvalidNativeHTTPFilters is returned when nativeHttpFilters fails the semantic checks
	// that the JSON schema cannot express.
	ErrInvalidNativeHTTPFilters = fmt.Errorf("invalid nativeHttpFilters")
)

func init() {
	var schemaDoc any
	if err := json.Unmarshal(rootext.ManifestSchemaJSON, &schemaDoc); err != nil {
		panic(fmt.Errorf("failed to parse manifest schema JSON: %w", err))
	}

	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource(schemaURL, schemaDoc); err != nil {
		panic(fmt.Errorf("failed to load manifest schema resource: %w", err))
	}

	var err error
	manifestSchema, err = compiler.Compile(schemaURL)
	if err != nil {
		panic(fmt.Errorf("failed to compile manifest schema: %w", err))
	}
	exampleSchema, err = compiler.Compile(schemaURL + "#/properties/examples/items")
	if err != nil {
		panic(fmt.Errorf("failed to compile example schema: %w", err))
	}
}

// LoadManifests walks the filesystem rooted at root and loads all manifest.yaml files.
func LoadManifests(fsys fs.FS, root string, validate bool) (map[string]*Manifest, error) {
	result := make(map[string]*Manifest)
	err := fs.WalkDir(fsys, root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Base(path) != "manifest.yaml" {
			return nil
		}
		m, err := loadManifest(fsys, path, validate)
		if err != nil {
			return err
		}
		if _, ok := result[m.Name]; ok {
			return fmt.Errorf("%w: %s", ErrDuplicateManifestName, m.Name)
		}
		m.Path = path
		result[m.Name] = m
		return nil
	})
	if err != nil {
		return nil, err
	}

	// For composer manifests that have a parent, resolve the version and composer versions
	for _, m := range result {
		if err := resolveVersions(m, result); err != nil {
			return nil, err
		}
	}

	return result, nil
}

// loadManifest loads a manifest from the given filesystem and path.
func loadManifest(fsys fs.FS, path string, validate bool) (*Manifest, error) {
	f, err := fsys.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrOpenManifestFile, path)
	}
	defer func() { _ = f.Close() }()

	data, err := fs.ReadFile(fsys, path)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrReadManifestFile, path)
	}

	var m Manifest
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrParseManifestFile, path, err)
	}

	m.ApplyDefaults()

	if validate {
		if err := ValidateManifest(&m); err != nil {
			return nil, fmt.Errorf("validation failed for manifest %s: %w", path, err)
		}
	}

	return &m, nil
}

// resolveVersions resolves the version and composer version for a manifest if it has a parent.
// Any manifest with a parent inherits from it (a composer Go plugin, or a child of a general
// bundle of any type). The parent is the composer or bundle root.
func resolveVersions(m *Manifest, all map[string]*Manifest) error {
	if m.Parent != "" {
		parent, ok := all[m.Parent]
		if !ok {
			return fmt.Errorf("%w: %s", ErrParentManifestNotFound, m.Parent)
		}
		ResolveVersionsWithParent(m, parent)
	}
	return nil
}

// ResolveVersionsWithParent resolves the version fields for a manifest using its parent manifest.
func ResolveVersionsWithParent(m *Manifest, parent *Manifest) {
	if m.Version == "" {
		m.Version = parent.Version
	}
	if m.ComposerVersion == "" {
		m.ComposerVersion = parent.Version
	}
	if m.MinEnvoyVersion == "" {
		m.MinEnvoyVersion = parent.MinEnvoyVersion
	}
	if m.MaxEnvoyVersion == "" {
		m.MaxEnvoyVersion = parent.MaxEnvoyVersion
	}
	if m.MinEnvoyVersion != "" && m.MaxEnvoyVersion == "" {
		m.MaxEnvoyVersion = ImplicitMaxEnvoyVersion(m.MinEnvoyVersion)
	}
}

// ManifestsIndex returns a list of manifests that should be included in the catalog.
// This filters out extension sets, which are only used as parents for version
// inheritance and get their own documentation pages instead (see ExtensionSetsIndex).
func ManifestsIndex(all map[string]*Manifest) []*ManifestIndexEntry {
	return manifestsIndex(all, false)
}

// ExtensionSetsIndex returns the manifests that define extension sets (bundles).
// These are excluded from the catalog by ManifestsIndex but are surfaced as their
// own documentation pages, linked from the "bundle" field of their child extensions.
func ExtensionSetsIndex(all map[string]*Manifest) []*ManifestIndexEntry {
	return manifestsIndex(all, true)
}

// manifestsIndex returns the manifests whose ExtensionSet flag matches wantSet,
// sorted by name.
func manifestsIndex(all map[string]*Manifest, wantSet bool) []*ManifestIndexEntry {
	manifests := make([]*ManifestIndexEntry, 0, len(all))
	for _, m := range all {
		if m.ExtensionSet == wantSet {
			manifests = append(manifests, &ManifestIndexEntry{
				Manifest:   m,
				SourcePath: filepath.Dir(m.Path),
			})
		}
	}
	slices.SortFunc(manifests, func(a, b *ManifestIndexEntry) int {
		return strings.Compare(a.Name, b.Name)
	})
	return manifests
}

// LoadLocalManifest loads a manifest from the given file path.
func LoadLocalManifest(path string) (*Manifest, error) {
	m, err := loadManifest(os.DirFS(filepath.Dir(path)), filepath.Base(path), true)
	if err != nil {
		return nil, err
	}
	m.Path = path
	return m, nil
}

// FindLocalParentManifest walks up the directory tree from the manifest's path
// looking for a parent manifest. Returns (nil, nil) if not found.
func FindLocalParentManifest(m *Manifest) (*Manifest, string, error) {
	dir := filepath.Dir(m.Path)
	for {
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil, "", nil
		}
		dir = parent

		candidate := filepath.Join(dir, "manifest.yaml")
		if _, err := os.Stat(candidate); err != nil {
			continue
		}

		cm, err := loadManifest(os.DirFS(dir), "manifest.yaml", false)
		if err != nil {
			continue
		}
		if cm.Name == m.Parent {
			return cm, dir, nil
		}
	}
}

// ValidateManifest validates the manifest against the JSON schema and
// against semantic rules that the schema cannot express.
func ValidateManifest(manifest *Manifest) error {
	// Convert manifest to JSON for schema validation
	jsonData, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("failed to marshal manifest to JSON: %w", err)
	}
	// Unmarshal into any for schema validation
	var v any
	if err := json.Unmarshal(jsonData, &v); err != nil {
		return fmt.Errorf("failed to unmarshal JSON for validation: %w", err)
	}

	if err := manifestSchema.Validate(v); err != nil {
		return err
	}

	return validateNativeHTTPFilters(manifest)
}

// validateNativeHTTPFilters runs the semantic checks the schema cannot express:
// reject reserved/terminal filter names, reject duplicate names within one
// manifest, and reject the field on extensions that produce no HTTP anchor.
// Proto resolution and dynamic_modules terminal_filter introspection happen
// later, in the envoy config-generation layer.
func validateNativeHTTPFilters(m *Manifest) error {
	if m.NativeHTTPFilters == nil {
		return nil
	}
	if !hasHTTPAnchor(m) {
		if m.Type == TypeWasm {
			return fmt.Errorf("%w: nativeHttpFilters is not supported on %q extensions", ErrInvalidNativeHTTPFilters, m.Type)
		}
		return fmt.Errorf("%w: nativeHttpFilters requires an extension that generates an HTTP filter; %q with filterTypes %v has no HTTP anchor",
			ErrInvalidNativeHTTPFilters, m.Type, m.FilterTypes)
	}
	seen := make(map[string]struct{}, len(m.NativeHTTPFilters.Before)+len(m.NativeHTTPFilters.After))
	for _, list := range []struct {
		label   string
		entries []map[string]any
	}{
		{"before", m.NativeHTTPFilters.Before},
		{"after", m.NativeHTTPFilters.After},
	} {
		for i, entry := range list.entries {
			raw, present := entry["name"]
			if !present {
				return fmt.Errorf("%w: nativeHttpFilters.%s[%d] is missing a name", ErrInvalidNativeHTTPFilters, list.label, i)
			}
			name, ok := raw.(string)
			if !ok {
				return fmt.Errorf("%w: nativeHttpFilters.%s[%d].name must be a string, got %T", ErrInvalidNativeHTTPFilters, list.label, i, raw)
			}
			if name == "" {
				return fmt.Errorf("%w: nativeHttpFilters.%s[%d].name is empty", ErrInvalidNativeHTTPFilters, list.label, i)
			}
			switch name {
			case "envoy.filters.http.router":
				return fmt.Errorf("%w: nativeHttpFilters.%s[%d]: %q is appended by BOE and cannot be declared",
					ErrInvalidNativeHTTPFilters, list.label, i, name)
			case "envoy.filters.http.mcp_router":
				return fmt.Errorf("%w: nativeHttpFilters.%s[%d]: %q is a terminal router replacement and is not supported",
					ErrInvalidNativeHTTPFilters, list.label, i, name)
			}
			if _, dup := seen[name]; dup {
				return fmt.Errorf("%w: nativeHttpFilters contains duplicate name %q",
					ErrInvalidNativeHTTPFilters, name)
			}
			seen[name] = struct{}{}
		}
	}
	return nil
}

// hasHTTPAnchor reports whether the extension may host nativeHttpFilters.
// lua/go/ext_proc always may, rust may only when filterTypes contains http.
// wasm does generate an HTTP filter, but nativeHttpFilters on wasm is disallowed
// by the manifest schema (like composer), so both return false here.
func hasHTTPAnchor(m *Manifest) bool {
	switch m.Type {
	case TypeLua, TypeGo, TypeExtProc:
		return true
	case TypeRust:
		return len(m.FilterTypes) == 0 || slices.Contains(m.FilterTypes, FilterTypeHTTP)
	case TypeWasm, TypeComposer:
		return false
	default:
		return false
	}
}

// HighestMinEnvoyVersion returns the highest minimum Envoy version among the given manifests.
func HighestMinEnvoyVersion(manifests []*Manifest) string {
	highest := "0.0.0"
	for _, m := range manifests {
		if m.MinEnvoyVersion != "" && semver.Compare("v"+m.MinEnvoyVersion, "v"+highest) > 0 {
			highest = m.MinEnvoyVersion
		}
	}
	if highest == "0.0.0" {
		return ""
	}
	return highest
}

// LowestMaxEnvoyVersion returns the lowest maximum Envoy version among the given manifests.
func LowestMaxEnvoyVersion(manifests []*Manifest) string {
	lowest := "9999.9999.9999"
	for _, m := range manifests {
		if m.MaxEnvoyVersion != "" && semver.Compare("v"+m.MaxEnvoyVersion, "v"+lowest) < 0 {
			lowest = m.MaxEnvoyVersion
		}
	}
	if lowest == "9999.9999.9999" {
		return ""
	}
	return lowest
}

// ResolveMinimumCompatibleEnvoyVersion returns the minimum Envoy version that is compatible with all given manifests.
func ResolveMinimumCompatibleEnvoyVersion(manifests []*Manifest) (string, error) {
	highestMin := HighestMinEnvoyVersion(manifests)
	lowestMax := LowestMaxEnvoyVersion(manifests)

	if highestMin != "" && lowestMax != "" && semver.Compare("v"+highestMin, "v"+lowestMax) > 0 {
		return "", fmt.Errorf("no compatible Envoy version found: highest minimum %s, lowest maximum %s", highestMin, lowestMax)
	}

	if highestMin != "" {
		return highestMin, nil
	}
	if lowestMax != "" {
		return lowestMax, nil
	}
	return "", nil
}

// ResolveExtensionManifest returns the manifest for the extension named extensionName within a
// downloaded artifact. When the artifact itself is the requested extension it is returned as-is;
// otherwise the artifact is treated as a bundle and its source tree is searched for the named
// child, inheriting versions from a sibling composer parent manifest when present.
func ResolveExtensionManifest(dirs *xdg.Directories, artifactManifest *Manifest, artifactType, extensionName string,
	logger *slog.Logger,
) (*Manifest, error) {
	// Pre-compiled composer plugin packages ship the parent composer manifest as
	// manifest-composer.yaml alongside the extension; inherit versions from it when present.
	var composerManifest *Manifest
	composerParent := filepath.Join(LocalCacheExtensionDir(dirs, artifactManifest), "manifest-composer.yaml")
	if _, err := os.Stat(composerParent); err == nil {
		p, err := LoadLocalManifest(composerParent)
		if err != nil {
			return nil,
				fmt.Errorf("failed to load parent manifest from downloaded extension at %q: %w", composerParent, err)
		}
		composerManifest = p
	}

	if artifactManifest.Name == extensionName || extensionName == "" {
		if composerManifest != nil {
			ResolveVersionsWithParent(artifactManifest, composerManifest)
		}
		return artifactManifest, nil
	}

	manifestPath, err := LocalCacheExtensionManifest(dirs, artifactManifest, artifactType, extensionName)
	if err != nil {
		return nil, fmt.Errorf("failed to get local cache manifest path for extension %q: %w", extensionName, err)
	}

	logger.Info("loading manifest from downloaded extension", "path", manifestPath)
	m, err := LoadLocalManifest(manifestPath)
	if err != nil {
		return nil,
			fmt.Errorf("failed to load manifest from downloaded extension at %q: %w", manifestPath, err)
	}

	mergeManifestFromRoot(m, artifactManifest)
	return m, nil
}

// mergeManifestFromOCI preserves fields from the OCI-annotation-derived
// manifest when the embedded YAML manifest has them empty. Composer plugins
// have incomplete manifests because version and composerVersion are inherited
// from the parent at build time.
func mergeManifestFromRoot(embedded, fromOCI *Manifest) {
	if embedded.Version == "" {
		embedded.Version = fromOCI.Version
	}
	if embedded.ComposerVersion == "" {
		embedded.ComposerVersion = fromOCI.ComposerVersion
	}
	if embedded.MinEnvoyVersion == "" {
		embedded.MinEnvoyVersion = fromOCI.MinEnvoyVersion
	}
	if embedded.MaxEnvoyVersion == "" {
		embedded.MaxEnvoyVersion = fromOCI.MaxEnvoyVersion
	}
}
