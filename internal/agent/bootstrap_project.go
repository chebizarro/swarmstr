package agent

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	maxBootstrapIncludeDepth = 8
	maxBootstrapWalkDepth    = 32
	maxBootstrapPaths        = 256
)

// ResolveProjectBootstrapPaths validates the workspace and cwd before a
// caller reuses cached project guidance. An empty workspace disables loading.
func ResolveProjectBootstrapPaths(workspaceDir, workingDir string) (string, string, error) {
	if strings.TrimSpace(workspaceDir) == "" {
		return "", "", nil
	}
	base, err := filepath.Abs(workspaceDir)
	if err != nil {
		return "", "", err
	}
	base, err = filepath.EvalSymlinks(base)
	if err != nil {
		return "", "", fmt.Errorf("bootstrap workspace unavailable: %w", err)
	}
	if workingDir == "" {
		workingDir = base
	} else if !filepath.IsAbs(workingDir) {
		workingDir = filepath.Join(base, workingDir)
	}
	workingDir, err = filepath.EvalSymlinks(workingDir)
	if err != nil || !pathWithinRoot(workingDir, base) {
		return "", "", fmt.Errorf("bootstrap working directory is outside or unavailable in the trusted workspace")
	}
	info, err := os.Stat(workingDir)
	if err != nil || !info.IsDir() {
		return "", "", fmt.Errorf("bootstrap working directory is not a directory")
	}
	return base, workingDir, nil
}

// LoadProjectBootstrapFiles walks only within the configured workspace, not
// above it and never from the daemon process's own working directory. Root
// bootstrap names retain their existing lexical precedence. Included files are
// separate prompt sections so their canonical provenance is retained.
func LoadProjectBootstrapFiles(workspaceDir, workingDir string, names []string) ([]WorkspaceBootstrapFile, []string) {
	base, workingDir, err := ResolveProjectBootstrapPaths(workspaceDir, workingDir)
	if err != nil {
		return nil, []string{err.Error()}
	}
	if base == "" {
		return nil, nil
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, []string{fmt.Sprintf("bootstrap workspace unavailable: %v", err)}
	}
	defer root.Close()
	relative, err := filepath.Rel(base, workingDir)
	if err != nil {
		return nil, []string{err.Error()}
	}
	info, err := root.Stat(relative)
	if err != nil || !info.IsDir() {
		return nil, []string{"bootstrap working directory is not a directory"}
	}
	parts := []string{}
	if relative != "." {
		parts = strings.Split(relative, string(filepath.Separator))
	}
	if len(parts) > maxBootstrapWalkDepth {
		return nil, []string{"bootstrap working directory exceeds walk depth limit"}
	}
	if len(names) == 0 {
		names = DefaultBootstrapFileNames()
	}
	rootNames := make([]string, 0, len(names))
	for _, name := range names {
		if name = filepath.Base(strings.TrimSpace(name)); IsRecognizedBootstrapFile(name) {
			rootNames = append(rootNames, name)
		}
	}
	slices.Sort(rootNames)
	loader := projectBootstrapLoader{root: root, base: base, remaining: MaxWorkspaceBootstrapFileBytes, seen: map[string]bool{}, active: map[string]bool{}}
	for _, name := range slices.Compact(rootNames) {
		loader.load(name, 0)
	}
	dir := "."
	for _, component := range parts {
		dir = filepath.Join(dir, component)
		// Only project-scoped guidance walks into subdirectories. Root-level
		// identity, runtime and managed settings do not inherit from children.
		for _, name := range []string{"AGENTS.md", "CLAUDE.md", "MEMORY.md", "memory.md"} {
			loader.load(filepath.Join(dir, name), 0)
		}
	}
	return loader.files, loader.warnings
}

type projectBootstrapLoader struct {
	root             *os.Root
	base             string
	remaining, paths int
	seen, active     map[string]bool
	files            []WorkspaceBootstrapFile
	warnings         []string
}

func (l *projectBootstrapLoader) warn(path, reason string) {
	l.warnings = append(l.warnings, fmt.Sprintf("skipping bootstrap file %q: %s", path, reason))
}

func (l *projectBootstrapLoader) load(relative string, depth int) {
	if l.paths >= maxBootstrapPaths {
		return
	}
	l.paths++
	if depth > maxBootstrapIncludeDepth {
		l.warn(relative, "include depth limit")
		return
	}
	canonical, err := filepath.EvalSymlinks(filepath.Join(l.base, relative))
	if err != nil {
		if depth > 0 || !os.IsNotExist(err) {
			l.warn(relative, "path unavailable")
		}
		return
	}
	if !pathWithinRoot(canonical, l.base) {
		l.warn(relative, "outside workspace boundary")
		return
	}
	if l.active[canonical] {
		l.warn(relative, "include cycle")
		return
	}
	if l.seen[canonical] {
		return
	}
	l.seen[canonical] = true
	contained, err := filepath.Rel(l.base, canonical)
	if err != nil {
		l.warn(relative, "invalid workspace path")
		return
	}
	info, err := l.root.Stat(contained)
	if err != nil || !info.Mode().IsRegular() {
		l.warn(relative, "not a regular workspace file")
		return
	}
	if info.Size() > int64(l.remaining) || l.remaining == 0 {
		l.warn(relative, "exceeds total bootstrap load limit")
		return
	}
	file, err := l.root.Open(contained)
	if err != nil {
		l.warn(relative, "cannot open within workspace")
		return
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(l.remaining)+1))
	file.Close()
	if err != nil || len(data) > l.remaining {
		l.warn(relative, "exceeds total bootstrap load limit or read failed")
		return
	}
	l.remaining -= len(data)
	if !utf8.Valid(data) || strings.ContainsRune(string(data), 0) {
		l.warn(relative, "not a UTF-8 text file")
		return
	}
	l.active[canonical] = true
	defer delete(l.active, canonical)
	var includes []string
	var body strings.Builder
	for line := range strings.SplitAfterSeq(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		include, directive := strings.CutPrefix(trimmed, "@include ")
		if !directive {
			body.WriteString(line)
			continue
		}
		include = strings.Trim(strings.TrimSpace(include), `"`)
		if include == "" || filepath.IsAbs(include) || strings.HasPrefix(include, "/") || strings.ContainsAny(include, ":\\") {
			l.warn(relative, "only local relative @include paths are supported")
			continue
		}
		candidate := filepath.Join(filepath.Dir(contained), include)
		if !filepath.IsLocal(candidate) {
			l.warn(relative, "include outside workspace boundary")
			continue
		}
		includes = append(includes, candidate)
	}
	l.files = append(l.files, WorkspaceBootstrapFile{Name: filepath.ToSlash(contained), Path: canonical, Content: body.String()})
	for _, include := range includes {
		l.load(include, depth+1)
	}
}
