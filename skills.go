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
	"sort"
	"strings"
	"sync"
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

type SkillsConfig struct {
	Enabled        *bool    `toml:"enabled"`
	IncludeBundled *bool    `toml:"include_bundled"`
	Dirs           []string `toml:"dirs"`
	TTLMS          int      `toml:"ttl_ms"`
	CacheScope     string   `toml:"cache_scope"`
	PageSize       int      `toml:"page_size"`
	BaseDir        string   `toml:"-"`
	ttlConfigured  bool
}

func (c SkillsConfig) enabled() bool        { return c.Enabled == nil || *c.Enabled }
func (c SkillsConfig) includeBundled() bool { return c.IncludeBundled == nil || *c.IncludeBundled }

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
	Frontmatter                         map[string]any
	Resources                           []SkillFile
	relative                            string
	priority                            int
	dirs                                map[string][]skillDirectoryResource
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
	mu       sync.Mutex
	localDir string
	current  func() SkillsConfig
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
	return c.scan(c.current())
}

func (c *skillsCatalog) Read(uri string) (SkillFile, []byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var selected SkillEntry
	var file SkillFile
	for _, entry := range c.scan(c.current()) {
		for _, resource := range entry.Resources {
			if resource.URI == uri && (file.URI == "" || entry.priority < selected.priority) {
				selected, file = entry, resource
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

func (c *skillsCatalog) scan(settings SkillsConfig) []SkillEntry {
	entries := make([]SkillEntry, 0)
	if !settings.enabled() {
		return entries
	}
	seenURI := map[string]bool{}
	preferredFiles := map[string]SkillFile{}
	add := func(filesystem fs.FS, rootDir, origin string) {
		err := fs.WalkDir(filesystem, ".", func(rel string, d fs.DirEntry, err error) error {
			if err != nil {
				log.Printf("Skipping unreadable skill directory: %v", err)
				return nil
			}
			if !d.IsDir() || rel == "." {
				return nil
			}
			if strings.HasPrefix(d.Name(), skillStagePrefix) {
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
				} else if !seenURI[entry.URI] {
					seenURI[entry.URI] = true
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
					entries = append(entries, entry)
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
	type diskRoot struct{ path, origin string }
	roots := make([]diskRoot, 0, len(settings.Dirs)+1)
	for _, dirname := range settings.Dirs {
		if dirname == "~" || strings.HasPrefix(dirname, "~/") || strings.HasPrefix(dirname, "~\\") {
			home, err := os.UserHomeDir()
			if err != nil {
				continue
			}
			dirname = filepath.Join(home, strings.TrimLeft(dirname[1:], "/\\"))
		}
		if !filepath.IsAbs(dirname) {
			dirname = filepath.Join(settings.BaseDir, dirname)
		}
		roots = append(roots, diskRoot{dirname, "external"})
	}
	if c.localDir != "" {
		roots = append(roots, diskRoot{c.localDir, "local"})
	}
	seenRoots := map[string]bool{}
	for _, dir := range roots {
		if dir.path == "" {
			continue
		}
		absolute, err := filepath.Abs(dir.path)
		if err != nil {
			continue
		}
		root, err := openSkillsRoot(absolute)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				log.Printf("Skipping invalid skill root: %v", err)
			}
			continue
		}
		canonical, err := filepath.EvalSymlinks(absolute)
		if err != nil {
			// OpenRoot already opened and bounded this directory. Resolving an
			// ancestor by name can fail on a restricted Windows account even
			// when its opened root handle permits directory reads.
			canonical = absolute
		}
		if !seenRoots[canonical] {
			seenRoots[canonical] = true
			origin := dir.origin
			if sameSkillPath(c.localDir, absolute) {
				origin = "local"
			}
			add(root.FS(), absolute, origin)
		}
		root.Close()
	}
	if settings.includeBundled() {
		bundled, err := fs.Sub(bundledSkills, "bundled")
		if err == nil {
			add(bundled, "", "bundled")
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].URI < entries[j].URI })
	return entries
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

// Instructions builds the live skill-directory server instructions sent on
// initialize and server/discover handshakes.
func (c *skillsCatalog) Instructions(serverName string) string {
	entries := c.List()
	if len(entries) == 0 {
		return ""
	}
	if serverName == "" {
		serverName = "remote-linux"
	}
	lines := []string{
		fmt.Sprintf(
			"以下 Agent Skills 通过 %s MCP 提供。任务匹配某个 skill 时，用 ReadMcpResourceTool(server=%q, uri=\"skill://<名字>/SKILL.md\") 读取（URI 见每行末尾），也可用 /mcp__%s__<名字> 调用。",
			serverName, serverName, serverName,
		),
	}
	for _, entry := range entries {
		desc := strings.Join(strings.Fields(entry.Description), " ")
		if utf8.RuneCountInString(desc) > 200 {
			desc = truncateSkillRunes(desc, 200) + "…"
		}
		lines = append(lines, fmt.Sprintf("- %s: %s (%s)", entry.Name, desc, entry.URI))
		if templates := skillTemplates(entry); len(templates) > 0 {
			lines = append(lines, "  子模板（template 参数）: "+strings.Join(templates, ", "))
		}
	}
	return strings.Join(lines, "\n")
}
