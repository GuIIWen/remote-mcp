package main

import (
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const (
	skillManifest    = "SKILL.md"
	skillStagePrefix = ".remote-mcp-skill-"
	skillMaxFiles    = 512
	skillMaxBytes    = 16 << 20
)

var skillNamePattern = regexp.MustCompile("^[a-z0-9]+(?:-[a-z0-9]+)*$")

//go:embed bundled
var bundledSkills embed.FS

type SkillSourceConfig struct {
	Dir        string   `toml:"dir"`
	ReadOnly   *bool    `toml:"readonly"`
	Include    []string `toml:"include"`
	Domain     string   `toml:"domain"`
	Category   string   `toml:"category"`
	Layer      string   `toml:"layer"`
	Layers     []string `toml:"layers"`
	Categories []string `toml:"categories"`
}

func (s SkillSourceConfig) readOnly() bool { return s.ReadOnly == nil || *s.ReadOnly }

type SkillsConfig struct {
	Enabled        *bool               `toml:"enabled"`
	IncludeBundled *bool               `toml:"include_bundled"`
	Dirs           []string            `toml:"dirs"`
	Core           []string            `toml:"core"`
	CoreLayers     []string            `toml:"core_layers"`
	CoreCategories []string            `toml:"core_categories"`
	Sources        []SkillSourceConfig `toml:"sources"`
	ListMode       string              `toml:"list_mode"`
	TTLMS          int                 `toml:"ttl_ms"`
	CacheScope     string              `toml:"cache_scope"`
	PageSize       int                 `toml:"page_size"`
	BaseDir        string              `toml:"-"`
	ttlConfigured  bool
}

func (c SkillsConfig) enabled() bool        { return c.Enabled == nil || *c.Enabled }
func (c SkillsConfig) includeBundled() bool { return c.IncludeBundled == nil || *c.IncludeBundled }

func (c SkillsConfig) effectiveListMode() string {
	switch strings.ToLower(strings.TrimSpace(c.ListMode)) {
	case "all":
		return "all"
	case "core":
		return "core"
	default:
		return "auto"
	}
}

func normalizeLowerSet(values []string) map[string]bool {
	if len(values) == 0 {
		return nil
	}
	set := make(map[string]bool, len(values))
	for _, raw := range values {
		if norm := strings.ToLower(strings.TrimSpace(raw)); norm != "" {
			set[norm] = true
		}
	}
	if len(set) == 0 {
		return nil
	}
	return set
}

func (c SkillsConfig) coreSet() map[string]bool {
	if len(c.Core) == 0 {
		return nil
	}
	set := make(map[string]bool, len(c.Core))
	for _, raw := range c.Core {
		if name := strings.TrimSpace(raw); name != "" {
			set[name] = true
		}
	}
	if len(set) == 0 {
		return nil
	}
	return set
}

func (c SkillsConfig) coreLayerSet() map[string]bool {
	return normalizeLowerSet(c.CoreLayers)
}

func (c SkillsConfig) coreCategorySet() map[string]bool {
	return normalizeLowerSet(c.CoreCategories)
}

func (c SkillsConfig) hasCoreRules() bool {
	return len(c.coreSet()) > 0 || len(c.coreLayerSet()) > 0 || len(c.coreCategorySet()) > 0
}

func (c SkillsConfig) tieredCoreOnly() bool {
	if c.effectiveListMode() == "all" {
		return false
	}
	return c.hasCoreRules()
}

func (c SkillsConfig) pageSize() int {
	if c.PageSize > 0 {
		return c.PageSize
	}
	return 50
}

func (c SkillsConfig) cacheInfo() (int, string) {
	ttl := c.TTLMS
	if ttl < 0 || ttl == 0 && !c.ttlConfigured {
		ttl = 300000
	}
	scope := c.CacheScope
	if scope != "public" {
		scope = "private"
	}
	return ttl, scope
}

type SkillEntry struct {
	URI, Name, Description, Origin, Dir string
	Source, Domain, Tier                string
	Category, Layer, Version            string
	Repository                          string
	ReadOnly                            bool
	Frontmatter                         map[string]any
	Resources                           []SkillFile
	relative                            string
	priority                            int
	dirs                                map[string][]skillDirectoryResource
}

type SkillCategory struct {
	Category    string   `json:"category"`
	OverviewURI string   `json:"overview_uri,omitempty"`
	Summary     string   `json:"summary,omitempty"`
	Layers      []string `json:"layers,omitempty"`
	Skills      []string `json:"skills"`
	rootDir     string
	relPath     string
	file        *SkillFile
}

type skillRegistryFile struct {
	SchemaVersion int                  `json:"schema_version"`
	Repository    string               `json:"repository"`
	Skills        []skillRegistryEntry `json:"skills"`
}

type skillRegistryEntry struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	Tier       string `json:"tier"`
	Layer      string `json:"layer"`
	Category   string `json:"category"`
	Version    string `json:"version"`
	Visibility string `json:"visibility"`
	Owner      string `json:"owner"`
	Source     string `json:"source"`
	License    string `json:"license"`
}

type parsedSkillRegistry struct {
	repository string
	byPath     map[string]skillRegistryEntry
	byName     map[string]skillRegistryEntry
}

type SkillConflict struct {
	Name           string `json:"name"`
	URI            string `json:"uri"`
	ActiveOrigin   string `json:"active_origin"`
	ActiveDir      string `json:"active_dir"`
	ShadowedOrigin string `json:"shadowed_origin"`
	ShadowedDir    string `json:"shadowed_dir"`
}

type SkillFile struct {
	URI, RelativePath, Digest, MIMEType string
	Size                                int
}

type skillDirectoryResource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	MIMEType    string `json:"mimeType"`
	Description string `json:"description,omitempty"`
}

type skillsCatalog struct {
	mu              sync.Mutex
	localDir        string
	current         func() SkillsConfig
	logf            func(string)
	lastConflictSig string
}

func newSkillsCatalog(localDir string, current func() SkillsConfig) *skillsCatalog {
	if current == nil {
		current = func() SkillsConfig { return SkillsConfig{} }
	}
	return &skillsCatalog{localDir: localDir, current: current}
}

func (c *skillsCatalog) LocalDir() string { return c.localDir }

func (c *skillsCatalog) List() []SkillEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, _, _ := c.scanFull(c.current())
	return entries
}

func (c *skillsCatalog) Conflicts() []SkillConflict {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _, conflicts := c.scanFull(c.current())
	return conflicts
}

func (c *skillsCatalog) ListWithConflicts() ([]SkillEntry, []SkillConflict, SkillsConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cfg := c.current()
	entries, _, conflicts := c.scanFull(cfg)
	return entries, conflicts, cfg
}

func (c *skillsCatalog) ListFull() ([]SkillEntry, []SkillCategory, []SkillConflict, SkillsConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cfg := c.current()
	entries, categories, conflicts := c.scanFull(cfg)
	return entries, categories, conflicts, cfg
}

func (c *skillsCatalog) Read(uri string) (SkillFile, []byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, categories, _ := c.scanFull(c.current())

	var selected SkillEntry
	var file SkillFile
	for _, entry := range entries {
		for _, resource := range entry.Resources {
			if resource.URI == uri && (file.URI == "" || entry.priority < selected.priority) {
				selected, file = entry, resource
			}
		}
	}
	if file.URI == "" {
		// Check category overview README resources (e.g. skill://inference/README.md).
		for _, cat := range categories {
			if cat.file != nil && cat.file.URI == uri {
				if cat.rootDir == "" {
					return SkillFile{}, nil, errors.New("category resource root is unavailable")
				}
				root, err := openSkillsRoot(cat.rootDir)
				if err != nil {
					return SkillFile{}, nil, errors.New("skill resource root became unavailable")
				}
				defer root.Close()
				if err := requireRegularSkillPath(root, cat.relPath); err != nil {
					return SkillFile{}, nil, err
				}
				raw, err := readSkillFile(root.FS(), cat.relPath, skillMaxBytes)
				if err != nil {
					return SkillFile{}, nil, err
				}
				if skillDigest(raw) != cat.file.Digest {
					return SkillFile{}, nil, errors.New("skill resource changed during reading")
				}
				return *cat.file, raw, nil
			}
		}
		// Friendly short-name fallback for nested skills (e.g. skill://<name>/SKILL.md -> skill://<cat>/<name>/SKILL.md).
		if parts, ok := skillURIParts(uri); ok && len(parts) >= 2 {
			targetName := parts[0]
			targetRel := strings.Join(parts[1:], "/")
			for _, entry := range entries {
				if entry.Name != targetName || entry.relative == entry.Name {
					continue
				}
				for _, resource := range entry.Resources {
					if resource.RelativePath == targetRel && (file.URI == "" || entry.priority < selected.priority) {
						selected, file = entry, resource
					}
				}
			}
		}
	}
	if file.URI == "" {
		return SkillFile{}, nil, errors.New("unknown skill resource URI")
	}
	filesystem := fs.FS(bundledSkills)
	filename := path.Join("bundled", selected.relative, file.RelativePath)
	if selected.Origin != "bundled" {
		root, err := openSkillsRoot(selected.Dir)
		if err != nil {
			return SkillFile{}, nil, errors.New("skill resource root became unavailable")
		}
		defer root.Close()
		if err := requireRegularSkillPath(root, file.RelativePath); err != nil {
			return SkillFile{}, nil, err
		}
		filesystem, filename = root.FS(), file.RelativePath
	}
	raw, err := readSkillFile(filesystem, filename, skillMaxBytes)
	if err != nil {
		return SkillFile{}, nil, err
	}
	if skillDigest(raw) != file.Digest {
		return SkillFile{}, nil, errors.New("skill resource changed during reading")
	}
	return file, raw, nil
}

func resolveSkillDirPath(baseDir, dirname string) (string, bool) {
	dirname = strings.TrimSpace(dirname)
	if dirname == "" {
		return "", false
	}
	if dirname == "~" || strings.HasPrefix(dirname, "~/") || strings.HasPrefix(dirname, "~\\") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false
		}
		dirname = filepath.Join(home, strings.TrimLeft(dirname[1:], "/\\"))
	}
	if !filepath.IsAbs(dirname) && baseDir != "" {
		dirname = filepath.Join(baseDir, dirname)
	}
	abs, err := filepath.Abs(dirname)
	if err != nil {
		return "", false
	}
	return filepath.Clean(abs), true
}

func resolvePathForContainment(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	// Resolve nearest existing ancestor when target path does not exist yet.
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
		if parent == cur {
			return filepath.Clean(abs)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isWithinSkillDir(child, parent string) bool {
	if child == "" || parent == "" {
		return false
	}
	if sameSkillPath(child, parent) {
		return true
	}
	if parentInfo, err := os.Stat(parent); err == nil {
		cur := filepath.Clean(child)
		for {
			if info, err := os.Stat(cur); err == nil && os.SameFile(info, parentInfo) {
				return true
			}
			next := filepath.Dir(cur)
			if next == cur {
				break
			}
			cur = next
		}
	}
	rChild := resolvePathForContainment(child)
	rParent := resolvePathForContainment(parent)
	if runtime.GOOS == "windows" {
		rChild = strings.ToLower(rChild)
		rParent = strings.ToLower(rParent)
	}
	rel, err := filepath.Rel(rParent, rChild)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

func readOnlySourceDirs(settings SkillsConfig) []string {
	var dirs []string
	for _, src := range settings.Sources {
		if !src.readOnly() {
			continue
		}
		if abs, ok := resolveSkillDirPath(settings.BaseDir, src.Dir); ok {
			dirs = append(dirs, abs)
		}
	}
	return dirs
}

func isPathWithinReadOnlySource(settings SkillsConfig, candidate string) bool {
	if candidate == "" {
		return false
	}
	for _, roDir := range readOnlySourceDirs(settings) {
		if isWithinSkillDir(candidate, roDir) {
			return true
		}
	}
	return false
}

// overlapsReadOnlySource returns true when candidate is inside/equal to a readonly source
// OR contains a nested readonly source inside it (bidirectional containment guard).
func overlapsReadOnlySource(settings SkillsConfig, candidate string) bool {
	if candidate == "" {
		return false
	}
	for _, roDir := range readOnlySourceDirs(settings) {
		if isWithinSkillDir(candidate, roDir) || isWithinSkillDir(roDir, candidate) {
			return true
		}
	}
	return false
}

func sameCanonicalSkillRoot(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if sameSkillPath(a, b) {
		return true
	}
	ra, rb := resolvePathForContainment(a), resolvePathForContainment(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ra, rb)
	}
	return ra == rb
}

func sameIncludeSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func loadSkillRegistry(filesystem fs.FS) *parsedSkillRegistry {
	info, err := fs.Stat(filesystem, "registry.json")
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	raw, err := readSkillFile(filesystem, "registry.json", skillMaxBytes)
	if err != nil {
		log.Printf("Skipping unreadable registry.json: %v", err)
		return nil
	}
	var reg skillRegistryFile
	if err := json.Unmarshal(raw, &reg); err != nil {
		log.Printf("Skipping invalid registry.json: %v", err)
		return nil
	}
	if reg.SchemaVersion != 0 && reg.SchemaVersion != 1 {
		log.Printf("Skipping unsupported registry.json schema_version=%d", reg.SchemaVersion)
		return nil
	}
	parsed := &parsedSkillRegistry{
		repository: strings.TrimSpace(reg.Repository),
		byPath:     make(map[string]skillRegistryEntry, len(reg.Skills)),
		byName:     make(map[string]skillRegistryEntry, len(reg.Skills)),
	}
	for _, item := range reg.Skills {
		cleanPath := strings.Trim(path.Clean(strings.ReplaceAll(strings.TrimSpace(item.Path), "\\", "/")), "/")
		if cleanPath != "" && cleanPath != "." {
			item.Path = cleanPath
			parsed.byPath[cleanPath] = item
		}
		if name := strings.TrimSpace(item.Name); name != "" {
			item.Name = name
			parsed.byName[name] = item
		}
	}
	return parsed
}

func (r *parsedSkillRegistry) lookup(rel, name string) (skillRegistryEntry, bool) {
	if r == nil {
		return skillRegistryEntry{}, false
	}
	if item, ok := r.byPath[rel]; ok {
		return item, true
	}
	if item, ok := r.byName[name]; ok {
		return item, true
	}
	return skillRegistryEntry{}, false
}

func frontmatterString(meta map[string]any, keys ...string) string {
	if meta == nil {
		return ""
	}
	for _, k := range keys {
		if v, ok := meta[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	if nested, ok := meta["metadata"].(map[string]any); ok {
		for _, k := range keys {
			if v, ok := nested[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}

func inferSkillCategory(rel string, reg skillRegistryEntry, hasReg bool, meta map[string]any, sourceCategory string) string {
	if hasReg {
		if c := strings.ToLower(strings.TrimSpace(reg.Category)); c != "" {
			return c
		}
		if idx := strings.IndexByte(reg.Path, '/'); idx > 0 {
			return strings.ToLower(strings.TrimSpace(reg.Path[:idx]))
		}
	}
	if idx := strings.IndexByte(rel, '/'); idx > 0 {
		return strings.ToLower(strings.TrimSpace(rel[:idx]))
	}
	if c := strings.ToLower(frontmatterString(meta, "category")); c != "" {
		return c
	}
	return strings.ToLower(strings.TrimSpace(sourceCategory))
}

func inferSkillLayer(reg skillRegistryEntry, hasReg bool, meta map[string]any, sourceLayer string) string {
	if hasReg {
		if l := strings.ToLower(strings.TrimSpace(reg.Tier)); l != "" {
			return l
		}
		if l := strings.ToLower(strings.TrimSpace(reg.Layer)); l != "" {
			return l
		}
	}
	if l := strings.ToLower(frontmatterString(meta, "layer", "tier")); l != "" {
		return l
	}
	return strings.ToLower(strings.TrimSpace(sourceLayer))
}

func inferSkillVersion(reg skillRegistryEntry, hasReg bool, meta map[string]any) string {
	if hasReg && strings.TrimSpace(reg.Version) != "" {
		return strings.TrimSpace(reg.Version)
	}
	return frontmatterString(meta, "version")
}

func extractMarkdownSummary(raw []byte) string {
	if !utf8.Valid(raw) {
		return ""
	}
	var heading, para string
	for _, rawLine := range strings.Split(string(raw), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" || strings.HasPrefix(line, "```") || strings.HasPrefix(line, "|") || strings.HasPrefix(line, "---") {
			continue
		}
		if strings.HasPrefix(line, "#") {
			if heading == "" {
				heading = strings.TrimSpace(strings.TrimLeft(line, "#"))
			}
			continue
		}
		if strings.HasPrefix(line, ">") {
			line = strings.TrimSpace(strings.TrimLeft(line, ">"))
		}
		if line != "" {
			para = line
			break
		}
	}
	chosen := para
	if chosen == "" {
		chosen = heading
	}
	return compactSkillText(chosen, 120)
}

func isIgnoredSkillWalkDir(name string) bool {
	if strings.HasPrefix(name, skillStagePrefix) {
		return true
	}
	switch name {
	case ".git", ".hg", ".svn", "node_modules", "__pycache__", ".venv", "venv":
		return true
	}
	return false
}

func inferSkillDomain(entry SkillEntry, sourceDomain string) string {
	if d := strings.TrimSpace(sourceDomain); d != "" {
		return d
	}
	if d := frontmatterString(entry.Frontmatter, "domain"); d != "" {
		return d
	}
	if d := strings.TrimSpace(entry.Repository); d != "" {
		return d
	}
	switch {
	case strings.HasSuffix(entry.Name, "-perspective"):
		return "perspective"
	case puaSkillPattern.MatchString(entry.Name):
		return "pua"
	case entry.Origin == "bundled":
		return "remote-mcp"
	default:
		return ""
	}
}

func skillConflictDirLabel(entry SkillEntry) string {
	if entry.Dir != "" {
		return filepath.ToSlash(entry.Dir)
	}
	if entry.Origin == "bundled" {
		return "bundled"
	}
	return entry.Origin
}

func formatSkillConflictWarning(c SkillConflict) string {
	return fmt.Sprintf("warning: skill conflict on %q (%s): active=%s (%s), shadowed=%s (%s)",
		c.Name, c.URI, c.ActiveOrigin, c.ActiveDir, c.ShadowedOrigin, c.ShadowedDir)
}

func (c *skillsCatalog) scan(settings SkillsConfig) []SkillEntry {
	entries, _, _ := c.scanFull(settings)
	return entries
}

func (c *skillsCatalog) scanWithConflicts(settings SkillsConfig) ([]SkillEntry, []SkillConflict) {
	entries, _, conflicts := c.scanFull(settings)
	return entries, conflicts
}

var (
	canonicalLayerOrder    = []string{"infra", "methodology", "benchmark"}
	canonicalCategoryOrder = []string{"deploy", "inference", "eval"}
)

func canonicalRank(value string, order []string) int {
	low := strings.ToLower(strings.TrimSpace(value))
	for i, item := range order {
		if low == item {
			return i
		}
	}
	return len(order)
}

func sortByCanonicalOrder(items []string, order []string) {
	sort.Slice(items, func(i, j int) bool {
		ri, rj := canonicalRank(items[i], order), canonicalRank(items[j], order)
		if ri != rj {
			return ri < rj
		}
		return items[i] < items[j]
	})
}

func (c *skillsCatalog) scanFull(settings SkillsConfig) ([]SkillEntry, []SkillCategory, []SkillConflict) {
	entries := make([]SkillEntry, 0)
	var conflicts []SkillConflict
	if !settings.enabled() {
		return entries, nil, nil
	}
	coreSet := settings.coreSet()
	coreLayerSet := settings.coreLayerSet()
	coreCatSet := settings.coreCategorySet()
	hasCore := len(coreSet) > 0 || len(coreLayerSet) > 0 || len(coreCatSet) > 0
	roDirs := readOnlySourceDirs(settings)
	pathReadOnly := func(p string) bool {
		if p == "" {
			return false
		}
		for _, roDir := range roDirs {
			if isWithinSkillDir(p, roDir) || isWithinSkillDir(roDir, p) {
				return true
			}
		}
		return false
	}
	dirWithinReadOnly := func(p string) bool {
		if p == "" {
			return false
		}
		for _, roDir := range roDirs {
			if isWithinSkillDir(p, roDir) {
				return true
			}
		}
		return false
	}

	seenURI := map[string]int{}
	seenName := map[string]int{}
	seenConflict := map[SkillConflict]bool{}
	preferredFiles := map[string]SkillFile{}

	type categoryDoc struct {
		rootDir string
		relPath string
		file    SkillFile
		summary string
	}
	catDocs := map[string]categoryDoc{}

	recordConflict := func(active, shadowed SkillEntry) {
		conflict := SkillConflict{
			Name:           shadowed.Name,
			URI:            shadowed.URI,
			ActiveOrigin:   active.Origin,
			ActiveDir:      skillConflictDirLabel(active),
			ShadowedOrigin: shadowed.Origin,
			ShadowedDir:    skillConflictDirLabel(shadowed),
		}
		if !seenConflict[conflict] {
			seenConflict[conflict] = true
			conflicts = append(conflicts, conflict)
		}
	}

	add := func(filesystem fs.FS, rootDir, origin, sourceLabel, domain, defaultCategory, defaultLayer string, readOnly bool, include, layersFilter, categoriesFilter map[string]bool) {
		reg := loadSkillRegistry(filesystem)
		checkedCatReadme := map[string]bool{}
		err := fs.WalkDir(filesystem, ".", func(rel string, d fs.DirEntry, err error) error {
			if err != nil {
				log.Printf("Skipping unreadable skill directory: %v", err)
				return nil
			}
			if !d.IsDir() || rel == "." {
				return nil
			}
			if isIgnoredSkillWalkDir(d.Name()) {
				return fs.SkipDir
			}
			dataDir := ""
			if rootDir != "" {
				dataDir = filepath.Join(rootDir, filepath.FromSlash(rel))
			}
			if info, err := fs.Stat(filesystem, path.Join(rel, skillManifest)); err == nil && info.Mode().IsRegular() {
				entry, err := buildSkillEntry(filesystem, rel, rel, origin, dataDir, nil)
				if err != nil {
					log.Printf("Skipping invalid skill %q: %v", rel, err)
					return fs.SkipDir
				}
				if len(include) > 0 && !include[entry.Name] && !include[rel] {
					return fs.SkipDir
				}
				regEntry, hasReg := reg.lookup(rel, entry.Name)
				if reg != nil && reg.repository != "" {
					entry.Repository = reg.repository
				}
				entry.Category = inferSkillCategory(rel, regEntry, hasReg, entry.Frontmatter, defaultCategory)
				entry.Layer = inferSkillLayer(regEntry, hasReg, entry.Frontmatter, defaultLayer)
				entry.Version = inferSkillVersion(regEntry, hasReg, entry.Frontmatter)
				if len(layersFilter) > 0 && !layersFilter[strings.ToLower(entry.Layer)] {
					return fs.SkipDir
				}
				if len(categoriesFilter) > 0 && !categoriesFilter[strings.ToLower(entry.Category)] {
					return fs.SkipDir
				}
				entry.ReadOnly = readOnly || origin == "bundled" || pathReadOnly(dataDir)
				entry.Domain = inferSkillDomain(entry, domain)
				if sourceLabel != "" {
					entry.Source = sourceLabel
				} else {
					entry.Source = origin
				}
				if hasCore {
					if coreSet[entry.Name] || coreLayerSet[strings.ToLower(entry.Layer)] || coreCatSet[strings.ToLower(entry.Category)] {
						entry.Tier = "core"
					} else {
						entry.Tier = "on-demand"
					}
				} else {
					entry.Tier = "default"
				}

				existingIdx := -1
				if idx, ok := seenURI[entry.URI]; ok {
					existingIdx = idx
				} else if idx, ok := seenName[entry.Name]; ok {
					existingIdx = idx
				}
				if existingIdx >= 0 {
					active := &entries[existingIdx]
					if active.Dir != "" && entry.Dir != "" && sameSkillPath(active.Dir, entry.Dir) {
						// Exact same directory scanned twice (e.g. localDir overlaps a readonly source):
						// preserve conservative readonly flag and metadata without false conflict.
						if entry.ReadOnly {
							active.ReadOnly = true
						}
						if active.Domain == "" && entry.Domain != "" {
							active.Domain = entry.Domain
						}
						if active.Category == "" && entry.Category != "" {
							active.Category = entry.Category
						}
						if active.Layer == "" && entry.Layer != "" {
							active.Layer = entry.Layer
						}
						if active.Version == "" && entry.Version != "" {
							active.Version = entry.Version
						}
					} else {
						recordConflict(*active, entry)
					}
					return fs.SkipDir
				}

				entry.priority = len(entries)
				for i, f := range entry.Resources {
					// A nested skill can appear as a supporting directory of
					// another skill. Every manifest must agree on the bytes
					// served for their shared URI.
					if first, ok := preferredFiles[f.URI]; ok {
						f.Digest, f.Size = first.Digest, first.Size
						entry.Resources[i] = f
					} else {
						preferredFiles[f.URI] = f
					}
				}
				idx := len(entries)
				entries = append(entries, entry)
				seenURI[entry.URI] = idx
				seenName[entry.Name] = idx

				// Discover <category>/README.md when this skill sits inside <category>/<skill>.
				if rootDir != "" && entry.Category != "" && strings.HasPrefix(strings.ToLower(rel), entry.Category+"/") {
					catPrefix := rel[:strings.IndexByte(rel, '/')]
					catKey := entry.Category
					if !checkedCatReadme[catKey] {
						checkedCatReadme[catKey] = true
						if _, exists := catDocs[catKey]; !exists {
							readmeRel := path.Join(catPrefix, "README.md")
							if rInfo, rErr := fs.Stat(filesystem, readmeRel); rErr == nil && rInfo.Mode().IsRegular() {
								if raw, rErr := readSkillFile(filesystem, readmeRel, skillMaxBytes); rErr == nil && utf8.Valid(raw) {
									readmeURI := skillURI(readmeRel)
									catDocs[catKey] = categoryDoc{
										rootDir: rootDir,
										relPath: readmeRel,
										file: SkillFile{
											URI:          readmeURI,
											RelativePath: readmeRel,
											Digest:       skillDigest(raw),
											MIMEType:     "text/markdown",
											Size:         len(raw),
										},
										summary: extractMarkdownSummary(raw),
									}
								}
							}
						}
					}
				}

				// A skill directory is not searched further: SKILL.md files
				// nested inside it (e.g. examples/<name>/SKILL.md sub-templates)
				// stay plain skill files rather than becoming extra skills.
				return fs.SkipDir
			}
			return nil
		})
		if err != nil {
			log.Printf("Cannot scan skill root: %v", err)
		}
	}

	type diskRoot struct {
		path       string
		origin     string
		domain     string
		category   string
		layer      string
		readOnly   bool
		include    map[string]bool
		layers     map[string]bool
		categories map[string]bool
	}
	roots := make([]diskRoot, 0, len(settings.Dirs)+len(settings.Sources)+1)
	for _, dirname := range settings.Dirs {
		abs, ok := resolveSkillDirPath(settings.BaseDir, dirname)
		if !ok {
			continue
		}
		dup := false
		for i := range roots {
			if sameCanonicalSkillRoot(roots[i].path, abs) && len(roots[i].include) == 0 && len(roots[i].layers) == 0 && len(roots[i].categories) == 0 {
				dup = true
				break
			}
		}
		if !dup {
			roots = append(roots, diskRoot{path: abs, origin: "external", readOnly: dirWithinReadOnly(abs)})
		}
	}
	for _, src := range settings.Sources {
		abs, ok := resolveSkillDirPath(settings.BaseDir, src.Dir)
		if !ok {
			continue
		}
		var inc map[string]bool
		if len(src.Include) > 0 {
			inc = make(map[string]bool, len(src.Include))
			for _, raw := range src.Include {
				if name := strings.TrimSpace(raw); name != "" {
					inc[name] = true
				}
			}
		}
		layersFilter := normalizeLowerSet(src.Layers)
		catsFilter := normalizeLowerSet(src.Categories)
		ro := src.readOnly() || dirWithinReadOnly(abs)
		dom := strings.TrimSpace(src.Domain)
		catDef := strings.ToLower(strings.TrimSpace(src.Category))
		layerDef := strings.ToLower(strings.TrimSpace(src.Layer))
		merged := false
		for i := range roots {
			if sameCanonicalSkillRoot(roots[i].path, abs) &&
				sameIncludeSet(roots[i].include, inc) &&
				sameIncludeSet(roots[i].layers, layersFilter) &&
				sameIncludeSet(roots[i].categories, catsFilter) {
				if ro {
					roots[i].readOnly = true
				}
				if roots[i].domain == "" && dom != "" {
					roots[i].domain = dom
				}
				if roots[i].category == "" && catDef != "" {
					roots[i].category = catDef
				}
				if roots[i].layer == "" && layerDef != "" {
					roots[i].layer = layerDef
				}
				merged = true
				break
			}
		}
		if !merged {
			roots = append(roots, diskRoot{
				path:       abs,
				origin:     "external",
				domain:     dom,
				category:   catDef,
				layer:      layerDef,
				readOnly:   ro,
				include:    inc,
				layers:     layersFilter,
				categories: catsFilter,
			})
		}
	}
	if c.localDir != "" {
		if abs, ok := resolveSkillDirPath(settings.BaseDir, c.localDir); ok {
			// Deduplicate canonical roots BEFORE scanning: if [[skills.sources]] or dirs already
			// configured this directory, do NOT add an unfiltered implicit localDir scan that would
			// bypass include/readonly/domain/layer/category policy (Item 17).
			alreadyConfigured := false
			for i := range roots {
				if sameCanonicalSkillRoot(roots[i].path, abs) {
					alreadyConfigured = true
					break
				}
			}
			if !alreadyConfigured {
				roots = append(roots, diskRoot{path: abs, origin: "local", readOnly: dirWithinReadOnly(abs)})
			}
		}
	}

	for _, dir := range roots {
		if dir.path == "" {
			continue
		}
		root, err := openSkillsRoot(dir.path)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				log.Printf("Skipping invalid skill root: %v", err)
			}
			continue
		}
		origin := dir.origin
		sourceLabel := filepath.ToSlash(dir.path)
		if sameSkillPath(c.localDir, dir.path) {
			origin = "local"
			sourceLabel = "local"
		}
		add(root.FS(), dir.path, origin, sourceLabel, dir.domain, dir.category, dir.layer, dir.readOnly, dir.include, dir.layers, dir.categories)
		root.Close()
	}
	if settings.includeBundled() {
		bundled, err := fs.Sub(bundledSkills, "bundled")
		if err == nil {
			add(bundled, "", "bundled", "bundled", "remote-mcp", "", "", true, nil, nil, nil)
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].URI < entries[j].URI })
	sort.Slice(conflicts, func(i, j int) bool {
		if conflicts[i].Name != conflicts[j].Name {
			return conflicts[i].Name < conflicts[j].Name
		}
		if conflicts[i].URI != conflicts[j].URI {
			return conflicts[i].URI < conflicts[j].URI
		}
		if conflicts[i].ShadowedOrigin != conflicts[j].ShadowedOrigin {
			return conflicts[i].ShadowedOrigin < conflicts[j].ShadowedOrigin
		}
		return conflicts[i].ShadowedDir < conflicts[j].ShadowedDir
	})

	// Build structured category overview metadata.
	catMap := map[string]*SkillCategory{}
	catLayerSets := map[string]map[string]bool{}
	for _, e := range entries {
		if e.Category == "" {
			continue
		}
		cat, ok := catMap[e.Category]
		if !ok {
			cat = &SkillCategory{Category: e.Category}
			catMap[e.Category] = cat
			catLayerSets[e.Category] = map[string]bool{}
		}
		cat.Skills = append(cat.Skills, e.Name)
		if e.Layer != "" {
			catLayerSets[e.Category][e.Layer] = true
		}
	}
	categories := make([]SkillCategory, 0, len(catMap))
	for name, cat := range catMap {
		sort.Strings(cat.Skills)
		for layer := range catLayerSets[name] {
			cat.Layers = append(cat.Layers, layer)
		}
		sortByCanonicalOrder(cat.Layers, canonicalLayerOrder)
		if doc, ok := catDocs[name]; ok {
			// Never collide with a skill's own resource URI.
			if _, collides := preferredFiles[doc.file.URI]; !collides {
				fCopy := doc.file
				cat.OverviewURI = doc.file.URI
				cat.Summary = doc.summary
				cat.rootDir = doc.rootDir
				cat.relPath = doc.relPath
				cat.file = &fCopy
			}
		}
		categories = append(categories, *cat)
	}
	sort.Slice(categories, func(i, j int) bool {
		ri, rj := canonicalRank(categories[i].Category, canonicalCategoryOrder), canonicalRank(categories[j].Category, canonicalCategoryOrder)
		if ri != rj {
			return ri < rj
		}
		return categories[i].Category < categories[j].Category
	})

	// Emit conflict warnings whenever the conflict set changes (startup, reload, or disk change).
	var sigBuilder strings.Builder
	for _, cf := range conflicts {
		sigBuilder.WriteString(cf.Name)
		sigBuilder.WriteByte('|')
		sigBuilder.WriteString(cf.ActiveOrigin)
		sigBuilder.WriteByte('|')
		sigBuilder.WriteString(cf.ActiveDir)
		sigBuilder.WriteByte('|')
		sigBuilder.WriteString(cf.ShadowedOrigin)
		sigBuilder.WriteByte('|')
		sigBuilder.WriteString(cf.ShadowedDir)
		sigBuilder.WriteByte('\n')
	}
	sig := sigBuilder.String()
	if sig != c.lastConflictSig {
		c.lastConflictSig = sig
		for _, cf := range conflicts {
			msg := formatSkillConflictWarning(cf)
			log.Print(msg)
			if c.logf != nil {
				c.logf(msg)
			}
		}
	}
	return entries, categories, conflicts
}

func sameSkillPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

func openSkillsRoot(dir string) (*os.Root, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		return nil, errors.New("skill root must be a regular directory")
	}
	return os.OpenRoot(dir)
}

func skillDigest(raw []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) }

func skillURI(rel string) string {
	const hex = "0123456789ABCDEF"
	var out strings.Builder
	out.WriteString("skill://")
	for _, ch := range []byte(rel) {
		if ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || strings.ContainsRune("-._~/", rune(ch)) {
			out.WriteByte(ch)
		} else {
			out.WriteByte('%')
			out.WriteByte(hex[ch>>4])
			out.WriteByte(hex[ch&15])
		}
	}
	return out.String()
}

func skillURIParts(uri string) ([]string, bool) {
	rest, matched := strings.CutPrefix(uri, "skill://")
	if !matched || strings.ContainsAny(rest, "?#") {
		return nil, false
	}
	parts := strings.Split(rest, "/")
	for i, segment := range parts {
		value, err := url.PathUnescape(segment)
		if err != nil || value == "" || value == "." || value == ".." || strings.ContainsAny(value, "/\\\x00") || !utf8.ValidString(value) {
			return nil, false
		}
		parts[i] = value
	}
	return parts, true
}

func skillMIMEType(filename string) string {
	ext := strings.ToLower(path.Ext(filename))
	switch ext {
	case ".md", ".markdown":
		return "text/markdown"
	case ".txt":
		return "text/plain"
	case ".json":
		return "application/json"
	case ".yaml", ".yml":
		return "text/yaml"
	case ".toml":
		return "application/toml"
	case ".py":
		return "text/x-python"
	case ".sh", ".bash":
		return "text/x-shellscript"
	case ".ps1", ".bat", ".cmd":
		return "text/plain"
	case ".html":
		return "text/html"
	case ".css":
		return "text/css"
	case ".js":
		return "application/javascript"
	case ".ts":
		return "text/typescript"
	case ".xml":
		return "application/xml"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".pdf":
		return "application/pdf"
	}
	if mediaType := mime.TypeByExtension(ext); mediaType != "" {
		return strings.SplitN(mediaType, ";", 2)[0]
	}
	return "application/octet-stream"
}

func readSkillFile(filesystem fs.FS, filename string, limit int) ([]byte, error) {
	file, err := filesystem.Open(filename)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("skill resource is not a regular file")
	}
	if info.Size() > int64(limit) {
		return nil, fmt.Errorf("skill resources exceed the %d-byte limit", skillMaxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err == nil && len(data) > limit {
		err = fmt.Errorf("skill resources exceed the %d-byte limit", skillMaxBytes)
	}
	return data, err
}

func splitSkillMarkdown(data []byte) (map[string]any, string, error) {
	if !utf8.Valid(data) {
		return nil, "", errors.New("SKILL.md must be valid UTF-8")
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) < 2 || strings.TrimSuffix(lines[0], "\r") != "---" {
		return nil, "", errors.New("SKILL.md must begin with YAML frontmatter")
	}
	closing := 0
	for i, line := range lines[1:] {
		if strings.TrimSuffix(line, "\r") == "---" {
			closing = i + 1
			break
		}
	}
	if closing == 0 {
		return nil, "", errors.New("SKILL.md frontmatter is not terminated")
	}
	var parsed yaml.Node
	if err := yaml.Unmarshal([]byte(strings.Join(lines[1:closing], "\n")), &parsed); err != nil {
		return nil, "", errors.New("invalid SKILL.md YAML frontmatter")
	}
	if len(parsed.Content) != 1 || parsed.Content[0].Kind != yaml.MappingNode {
		return nil, "", errors.New("SKILL.md frontmatter must be a YAML mapping")
	}
	for i, node := range parsed.Content[0].Content {
		if i%2 == 0 && node.ShortTag() != "!!str" && node.ShortTag() != "!!timestamp" && node.ShortTag() != "!!merge" {
			return nil, "", errors.New("SKILL.md frontmatter keys must be strings")
		}
	}
	normalizeSkillYAMLDates(&parsed)
	var metadata map[string]any
	if err := parsed.Decode(&metadata); err != nil {
		return nil, "", errors.New("invalid SKILL.md YAML values")
	}
	if _, err := json.Marshal(metadata); err != nil {
		return nil, "", errors.New("SKILL.md frontmatter must be JSON-serializable")
	}
	return metadata, strings.TrimLeft(strings.Join(lines[closing+1:], "\n"), "\r\n"), nil
}

func normalizeSkillYAMLDates(node *yaml.Node) {
	if node.ShortTag() == "!!timestamp" {
		node.Tag = "!!str"
	}
	for _, child := range node.Content {
		normalizeSkillYAMLDates(child)
	}
}

func validateSkillFrontmatter(meta map[string]any, name string) (string, error) {
	title, ok := meta["name"].(string)
	if !ok || len(title) > 64 || !skillNamePattern.MatchString(title) {
		return "", errors.New("invalid Agent Skill name")
	}
	if title != name {
		return "", errors.New("skill name must match the parent directory")
	}
	desc, ok := meta["description"].(string)
	if !ok || strings.TrimSpace(desc) == "" || utf8.RuneCountInString(desc) > 1024 {
		return "", errors.New("skill description must be a non-empty string of at most 1024 characters")
	}
	return desc, nil
}

func buildSkillEntry(filesystem fs.FS, root, relative, origin, diskDir string, replacement []byte) (SkillEntry, error) {
	skill, err := fs.Sub(filesystem, root)
	if err != nil {
		return SkillEntry{}, err
	}
	name := path.Base(relative)
	manifest := replacement
	if replacement == nil {
		manifest, err = readSkillFile(skill, skillManifest, skillMaxBytes)
		if err != nil {
			return SkillEntry{}, err
		}
	}
	meta, _, err := splitSkillMarkdown(manifest)
	if err != nil {
		return SkillEntry{}, err
	}
	description, err := validateSkillFrontmatter(meta, name)
	if err != nil {
		return SkillEntry{}, err
	}
	entry := SkillEntry{
		URI: skillURI(path.Join(relative, skillManifest)), Name: name, Description: description,
		Origin: origin, Dir: diskDir, Frontmatter: meta, relative: relative, dirs: map[string][]skillDirectoryResource{},
	}
	bytesUsed := 0
	manifestExists := false
	addFile := func(filename string, raw []byte) error {
		if len(entry.Resources) >= skillMaxFiles {
			return fmt.Errorf("skill exceeds %d files", skillMaxFiles)
		}
		if len(raw) > skillMaxBytes-bytesUsed {
			return fmt.Errorf("skill resources exceed the %d-byte limit", skillMaxBytes)
		}
		bytesUsed += len(raw)
		file := SkillFile{
			URI: skillURI(path.Join(relative, filename)), RelativePath: filename,
			Digest: skillDigest(raw), MIMEType: skillMIMEType(filename), Size: len(raw),
		}
		entry.Resources = append(entry.Resources, file)
		parent := path.Dir(filename)
		entry.dirs[parent] = append(entry.dirs[parent], skillDirectoryResource{file.URI, path.Base(filename), file.MIMEType, ""})
		return nil
	}
	err = fs.WalkDir(skill, ".", func(rel string, item fs.DirEntry, cause error) error {
		if cause != nil {
			return cause
		}
		if rel == "." {
			return nil
		}
		if item.Type()&fs.ModeSymlink != 0 {
			return errors.New("symlinks are not allowed in skills")
		}
		if item.IsDir() {
			key := path.Dir(rel)
			entry.dirs[key] = append(entry.dirs[key], skillDirectoryResource{skillURI(path.Join(relative, rel)), item.Name(), "inode/directory", ""})
			if _, exists := entry.dirs[rel]; !exists {
				entry.dirs[rel] = nil
			}
			return nil
		}
		if !item.Type().IsRegular() {
			return errors.New("skill resource is not a regular file")
		}
		if rel == skillManifest {
			manifestExists = true
			return addFile(rel, manifest)
		}
		data, err := readSkillFile(skill, rel, skillMaxBytes-bytesUsed)
		if err != nil {
			return err
		}
		return addFile(rel, data)
	})
	if err != nil {
		return SkillEntry{}, err
	}
	if !manifestExists {
		if err := addFile(skillManifest, manifest); err != nil {
			return SkillEntry{}, err
		}
	}
	for _, children := range entry.dirs {
		sort.Slice(children, func(i, j int) bool { return children[i].Name < children[j].Name })
	}
	sort.Slice(entry.Resources, func(i, j int) bool { return entry.Resources[i].RelativePath < entry.Resources[j].RelativePath })
	return entry, nil
}

// skillTemplates returns the sorted sub-template names under examples/<name>/SKILL.md.
func skillTemplates(entry SkillEntry) []string {
	var templates []string
	for _, res := range entry.Resources {
		parts := strings.Split(res.RelativePath, "/")
		if len(parts) == 3 && parts[0] == "examples" && parts[2] == skillManifest {
			templates = append(templates, parts[1])
		}
	}
	return templates
}

func markdownBody(data []byte) string {
	if _, body, err := splitSkillMarkdown(data); err == nil {
		return body
	}
	return strings.ToValidUTF8(string(data), "\uFFFD")
}

const (
	instructionsMaxRunes          = 3800
	instructionsInlineTemplateMax = 3
)

var (
	puaSkillPattern   = regexp.MustCompile(`^(?:pua(?:-[a-z0-9]+)?|p(?:7|8|9|10))$`)
	instructionsTiers = [][2]int{
		{110, 40},
		{60, 24},
		{30, 0},
		{0, 0},
	}
)

type skillPrefixFamily struct {
	prefix   string
	base     *SkillEntry
	children []SkillEntry
}

type groupedSkillCatalog struct {
	standalone     []SkillEntry
	prefixFamilies []skillPrefixFamily
	puaGroup       []SkillEntry
	perspectives   []SkillEntry
}

func truncateSkillRunes(s string, maxRunes int) string {
	end := 0
	for range maxRunes {
		if end >= len(s) {
			break
		}
		_, size := utf8.DecodeRuneInString(s[end:])
		end += size
	}
	return s[:end]
}

func compactSkillText(s string, maxRunes int) string {
	clean := strings.Join(strings.Fields(s), " ")
	if clean == "" || maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(clean) <= maxRunes {
		return clean
	}
	sliced := truncateSkillRunes(clean, maxRunes)
	minCutRunes := (maxRunes * 55) / 100
	cut := -1
	for _, sep := range []string{"。", "；", ". ", "; ", "，", ", ", " "} {
		if idx := strings.LastIndex(sliced, sep); idx >= 0 {
			if utf8.RuneCountInString(sliced[:idx]) >= minCutRunes {
				trimmedSep := strings.TrimRight(sep, " ")
				if trimmedSep != "" {
					cut = idx + len(trimmedSep)
				} else {
					cut = idx
				}
				break
			}
		}
	}
	base := sliced
	if cut > 0 {
		base = sliced[:cut]
	}
	base = strings.TrimRight(base, "，,；;：: \t")
	if base == "" {
		base = sliced
	}
	return base + "…"
}

func formatSkillLabel(entry SkillEntry) string {
	if entry.URI == "skill://"+entry.Name+"/"+skillManifest {
		return entry.Name
	}
	return fmt.Sprintf("%s (%s)", entry.Name, entry.URI)
}

func formatSkillTemplates(entry SkillEntry) string {
	templates := skillTemplates(entry)
	if len(templates) == 0 {
		return ""
	}
	if len(templates) <= instructionsInlineTemplateMax {
		return fmt.Sprintf(" [子模板: %s]", strings.Join(templates, ", "))
	}
	return fmt.Sprintf(" [%d 个子模板]", len(templates))
}

func groupSkillEntries(entries []SkillEntry) groupedSkillCatalog {
	var perspectives, puaGroup, remaining []SkillEntry
	for _, e := range entries {
		switch {
		case strings.HasSuffix(e.Name, "-perspective"):
			perspectives = append(perspectives, e)
		case puaSkillPattern.MatchString(e.Name):
			puaGroup = append(puaGroup, e)
		default:
			remaining = append(remaining, e)
		}
	}

	// Avoid single-item groups when members are deleted down to 1.
	ungrouped := false
	if len(perspectives) == 1 {
		remaining = append(remaining, perspectives[0])
		perspectives = nil
		ungrouped = true
	}
	if len(puaGroup) == 1 {
		remaining = append(remaining, puaGroup[0])
		puaGroup = nil
		ungrouped = true
	}
	if ungrouped {
		sort.Slice(remaining, func(i, j int) bool { return remaining[i].URI < remaining[j].URI })
	}

	byName := make(map[string]SkillEntry, len(remaining))
	prefixBuckets := make(map[string][]SkillEntry)
	for _, e := range remaining {
		byName[e.Name] = e
		if dash := strings.IndexByte(e.Name, '-'); dash > 0 {
			prefix := e.Name[:dash]
			prefixBuckets[prefix] = append(prefixBuckets[prefix], e)
		}
	}

	prefixes := make([]string, 0, len(prefixBuckets))
	for prefix := range prefixBuckets {
		prefixes = append(prefixes, prefix)
	}
	sort.Strings(prefixes)

	consumed := make(map[string]bool)
	var families []skillPrefixFamily
	for _, prefix := range prefixes {
		children := prefixBuckets[prefix]
		baseEntry, hasBase := byName[prefix]
		if (hasBase && len(children) >= 2) || (!hasBase && len(children) >= 3) {
			var basePtr *SkillEntry
			if hasBase {
				copied := baseEntry
				basePtr = &copied
				consumed[baseEntry.Name] = true
			}
			for _, child := range children {
				consumed[child.Name] = true
			}
			families = append(families, skillPrefixFamily{
				prefix:   prefix,
				base:     basePtr,
				children: children,
			})
		}
	}

	standalone := make([]SkillEntry, 0, len(remaining)-len(consumed))
	for _, e := range remaining {
		if !consumed[e.Name] {
			standalone = append(standalone, e)
		}
	}

	sortByName := func(list []SkillEntry) {
		sort.Slice(list, func(i, j int) bool {
			if list[i].Name != list[j].Name {
				return list[i].Name < list[j].Name
			}
			return list[i].URI < list[j].URI
		})
	}
	sortByName(puaGroup)
	sortByName(perspectives)
	for i := range families {
		sortByName(families[i].children)
	}

	return groupedSkillCatalog{
		standalone:     standalone,
		prefixFamilies: families,
		puaGroup:       puaGroup,
		perspectives:   perspectives,
	}
}

func layerDisplayLabel(layer string) string {
	switch strings.ToLower(strings.TrimSpace(layer)) {
	case "infra":
		return "infra · 基础设施与部署"
	case "methodology":
		return "methodology · 通用方法论"
	case "benchmark":
		return "benchmark · 评测套件"
	default:
		return strings.TrimSpace(layer)
	}
}

func formatCompactHierarchicalLabel(entry SkillEntry) string {
	if entry.relative != "" && entry.relative != entry.Name {
		return entry.relative
	}
	if entry.Category != "" && entry.URI == "skill://"+entry.Category+"/"+entry.Name+"/"+skillManifest {
		return entry.Category + "/" + entry.Name
	}
	return formatSkillLabel(entry)
}

func sortHierarchicalEntries(list []SkillEntry) {
	sort.Slice(list, func(i, j int) bool {
		ci, cj := canonicalRank(list[i].Category, canonicalCategoryOrder), canonicalRank(list[j].Category, canonicalCategoryOrder)
		if ci != cj {
			return ci < cj
		}
		if list[i].Category != list[j].Category {
			return list[i].Category < list[j].Category
		}
		if list[i].Name != list[j].Name {
			return list[i].Name < list[j].Name
		}
		return list[i].URI < list[j].URI
	})
}

func formatCategoryOverviewLine(categories []SkillCategory) string {
	var parts []string
	for _, cat := range categories {
		if cat.OverviewURI == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: %s", cat.Category, cat.OverviewURI))
	}
	if len(parts) == 0 {
		return ""
	}
	return fmt.Sprintf("- [类目总览 README (%d)] %s", len(parts), strings.Join(parts, " | "))
}

func renderHierarchicalLayerLines(entries []SkillEntry, categories []SkillCategory, subDescBudget int) ([]string, []SkillEntry, bool) {
	catHasOverview := map[string]bool{}
	for _, cat := range categories {
		if cat.OverviewURI != "" {
			catHasOverview[cat.Category] = true
		}
	}
	layerBuckets := map[string][]SkillEntry{}
	unlayeredCatBuckets := map[string][]SkillEntry{}
	var ungrouped []SkillEntry
	hasNestedPath := false
	for _, e := range entries {
		if e.relative != "" && e.relative != e.Name {
			hasNestedPath = true
		}
		if e.Layer != "" {
			layerBuckets[e.Layer] = append(layerBuckets[e.Layer], e)
		} else if e.Category != "" {
			unlayeredCatBuckets[e.Category] = append(unlayeredCatBuckets[e.Category], e)
		} else {
			ungrouped = append(ungrouped, e)
		}
	}

	// Only promote unlayered categories to a group when they have >= 2 members or a category README.
	catNames := make([]string, 0, len(unlayeredCatBuckets))
	for cat, list := range unlayeredCatBuckets {
		if len(list) >= 2 || catHasOverview[cat] {
			catNames = append(catNames, cat)
		} else {
			ungrouped = append(ungrouped, list...)
		}
	}
	sortByCanonicalOrder(catNames, canonicalCategoryOrder)

	layerNames := make([]string, 0, len(layerBuckets))
	for layer := range layerBuckets {
		layerNames = append(layerNames, layer)
	}
	sortByCanonicalOrder(layerNames, canonicalLayerOrder)

	var lines []string
	for _, layer := range layerNames {
		list := layerBuckets[layer]
		sortHierarchicalEntries(list)
		parts := make([]string, 0, len(list))
		for _, e := range list {
			label := formatCompactHierarchicalLabel(e)
			tpl := formatSkillTemplates(e)
			if sub := compactSkillText(e.Description, subDescBudget); sub != "" {
				parts = append(parts, fmt.Sprintf("%s(%s)%s", label, sub, tpl))
			} else {
				parts = append(parts, label+tpl)
			}
		}
		lines = append(lines, fmt.Sprintf("- [%s (%d)] %s", layerDisplayLabel(layer), len(list), strings.Join(parts, "；")))
	}
	for _, cat := range catNames {
		list := unlayeredCatBuckets[cat]
		sortHierarchicalEntries(list)
		parts := make([]string, 0, len(list))
		for _, e := range list {
			label := formatCompactHierarchicalLabel(e)
			tpl := formatSkillTemplates(e)
			if sub := compactSkillText(e.Description, subDescBudget); sub != "" {
				parts = append(parts, fmt.Sprintf("%s(%s)%s", label, sub, tpl))
			} else {
				parts = append(parts, label+tpl)
			}
		}
		lines = append(lines, fmt.Sprintf("- [类目 %s (%d)] %s", cat, len(list), strings.Join(parts, "；")))
	}

	if overview := formatCategoryOverviewLine(categories); overview != "" {
		lines = append(lines, overview)
	}
	sort.Slice(ungrouped, func(i, j int) bool { return ungrouped[i].URI < ungrouped[j].URI })
	return lines, ungrouped, hasNestedPath
}

func renderCompactInstructions(serverName string, entries []SkillEntry, categories []SkillCategory, descBudget, subDescBudget int) string {
	hierLines, flatEntries, hasNestedPath := renderHierarchicalLayerLines(entries, categories, subDescBudget)
	grouped := groupSkillEntries(flatEntries)
	uriHint := "默认 URI: skill://<name>/SKILL.md"
	if hasNestedPath {
		uriHint = "默认 URI: skill://<name>/SKILL.md，分层技能用 skill://<path>/SKILL.md"
	}
	lines := []string{
		fmt.Sprintf(
			"以下 %d 个 Agent Skills 通过 %s MCP 提供（%s）。任务匹配某个 skill 或分组时，用 ReadMcpResourceTool(server=%q, uri=\"skill://<name>/SKILL.md\") 读取，或用 /mcp__%s__<name> 调用：",
			len(entries), serverName, uriHint, serverName, serverName,
		),
	}
	lines = append(lines, hierLines...)

	for _, e := range grouped.standalone {
		label := formatSkillLabel(e)
		desc := compactSkillText(e.Description, descBudget)
		tpl := formatSkillTemplates(e)
		if desc != "" {
			lines = append(lines, fmt.Sprintf("- %s: %s%s", label, desc, tpl))
		} else {
			lines = append(lines, fmt.Sprintf("- %s%s", label, tpl))
		}
	}

	for _, fam := range grouped.prefixFamilies {
		total := len(fam.children)
		childParts := make([]string, 0, len(fam.children))
		for _, c := range fam.children {
			label := formatSkillLabel(c)
			tpl := formatSkillTemplates(c)
			if sub := compactSkillText(c.Description, subDescBudget); sub != "" {
				childParts = append(childParts, fmt.Sprintf("%s(%s)%s", label, sub, tpl))
			} else {
				childParts = append(childParts, label+tpl)
			}
		}
		if fam.base != nil {
			total++
			baseLabel := formatSkillLabel(*fam.base)
			baseTpl := formatSkillTemplates(*fam.base)
			baseDesc := compactSkillText(fam.base.Description, descBudget)
			if baseDesc != "" {
				lines = append(lines, fmt.Sprintf("- [%s 系列 (%d)] %s: %s%s | 子技能: %s", fam.prefix, total, baseLabel, baseDesc, baseTpl, strings.Join(childParts, "；")))
			} else {
				lines = append(lines, fmt.Sprintf("- [%s 系列 (%d)] %s%s | 子技能: %s", fam.prefix, total, baseLabel, baseTpl, strings.Join(childParts, "；")))
			}
		} else {
			lines = append(lines, fmt.Sprintf("- [%s-* 系列 (%d)] %s", fam.prefix, total, strings.Join(childParts, "；")))
		}
	}

	if len(grouped.puaGroup) > 0 {
		names := make([]string, 0, len(grouped.puaGroup))
		for _, e := range grouped.puaGroup {
			names = append(names, formatSkillLabel(e)+formatSkillTemplates(e))
		}
		lines = append(lines, fmt.Sprintf(
			"- [PUA / P7-P10 模式 (%d)] 端到端强推进/分角色执行（p7 方案执行、p8/pua 端到端 owner、p9 Tech Lead 任务拆解、p10 CTO 架构规划；pua-p* 为 Codex 别名）：%s",
			len(grouped.puaGroup), strings.Join(names, ", "),
		))
	}

	if len(grouped.perspectives) > 0 {
		names := make([]string, 0, len(grouped.perspectives))
		for _, e := range grouped.perspectives {
			names = append(names, formatSkillLabel(e)+formatSkillTemplates(e))
		}
		lines = append(lines, fmt.Sprintf(
			"- [人物思维视角 *-perspective (%d)] 当用户明确要求用某位人物的视角/思维框架分析问题时，按需读取对应 skill://<name>/SKILL.md：%s",
			len(grouped.perspectives), strings.Join(names, ", "),
		))
	}

	return strings.Join(lines, "\n")
}

func truncateInstructionsRunes(text string, maxRunes, totalSkills int) string {
	if utf8.RuneCountInString(text) <= maxRunes {
		return text
	}
	suffix := fmt.Sprintf("\n... [已截断，共 %d 个 skill，其余请调用 list_resources 查看]", totalSkills)
	budget := maxRunes - utf8.RuneCountInString(suffix)
	if budget <= 0 {
		return truncateSkillRunes(text, maxRunes)
	}
	sliced := truncateSkillRunes(text, budget)
	if lastNL := strings.LastIndex(sliced, "\n"); lastNL > 0 && utf8.RuneCountInString(sliced[:lastNL]) >= (budget*60)/100 {
		sliced = sliced[:lastNL]
	}
	return sliced + suffix
}

func formatInstructionsConflictLine(conflicts []SkillConflict) string {
	if len(conflicts) == 0 {
		return ""
	}
	parts := make([]string, 0, min(len(conflicts), 4))
	for i, cf := range conflicts {
		if i >= 4 {
			parts = append(parts, fmt.Sprintf("…共 %d 项", len(conflicts)))
			break
		}
		parts = append(parts, fmt.Sprintf("%s(生效:%s, 遮蔽:%s)", cf.Name, cf.ActiveOrigin, cf.ShadowedOrigin))
	}
	return fmt.Sprintf("- [⚠ 同名 Skill 冲突 (%d)] %s", len(conflicts), strings.Join(parts, "; "))
}

func renderTieredInstructions(serverName string, coreEntries, allEntries []SkillEntry, categories []SkillCategory, conflicts []SkillConflict, maxRunes int) string {
	onDemandCount := len(allEntries) - len(coreEntries)
	domainSet := map[string]bool{}
	layerSet := map[string]bool{}
	catSet := map[string]bool{}
	for _, e := range allEntries {
		if e.Tier != "core" {
			if e.Domain != "" {
				domainSet[e.Domain] = true
			}
			if e.Layer != "" {
				layerSet[e.Layer] = true
			}
			if e.Category != "" {
				catSet[e.Category] = true
			}
		}
	}
	domains := make([]string, 0, len(domainSet))
	for d := range domainSet {
		domains = append(domains, d)
	}
	sort.Strings(domains)
	onDemandLayers := make([]string, 0, len(layerSet))
	for l := range layerSet {
		onDemandLayers = append(onDemandLayers, l)
	}
	sortByCanonicalOrder(onDemandLayers, canonicalLayerOrder)
	onDemandCats := make([]string, 0, len(catSet))
	for cat := range catSet {
		onDemandCats = append(onDemandCats, cat)
	}
	sortByCanonicalOrder(onDemandCats, canonicalCategoryOrder)

	onDemandLine := ""
	if onDemandCount > 0 {
		var hintParts []string
		if len(onDemandLayers) > 0 {
			hintParts = append(hintParts, "分层: "+strings.Join(onDemandLayers, ", "))
		}
		if len(onDemandCats) > 0 {
			hintParts = append(hintParts, "类目: "+strings.Join(onDemandCats, ", "))
		}
		if len(domains) > 0 {
			hintParts = append(hintParts, "领域: "+strings.Join(domains, ", "))
		}
		metaHint := ""
		if len(hintParts) > 0 {
			metaHint = fmt.Sprintf("（含%s）", strings.Join(hintParts, "；"))
		}
		onDemandLine = fmt.Sprintf(
			"- [按需 Skills (%d)] 其余 %d 个技能%s未在首屏展开；需要时请先调用 find_skills(query?, domain?, category?, layer?) 检索，再用 ReadMcpResourceTool / read_resource 读取完整内容。",
			onDemandCount, onDemandCount, metaHint,
		)
	}
	conflictLine := formatInstructionsConflictLine(conflicts)

	renderWithBudget := func(descBudget, subDescBudget int) string {
		hierLines, flatCore, hasNestedPath := renderHierarchicalLayerLines(coreEntries, categories, subDescBudget)
		uriHint := "默认 URI: skill://<name>/SKILL.md"
		if hasNestedPath {
			uriHint = "默认 URI: skill://<name>/SKILL.md，分层技能用 skill://<path>/SKILL.md"
		}
		lines := []string{
			fmt.Sprintf(
				"以下 %d 个核心 Agent Skills（总目录 %d 个）通过 %s MCP 提供（%s）。读取用 ReadMcpResourceTool(server=%q, uri=\"skill://<name>/SKILL.md\") 或 /mcp__%s__<name>：",
				len(coreEntries), len(allEntries), serverName, uriHint, serverName, serverName,
			),
		}
		lines = append(lines, hierLines...)
		for _, e := range flatCore {
			label := formatSkillLabel(e)
			desc := compactSkillText(e.Description, descBudget)
			tpl := formatSkillTemplates(e)
			if desc != "" {
				lines = append(lines, fmt.Sprintf("- %s: %s%s", label, desc, tpl))
			} else {
				lines = append(lines, fmt.Sprintf("- %s%s", label, tpl))
			}
		}
		if onDemandLine != "" {
			lines = append(lines, onDemandLine)
		}
		if conflictLine != "" {
			lines = append(lines, conflictLine)
		}
		return strings.Join(lines, "\n")
	}

	var rendered string
	for _, tier := range instructionsTiers {
		rendered = renderWithBudget(tier[0], tier[1])
		if utf8.RuneCountInString(rendered) <= maxRunes {
			return rendered
		}
	}
	return truncateInstructionsRunes(rendered, maxRunes, len(allEntries))
}

// Instructions builds the live, compact skill-directory server instructions
// sent on initialize and server/discover handshakes.
func (c *skillsCatalog) Instructions(serverName string) string {
	entries, categories, conflicts, settings := c.ListFull()
	if len(entries) == 0 {
		return ""
	}
	if serverName == "" {
		serverName = "remote-linux"
	}
	if settings.tieredCoreOnly() {
		var coreEntries []SkillEntry
		for _, e := range entries {
			if e.Tier == "core" {
				coreEntries = append(coreEntries, e)
			}
		}
		return renderTieredInstructions(serverName, coreEntries, entries, categories, conflicts, instructionsMaxRunes)
	}
	base := formatCompactInstructionsWithCategories(serverName, entries, categories, instructionsMaxRunes)
	if conflictLine := formatInstructionsConflictLine(conflicts); conflictLine != "" {
		combined := base + "\n" + conflictLine
		if utf8.RuneCountInString(combined) <= instructionsMaxRunes {
			return combined
		}
		return truncateInstructionsRunes(combined, instructionsMaxRunes, len(entries))
	}
	return base
}

func formatCompactInstructions(serverName string, entries []SkillEntry, maxRunes int) string {
	return formatCompactInstructionsWithCategories(serverName, entries, nil, maxRunes)
}

func formatCompactInstructionsWithCategories(serverName string, entries []SkillEntry, categories []SkillCategory, maxRunes int) string {
	var rendered string
	for _, tier := range instructionsTiers {
		rendered = renderCompactInstructions(serverName, entries, categories, tier[0], tier[1])
		if utf8.RuneCountInString(rendered) <= maxRunes {
			return rendered
		}
	}
	return truncateInstructionsRunes(rendered, maxRunes, len(entries))
}

const maxFindSkillsMatches = 5

type findSkillsArgs struct {
	Query    string `json:"query,omitempty" jsonschema:"search keywords (English or Chinese) matched against skill name, description, category, layer, domain, and metadata; omit or leave empty to browse by category, layer, or domain"`
	Domain   string `json:"domain,omitempty" jsonschema:"optional domain/repository filter (e.g. dcu, dcu_skill, perspective, pua, remote-mcp)"`
	Category string `json:"category,omitempty" jsonschema:"optional category folder filter (e.g. deploy, inference, eval)"`
	Layer    string `json:"layer,omitempty" jsonschema:"optional semantic responsibility layer filter (e.g. infra, methodology, benchmark)"`
}

type findSkillMatch struct {
	Name        string `json:"name"`
	Summary     string `json:"summary"`
	Source      string `json:"source"`
	Origin      string `json:"origin"`
	Domain      string `json:"domain,omitempty"`
	Category    string `json:"category,omitempty"`
	Layer       string `json:"layer,omitempty"`
	Version     string `json:"version,omitempty"`
	OverviewURI string `json:"overview_uri,omitempty"`
	ReadOnly    bool   `json:"readonly"`
	Tier        string `json:"tier"`
	URI         string `json:"uri"`
}

type findSkillsResponse struct {
	Query        string           `json:"query"`
	Domain       string           `json:"domain,omitempty"`
	Category     string           `json:"category,omitempty"`
	Layer        string           `json:"layer,omitempty"`
	Categories   []SkillCategory  `json:"categories,omitempty"`
	Matches      []findSkillMatch `json:"matches"`
	TotalMatches int              `json:"total_matches"`
	TotalCatalog int              `json:"total_catalog"`
	Conflicts    []SkillConflict  `json:"conflicts,omitempty"`
	Hint         string           `json:"hint"`
}

type searchToken struct {
	text   string
	isGram bool
}

func tokenizeSkillSearch(raw string) []searchToken {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []searchToken
	add := func(tok string, isGram bool) {
		if tok == "" || seen[tok] {
			return
		}
		seen[tok] = true
		out = append(out, searchToken{text: tok, isGram: isGram})
	}

	var asciiBuf strings.Builder
	var hanRunes []rune
	flushASCII := func() {
		if asciiBuf.Len() > 0 {
			add(asciiBuf.String(), false)
			asciiBuf.Reset()
		}
	}
	flushHan := func() {
		if len(hanRunes) == 0 {
			return
		}
		add(string(hanRunes), false)
		if len(hanRunes) >= 2 {
			for i := 0; i < len(hanRunes)-1; i++ {
				add(string(hanRunes[i:i+2]), true)
			}
		}
		hanRunes = hanRunes[:0]
	}

	for _, r := range lower {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			flushHan()
			asciiBuf.WriteRune(r)
		case unicode.Is(unicode.Han, r):
			flushASCII()
			hanRunes = append(hanRunes, r)
		default:
			flushASCII()
			flushHan()
		}
	}
	flushASCII()
	flushHan()
	return out
}

func skillTagsText(entry SkillEntry) string {
	var parts []string
	if entry.Domain != "" {
		parts = append(parts, entry.Domain)
	}
	if entry.Category != "" {
		parts = append(parts, entry.Category)
	}
	if entry.Layer != "" {
		parts = append(parts, entry.Layer)
	}
	if entry.Repository != "" {
		parts = append(parts, entry.Repository)
	}
	if entry.Frontmatter != nil {
		collect := func(v any) {
			switch val := v.(type) {
			case string:
				parts = append(parts, val)
			case []any:
				for _, item := range val {
					if s, ok := item.(string); ok {
						parts = append(parts, s)
					}
				}
			case []string:
				parts = append(parts, val...)
			}
		}
		collect(entry.Frontmatter["tags"])
		collect(entry.Frontmatter["keywords"])
		collect(entry.Frontmatter["domain"])
		collect(entry.Frontmatter["category"])
		collect(entry.Frontmatter["layer"])
		collect(entry.Frontmatter["tier"])
		if meta, ok := entry.Frontmatter["metadata"].(map[string]any); ok {
			collect(meta["tags"])
			collect(meta["keywords"])
			collect(meta["domain"])
			collect(meta["category"])
			collect(meta["layer"])
			collect(meta["tier"])
		}
	}
	return strings.ToLower(strings.Join(parts, " "))
}

func (c *skillsCatalog) FindSkills(query, domain string) findSkillsResponse {
	return c.FindSkillsFiltered(findSkillsArgs{Query: query, Domain: domain})
}

func (c *skillsCatalog) FindSkillsFiltered(args findSkillsArgs) findSkillsResponse {
	entries, categories, conflicts, _ := c.ListFull()
	catOverview := make(map[string]string, len(categories))
	for _, cat := range categories {
		if cat.OverviewURI != "" {
			catOverview[cat.Category] = cat.OverviewURI
		}
	}

	qTrim := strings.TrimSpace(args.Query)
	qLower := strings.ToLower(qTrim)
	dTrim := strings.TrimSpace(args.Domain)
	dLower := strings.ToLower(dTrim)
	cTrim := strings.TrimSpace(args.Category)
	cLower := strings.ToLower(cTrim)
	lTrim := strings.TrimSpace(args.Layer)
	lLower := strings.ToLower(lTrim)
	tokens := tokenizeSkillSearch(qTrim)

	type scored struct {
		entry SkillEntry
		score int
	}
	var hits []scored
	for _, entry := range entries {
		domainLower := strings.ToLower(entry.Domain)
		catLower := strings.ToLower(entry.Category)
		layerLower := strings.ToLower(entry.Layer)
		tagsLower := skillTagsText(entry)
		sourceLower := strings.ToLower(entry.Source)
		if dLower != "" {
			if domainLower != dLower && !strings.Contains(domainLower, dLower) && !strings.Contains(tagsLower, dLower) && !strings.Contains(sourceLower, dLower) {
				continue
			}
		}
		if cLower != "" {
			if catLower != cLower && !strings.Contains(catLower, cLower) {
				continue
			}
		}
		if lLower != "" {
			if layerLower != lLower {
				continue
			}
		}
		if qLower == "" {
			baseScore := 1
			if entry.Tier == "core" {
				baseScore = 10
			}
			hits = append(hits, scored{entry: entry, score: baseScore})
			continue
		}

		nameLower := strings.ToLower(entry.Name)
		descLower := strings.ToLower(entry.Description)
		tplLower := strings.ToLower(strings.Join(skillTemplates(entry), " "))

		score := 0
		if nameLower == qLower {
			score += 120
		} else if strings.HasPrefix(nameLower, qLower) {
			score += 60
		} else if strings.Contains(nameLower, qLower) {
			score += 45
		}
		if strings.Contains(descLower, qLower) {
			score += 35
		}
		if catLower != "" && catLower == qLower {
			score += 30
		}
		if layerLower != "" && layerLower == qLower {
			score += 30
		}
		if domainLower != "" && strings.Contains(domainLower, qLower) {
			score += 25
		}
		if strings.Contains(tagsLower, qLower) {
			score += 20
		}

		matchedTokens := 0
		for _, tok := range tokens {
			tokMatched := false
			nameWeight, descWeight, tagWeight := 20, 10, 12
			if tok.isGram {
				nameWeight, descWeight, tagWeight = 10, 6, 6
			}
			if strings.Contains(nameLower, tok.text) {
				score += nameWeight
				tokMatched = true
			}
			if strings.Contains(tagsLower, tok.text) {
				score += tagWeight
				tokMatched = true
			}
			if strings.Contains(descLower, tok.text) {
				score += descWeight
				tokMatched = true
			}
			if tplLower != "" && strings.Contains(tplLower, tok.text) {
				score += 6
				tokMatched = true
			}
			if tokMatched {
				matchedTokens++
			}
		}
		if score <= 0 {
			continue
		}
		score += matchedTokens * 3
		if entry.Tier == "core" {
			score += 2
		}
		hits = append(hits, scored{entry: entry, score: score})
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		if (hits[i].entry.Tier == "core") != (hits[j].entry.Tier == "core") {
			return hits[i].entry.Tier == "core"
		}
		li, lj := canonicalRank(hits[i].entry.Layer, canonicalLayerOrder), canonicalRank(hits[j].entry.Layer, canonicalLayerOrder)
		if li != lj {
			return li < lj
		}
		ci, cj := canonicalRank(hits[i].entry.Category, canonicalCategoryOrder), canonicalRank(hits[j].entry.Category, canonicalCategoryOrder)
		if ci != cj {
			return ci < cj
		}
		if hits[i].entry.Name != hits[j].entry.Name {
			return hits[i].entry.Name < hits[j].entry.Name
		}
		return hits[i].entry.URI < hits[j].entry.URI
	})

	totalMatches := len(hits)
	limit := min(totalMatches, maxFindSkillsMatches)
	matches := make([]findSkillMatch, 0, limit)
	for _, h := range hits[:limit] {
		matches = append(matches, findSkillMatch{
			Name:        h.entry.Name,
			Summary:     compactSkillText(h.entry.Description, 160),
			Source:      h.entry.Source,
			Origin:      h.entry.Origin,
			Domain:      h.entry.Domain,
			Category:    h.entry.Category,
			Layer:       h.entry.Layer,
			Version:     h.entry.Version,
			OverviewURI: catOverview[h.entry.Category],
			ReadOnly:    h.entry.ReadOnly,
			Tier:        h.entry.Tier,
			URI:         h.entry.URI,
		})
	}

	var respCategories []SkillCategory
	for _, cat := range categories {
		if cLower != "" && strings.ToLower(cat.Category) != cLower && !strings.Contains(strings.ToLower(cat.Category), cLower) {
			continue
		}
		if lLower != "" {
			hasLayer := false
			for _, l := range cat.Layers {
				if strings.ToLower(l) == lLower {
					hasLayer = true
					break
				}
			}
			if !hasLayer {
				continue
			}
		}
		respCategories = append(respCategories, cat)
	}

	hint := "Call resources/read (ReadMcpResourceTool) with the returned uri to read the full SKILL.md body."
	if len(respCategories) > 0 {
		hint = "Call resources/read (ReadMcpResourceTool) with a skill's uri to read SKILL.md, or with a category's overview_uri (e.g. skill://inference/README.md) to read the category guide."
	}
	return findSkillsResponse{
		Query:        qTrim,
		Domain:       dTrim,
		Category:     cTrim,
		Layer:        lTrim,
		Categories:   respCategories,
		Matches:      matches,
		TotalMatches: totalMatches,
		TotalCatalog: len(entries),
		Conflicts:    conflicts,
		Hint:         hint,
	}
}
