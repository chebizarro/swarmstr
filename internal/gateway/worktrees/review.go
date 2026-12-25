package worktrees

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"metiq/internal/workspace"
)

const (
	maxReviewInventory = 512 << 10
	maxReviewReply     = 256 << 10
	maxReviewPatch     = 32 << 10
	maxReviewPageFiles = 32
)

var errReviewLimit = errors.New("git review output exceeds limit")

type reviewBuffer struct {
	buf      bytes.Buffer
	limit    int
	exceeded bool
}

func (b *reviewBuffer) Write(p []byte) (int, error) {
	if left := b.limit - b.buf.Len(); len(p) > left {
		n, _ := b.buf.Write(p[:left])
		b.exceeded = true
		return n, errReviewLimit
	}
	return b.buf.Write(p)
}

func reviewGit(ctx context.Context, dir string, limit int, args ...string) (string, error) {
	out := &reviewBuffer{limit: limit}
	err := runReviewGit(ctx, dir, out, args...)
	if out.exceeded && ctx.Err() == nil {
		return out.buf.String(), errReviewLimit
	}
	if err != nil {
		return "", err
	}
	return out.buf.String(), nil
}

func runReviewGit(ctx context.Context, dir string, out io.Writer, args ...string) error {
	cmd := workspace.GitCommand(ctx, dir, append([]string{"--no-pager", "--literal-pathspecs", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
	// Do not inherit repository selectors (GIT_DIR, GIT_WORK_TREE, alternate
	// indexes/object stores) or write an optional refreshed index on a read.
	for _, env := range os.Environ() {
		if !strings.HasPrefix(env, "GIT_") {
			cmd.Env = append(cmd.Env, env)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0")
	cmd.Stdout = out
	err := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("git %s: %w", args[0], err)
	}
	return nil
}

// Caller holds the service lock so managed remove/restore cannot change the
// registry or replace the tree while Git is reading it.
func (s *Service) reviewDirectory(ctx context.Context, id string) (string, error) {
	rows, err := s.loadLocked()
	if err != nil {
		return "", err
	}
	i := indexByID(rows, id)
	if i < 0 || rows[i].RemovedAt != 0 {
		return "", fmt.Errorf("unknown managed worktree %q", id)
	}
	root, err := filepath.EvalSymlinks(s.container)
	if err != nil {
		return "", err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(s.container, rows[i].Path)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("managed worktree is outside its container")
	}
	dir := filepath.Join(root, rel)
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil || resolved != dir {
		return "", fmt.Errorf("managed worktree directory is missing or redirected")
	}
	top, err := reviewGit(ctx, dir, 8192, "rev-parse", "--show-toplevel")
	if err != nil || strings.TrimSuffix(top, "\n") != dir {
		return "", fmt.Errorf("managed directory is not a Git worktree root")
	}
	return dir, nil
}

type ReviewStatus struct {
	Branch    string            `json:"branch"`
	Upstream  string            `json:"upstream"`
	Ahead     int               `json:"ahead"`
	Behind    int               `json:"behind"`
	Files     []ReviewFileState `json:"files"`
	Cursor    string            `json:"cursor,omitempty"`
	Truncated bool              `json:"truncated"`
}

type ReviewFileState struct {
	Path     string `json:"path"`
	Index    string `json:"index"`
	Worktree string `json:"worktree"`
	Unmerged bool   `json:"unmerged,omitempty"`
}

// statusRecords streams one NUL-terminated porcelain record at a time.
// Its bound covers a filesystem path plus Git's mode and object metadata.
type statusRecords struct {
	pending []byte
	record  func(string) error
}

func (s *statusRecords) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		row, rest, complete := bytes.Cut(p, []byte{0})
		if len(s.pending)+len(row) > 8192 {
			return 0, errReviewLimit
		}
		s.pending = append(s.pending, row...)
		if complete {
			if err := s.record(string(s.pending)); err != nil {
				return 0, err
			}
			s.pending = s.pending[:0]
		}
		p = rest
	}
	return n, nil
}

func (s *Service) Status(ctx context.Context, id, cursor string) (ReviewStatus, error) {
	if len(cursor) > 8192 {
		return ReviewStatus{}, fmt.Errorf("invalid worktree status cursor")
	}
	after, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || len(after) > 4096 || bytes.ContainsRune(after, 0) {
		return ReviewStatus{}, fmt.Errorf("invalid worktree status cursor")
	}
	afterPath := string(after)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	dir, err := s.reviewDirectory(ctx, id)
	if err != nil {
		return ReviewStatus{}, err
	}
	result := ReviewStatus{Files: make([]ReviewFileState, 0, maxReviewPageFiles+1)}
	// Keep only the smallest page plus one lookahead. Porcelain groups tracked
	// and untracked rows separately, so stream both into the same path order.
	add := func(file ReviewFileState) error {
		if len(file.Path) > 4096 || file.Path == "" {
			return fmt.Errorf("invalid worktree status path length")
		}
		if file.Path > afterPath {
			i := sort.Search(len(result.Files), func(i int) bool { return result.Files[i].Path >= file.Path })
			if i < maxReviewPageFiles+1 {
				if len(result.Files) == maxReviewPageFiles+1 {
					result.Files = result.Files[:maxReviewPageFiles]
				}
				result.Files = slices.Insert(result.Files, i, file)
			}
		}
		return nil
	}
	rows := &statusRecords{record: func(rec string) error {
		switch {
		case rec == "" || strings.HasPrefix(rec, "# branch.oid "):
		case strings.HasPrefix(rec, "# branch.head "):
			result.Branch = strings.TrimPrefix(rec, "# branch.head ")
		case strings.HasPrefix(rec, "# branch.upstream "):
			result.Upstream = strings.TrimPrefix(rec, "# branch.upstream ")
		case strings.HasPrefix(rec, "# branch.ab "):
			if _, err := fmt.Sscanf(rec, "# branch.ab +%d -%d", &result.Ahead, &result.Behind); err != nil {
				return err
			}
		case strings.HasPrefix(rec, "? "):
			return add(ReviewFileState{Path: rec[2:], Index: "?", Worktree: "?"})
		case strings.HasPrefix(rec, "1 ") || strings.HasPrefix(rec, "u "):
			count := 9
			if rec[0] == 'u' {
				count = 11
			}
			parts := strings.SplitN(rec, " ", count)
			if len(parts) != count || len(parts[1]) != 2 {
				return fmt.Errorf("invalid git status record")
			}
			return add(ReviewFileState{Path: parts[count-1], Index: parts[1][:1], Worktree: parts[1][1:], Unmerged: rec[0] == 'u'})
		}
		return nil
	}}
	if err := runReviewGit(ctx, dir, rows, append(workspace.GitStatusArgs(), "-z", "--no-renames", "--ignore-submodules=dirty")...); err != nil {
		return ReviewStatus{}, err
	}
	if len(rows.pending) != 0 {
		return ReviewStatus{}, fmt.Errorf("incomplete git status record")
	}
	count := len(result.Files)
	for n := min(count, maxReviewPageFiles); ; n-- {
		result.Files = result.Files[:n]
		result.Truncated = n < count
		if result.Truncated {
			if n == 0 {
				return ReviewStatus{}, errReviewLimit
			}
			result.Cursor = base64.RawURLEncoding.EncodeToString([]byte(result.Files[n-1].Path))
		}
		wire, err := json.Marshal(result)
		if err != nil {
			return ReviewStatus{}, err
		}
		if len(wire) <= maxReviewReply {
			return result, nil
		}
	}
}

type ReviewPatch struct {
	Path      string `json:"path"`
	Binary    bool   `json:"binary"`
	Patch     string `json:"patch,omitempty"`
	Truncated bool   `json:"truncated"`
}

type ReviewDiff struct {
	Base      string        `json:"base"`
	Files     []ReviewPatch `json:"files"`
	Cursor    string        `json:"cursor,omitempty"`
	Truncated bool          `json:"truncated"`
}

func (s *Service) Diff(ctx context.Context, id, base string, paths []string, cursor string) (ReviewDiff, error) {
	if base == "" {
		base = "HEAD"
	}
	if len(base) > 256 || strings.ContainsAny(base, "\x00\r\n") || strings.HasPrefix(base, "-") || len(paths) > 64 || len(cursor) > 8192 {
		return ReviewDiff{}, fmt.Errorf("invalid worktree diff selector")
	}
	for _, p := range paths {
		if len(p) > 4096 || p == "." || !filepath.IsLocal(p) || path.Clean(p) != p || strings.ContainsAny(p, "\\\x00") {
			return ReviewDiff{}, fmt.Errorf("invalid relative worktree path %q", p)
		}
	}
	after, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return ReviewDiff{}, fmt.Errorf("invalid worktree diff cursor")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	dir, err := s.reviewDirectory(ctx, id)
	if err != nil {
		return ReviewDiff{}, err
	}
	commit, err := reviewGit(ctx, dir, 256, "rev-parse", "--verify", "--end-of-options", base+"^{commit}")
	if err != nil {
		return ReviewDiff{}, fmt.Errorf("invalid worktree diff base: %w", err)
	}
	commit = strings.TrimSpace(commit)
	args := []string{"diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--ignore-submodules=dirty", "--submodule=short", "--no-color"}
	scan := append(append([]string{}, args...), "--numstat", "-z", commit, "--")
	raw, err := reviewGit(ctx, dir, maxReviewInventory, append(scan, paths...)...)
	if err != nil {
		return ReviewDiff{}, err
	}
	files := []ReviewPatch{}
	for _, row := range strings.Split(raw, "\x00") {
		if row == "" {
			continue
		}
		fields := strings.SplitN(row, "\t", 3)
		if len(fields) != 3 || fields[2] == "" {
			return ReviewDiff{}, fmt.Errorf("invalid git numstat record")
		}
		if fields[2] <= string(after) {
			continue
		}
		if len(fields[2]) > 4096 {
			return ReviewDiff{}, fmt.Errorf("worktree diff path exceeds limit")
		}
		files = append(files, ReviewPatch{Path: fields[2], Binary: fields[0] == "-" && fields[1] == "-"})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	result := ReviewDiff{Base: commit, Files: []ReviewPatch{}}
	// Include JSON escaping in the page budget, reserving room for the
	// envelope and cursor. Always advance by at least one complete file entry.
	budget := maxReviewReply - 8192
	for _, f := range files {
		if len(result.Files) == maxReviewPageFiles {
			break
		}
		if !f.Binary {
			patchArgs := append(append([]string{}, args...), "--patch", commit, "--", f.Path)
			f.Patch, err = reviewGit(ctx, dir, maxReviewPatch, patchArgs...)
			if err != nil && !errors.Is(err, errReviewLimit) {
				return ReviewDiff{}, err
			}
			f.Truncated = err != nil
			// If the file changed to binary between inventory and patch, don't
			// return a binary patch or its placeholder as text.
			if strings.Contains(f.Patch, "\x00") || binaryDiffMarker(f.Patch) {
				f.Patch, f.Binary, f.Truncated = "", true, false
			}
		}
		wire, err := json.Marshal(f)
		if err != nil {
			return ReviewDiff{}, err
		}
		if len(wire)+1 > budget {
			break
		}
		result.Files = append(result.Files, f)
		budget -= len(wire) + 1
		result.Truncated = result.Truncated || f.Truncated
	}
	if n := len(result.Files); n < len(files) {
		if n == 0 {
			return ReviewDiff{}, errReviewLimit
		}
		result.Cursor = base64.RawURLEncoding.EncodeToString([]byte(result.Files[n-1].Path))
		result.Truncated = true
	}
	return result, nil
}

func binaryDiffMarker(patch string) bool {
	// A binary marker is a Git header, not a context or changed line.
	for line := range strings.SplitSeq(patch, "\n") {
		if strings.HasPrefix(line, "@@") {
			break
		}
		if strings.HasPrefix(line, "Binary files ") || line == "GIT binary patch" {
			return true
		}
	}
	return false
}
