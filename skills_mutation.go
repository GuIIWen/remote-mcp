package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

var (
	errSkillExists   = errors.New("a local skill with this name already exists")
	errSkillReadOnly = errors.New("skill is read-only and cannot be modified or deleted")
)

func (c *skillsCatalog) assertWritableLocked(name, target string) error {
	settings := c.current()
	if c.localDir != "" && isPathWithinReadOnlySource(settings, c.localDir) {
		return fmt.Errorf("%w: local skills directory %q overlaps a readonly skill source", errSkillReadOnly, c.localDir)
	}
	effectiveTarget := target
	if effectiveTarget == "" && c.localDir != "" && name != "" {
		if absLocal, err := filepath.Abs(c.localDir); err == nil {
			effectiveTarget = filepath.Join(absLocal, name)
		}
	}
	if effectiveTarget != "" && overlapsReadOnlySource(settings, effectiveTarget) {
		return fmt.Errorf("%w: target path %q overlaps a readonly skill source", errSkillReadOnly, effectiveTarget)
	}
	entries, _ := c.scanWithConflicts(settings)
	for _, entry := range entries {
		if entry.Name == name && entry.ReadOnly {
			return fmt.Errorf("%w: %q is owned by readonly %s source (%s)", errSkillReadOnly, name, entry.Origin, skillConflictDirLabel(entry))
		}
	}
	return nil
}

// SaveMarkdown publishes an editor buffer verbatim after checking its metadata
// and complete resource manifest, including the existing supporting files.
func (c *skillsCatalog) SaveMarkdown(name string, markdown []byte, overwrite bool) (SkillEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	name = strings.TrimSpace(name)
	if len(markdown) > skillMaxBytes {
		return SkillEntry{}, fmt.Errorf("skill resources exceed the %d-byte limit", skillMaxBytes)
	}
	if err := c.assertWritableLocked(name, ""); err != nil {
		return SkillEntry{}, err
	}
	target, exists, err := c.localTarget(name)
	if err != nil {
		return SkillEntry{}, err
	}
	if err := c.assertWritableLocked(name, target); err != nil {
		return SkillEntry{}, err
	}
	if !exists {
		return stageNewSkill(target, markdown)
	}
	if !overwrite {
		return SkillEntry{}, errSkillExists
	}
	root, err := openSkillsRoot(target)
	if err != nil {
		return SkillEntry{}, err
	}
	defer root.Close()
	entry, err := buildSkillEntry(root.FS(), ".", name, "local", target, markdown)
	if err != nil {
		return SkillEntry{}, err
	}
	if err := saveSkillFile(target, markdown); err != nil {
		return SkillEntry{}, err
	}
	return entry, nil
}

func (c *skillsCatalog) Create(name, description, body string) (SkillEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	name = strings.TrimSpace(name)
	if err := c.assertWritableLocked(name, ""); err != nil {
		return SkillEntry{}, err
	}
	target, exists, err := c.localTarget(name)
	if err != nil {
		return SkillEntry{}, err
	}
	if err := c.assertWritableLocked(name, target); err != nil {
		return SkillEntry{}, err
	}
	if exists {
		return SkillEntry{}, errSkillExists
	}
	markdown, err := renderSkillMarkdown(map[string]any{}, name, description, body)
	if err != nil {
		return SkillEntry{}, err
	}
	return stageNewSkill(target, markdown)
}

func (c *skillsCatalog) Update(name, description, body string) (SkillEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	name = strings.TrimSpace(name)
	if err := c.assertWritableLocked(name, ""); err != nil {
		return SkillEntry{}, err
	}
	target, exists, err := c.localTarget(name)
	if err != nil {
		return SkillEntry{}, err
	}
	if err := c.assertWritableLocked(name, target); err != nil {
		return SkillEntry{}, err
	}
	if !exists {
		return SkillEntry{}, fs.ErrNotExist
	}
	root, err := openSkillsRoot(target)
	if err != nil {
		return SkillEntry{}, err
	}
	defer root.Close()
	info, err := root.Lstat(skillManifest)
	if err != nil {
		return SkillEntry{}, err
	}
	if !info.Mode().IsRegular() {
		return SkillEntry{}, errors.New("SKILL.md must be a regular file")
	}
	old, err := readSkillFile(root.FS(), skillManifest, skillMaxBytes)
	if err != nil {
		return SkillEntry{}, err
	}
	meta, _, err := splitSkillMarkdown(old)
	if err != nil {
		return SkillEntry{}, err
	}
	markdown, err := renderSkillMarkdown(meta, name, description, body)
	if err != nil {
		return SkillEntry{}, err
	}
	entry, err := buildSkillEntry(root.FS(), ".", name, "local", target, markdown)
	if err != nil {
		return SkillEntry{}, err
	}
	err = saveSkillFile(target, markdown)
	return entry, err
}

func (c *skillsCatalog) Import(source string, overwrite bool) (SkillEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	src, err := filepath.Abs(source)
	if err != nil {
		return SkillEntry{}, err
	}
	root, err := openSkillsRoot(src)
	if err != nil {
		return SkillEntry{}, err
	}
	defer root.Close()
	name := filepath.Base(src)
	validated, err := buildSkillEntry(root.FS(), ".", name, "external", src, nil)
	if err != nil {
		return SkillEntry{}, err
	}
	if err := c.assertWritableLocked(name, ""); err != nil {
		return SkillEntry{}, err
	}
	target, exists, err := c.localTarget(name)
	if err != nil {
		return SkillEntry{}, err
	}
	if err := c.assertWritableLocked(name, target); err != nil {
		return SkillEntry{}, err
	}
	if sameSkillPath(src, target) {
		validated.Origin = "local"
		return validated, nil
	}
	if exists && !overwrite {
		return SkillEntry{}, errSkillExists
	}
	parent := filepath.Dir(target)
	sourceInfo, err := root.Stat(".")
	if err != nil {
		return SkillEntry{}, err
	}
	for ancestor := parent; ; ancestor = filepath.Dir(ancestor) {
		info, err := os.Stat(ancestor)
		if err != nil {
			return SkillEntry{}, fmt.Errorf("inspect skills directory: %w", err)
		}
		if os.SameFile(sourceInfo, info) {
			return SkillEntry{}, errors.New("import source cannot contain the local skills root")
		}
		if filepath.Dir(ancestor) == ancestor {
			break
		}
	}
	stage, err := os.MkdirTemp(parent, skillStagePrefix)
	if err != nil {
		return SkillEntry{}, err
	}
	defer os.RemoveAll(stage)
	candidate := filepath.Join(stage, name)
	if err := os.Mkdir(candidate, 0700); err != nil {
		return SkillEntry{}, err
	}
	if err := copySkill(root, validated, candidate); err != nil {
		return SkillEntry{}, err
	}
	prepared, err := buildSkillEntry(os.DirFS(candidate), ".", name, "local", target, nil)
	if err != nil {
		return SkillEntry{}, err
	}
	// Release the import source handle before renaming directories on Windows.
	if err := root.Close(); err != nil {
		return SkillEntry{}, err
	}
	if err := installSkillDirectory(candidate, target, exists, os.Rename); err != nil {
		return SkillEntry{}, fmt.Errorf("install skill directory: %w", err)
	}
	return prepared, nil
}

func (c *skillsCatalog) Delete(name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	name = strings.TrimSpace(name)
	if err := c.assertWritableLocked(name, ""); err != nil {
		return err
	}
	target, exists, err := c.localTarget(name)
	if err != nil {
		return err
	}
	if err := c.assertWritableLocked(name, target); err != nil {
		return err
	}
	if !exists {
		return fs.ErrNotExist
	}
	root, err := openSkillsRoot(filepath.Dir(target))
	if err != nil {
		return err
	}
	defer root.Close()
	return root.RemoveAll(name)
}

func (c *skillsCatalog) localTarget(name string) (string, bool, error) {
	if len(name) > 64 || !skillNamePattern.MatchString(name) {
		return "", false, errors.New("invalid Agent Skill name")
	}
	if c.localDir == "" {
		return "", false, errors.New("local skills directory is not configured")
	}
	dir, err := filepath.Abs(c.localDir)
	if err != nil {
		return "", false, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", false, err
	}
	root, err := openSkillsRoot(dir)
	if err != nil {
		return "", false, err
	}
	defer root.Close()
	info, err := root.Lstat(name)
	target := filepath.Join(dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		return target, false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		return "", false, errors.New("local skill target must be a regular directory")
	}
	return target, true, nil
}

func renderSkillMarkdown(meta map[string]any, name, description, body string) ([]byte, error) {
	meta["name"], meta["description"] = name, strings.TrimSpace(description)
	if _, err := validateSkillFrontmatter(meta, name); err != nil {
		return nil, err
	}
	header, err := yaml.Marshal(meta)
	if err != nil {
		return nil, err
	}
	body = strings.Trim(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	markdown := append(append([]byte("---\n"), header...), []byte("---\n")...)
	if body != "" {
		markdown = append(markdown, []byte("\n"+body+"\n")...)
	}
	if len(markdown) > skillMaxBytes {
		return nil, fmt.Errorf("skill resources exceed the %d-byte limit", skillMaxBytes)
	}
	return markdown, nil
}

func stageNewSkill(target string, markdown []byte) (SkillEntry, error) {
	stage, err := os.MkdirTemp(filepath.Dir(target), skillStagePrefix)
	if err != nil {
		return SkillEntry{}, err
	}
	defer os.RemoveAll(stage)
	candidate := filepath.Join(stage, filepath.Base(target))
	if err := os.Mkdir(candidate, 0700); err != nil {
		return SkillEntry{}, err
	}
	if err := writeSkillFile(filepath.Join(candidate, skillManifest), markdown); err != nil {
		return SkillEntry{}, err
	}
	entry, err := buildSkillEntry(os.DirFS(candidate), ".", filepath.Base(target), "local", target, nil)
	if err != nil {
		return SkillEntry{}, err
	}
	if err := os.Rename(candidate, target); err != nil {
		return SkillEntry{}, err
	}
	return entry, nil
}

func saveSkillFile(target string, markdown []byte) error {
	stage, err := os.MkdirTemp(filepath.Dir(target), skillStagePrefix)
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	candidate := filepath.Join(stage, skillManifest)
	if err := writeSkillFile(candidate, markdown); err != nil {
		return err
	}
	return os.Rename(candidate, filepath.Join(target, skillManifest))
}

func writeSkillFile(filename string, raw []byte) error {
	file, err := os.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(raw)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	return errors.Join(writeErr, file.Close())
}

func copySkill(source *os.Root, entry SkillEntry, destination string) error {
	for dir := range entry.dirs {
		if dir != "." {
			if err := os.MkdirAll(filepath.Join(destination, filepath.FromSlash(dir)), 0700); err != nil {
				return err
			}
		}
	}
	for _, file := range entry.Resources {
		if err := requireRegularSkillPath(source, file.RelativePath); err != nil {
			return err
		}
		data, err := readSkillFile(source.FS(), file.RelativePath, file.Size)
		if err != nil {
			return err
		}
		if skillDigest(data) != file.Digest {
			return errors.New("skill source changed during import")
		}
		dest := filepath.Join(destination, filepath.FromSlash(file.RelativePath))
		if err := writeSkillFile(dest, data); err != nil {
			return err
		}
	}
	return nil
}

func requireRegularSkillPath(root *os.Root, relative string) error {
	current := ""
	parts := strings.Split(relative, "/")
	for i, component := range parts {
		current = filepath.Join(current, component)
		info, err := root.Lstat(current)
		if err != nil {
			return err
		}
		if i == len(parts)-1 {
			if !info.Mode().IsRegular() {
				return errors.New("skill resource must be a regular file")
			}
		} else if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
			return errors.New("skill resource has a linked or invalid ancestor")
		}
	}
	return nil
}

func installSkillDirectory(candidate, target string, exists bool, rename func(string, string) error) error {
	if !exists {
		return rename(candidate, target)
	}
	backupDir, err := os.MkdirTemp(filepath.Dir(target), skillStagePrefix)
	if err != nil {
		return err
	}
	backup := filepath.Join(backupDir, filepath.Base(target))
	if err := rename(target, backup); err != nil {
		_ = os.Remove(backupDir)
		return err
	}
	if publishErr := rename(candidate, target); publishErr != nil {
		if rollbackErr := rename(backup, target); rollbackErr != nil {
			return fmt.Errorf("cannot publish or restore skill, backup kept at %s: %w",
				backup, errors.Join(publishErr, rollbackErr))
		}
		_ = os.Remove(backupDir)
		return publishErr
	}
	_ = os.RemoveAll(backupDir)
	return nil
}
