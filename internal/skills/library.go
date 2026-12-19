package skills

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	libraryMaxFile      = 1 << 20
	libraryMaxBundle    = 8 << 20
	libraryMaxRevisions = 32
)

var librarySlugName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
var libraryDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)
var librarySkillID = regexp.MustCompile(`^[a-f0-9-]{36}$`)
var libraryLock sync.Mutex

// Library has one daemon-owned index and immutable revision trees. The index
// is the only publication point; staged files are not discoverable skills.
type Library struct{ Root string }
type LibraryActor struct {
	Profile   string
	Admin     bool
	Authority func() error
}
type LibraryEntry struct {
	ID          string  `json:"skillId"`
	Slug        string  `json:"slug"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Owner       *string `json:"ownerProfileId"`
	Author      string  `json:"authorProfileId"`
	Shared      bool    `json:"shared"`
	Enabled     bool    `json:"enabled"`
	Removed     bool    `json:"removed"`
	Revision    string  `json:"revision"`
	CreatedAt   int64   `json:"createdAt"`
	UpdatedAt   int64   `json:"updatedAt"`
	OwnerLabel  string  `json:"ownerLabel"`
	CanEdit     bool    `json:"canEdit"`
}
type LibraryFile struct {
	Path       string `json:"path"`
	Content    string `json:"content"`
	Encoding   string `json:"encoding,omitempty"`
	Executable bool   `json:"executable,omitempty"`
}
type LibraryRevision struct {
	Revision  string `json:"revision"`
	CreatedAt int64  `json:"createdAt"`
}
type libraryIndexEntry struct {
	Entry     LibraryEntry
	Revisions []LibraryRevisionRecord
}
type LibraryRevisionRecord struct {
	Revision          string
	CreatedAt         int64
	Name, Description string
}
type LibraryReadResult struct {
	Entry     LibraryEntry      `json:"entry"`
	Content   string            `json:"content"`
	Files     []LibraryFile     `json:"files"`
	Revisions []LibraryRevision `json:"revisions"`
}
type LibrarySaveRequest struct {
	ID          string        `json:"skillId"`
	Expected    string        `json:"expectedRevision"`
	Slug        string        `json:"slug"`
	Content     string        `json:"content"`
	Files       []LibraryFile `json:"files"`
	RetainFiles []string      `json:"retainFiles"`
}
type LibraryReceipt struct {
	State             string       `json:"state"`
	Target            string       `json:"target"`
	Entry             LibraryEntry `json:"entry"`
	SessionActivation string       `json:"sessionActivation"`
	NextAction        string       `json:"nextAction"`
}
type LibraryPolicy func(context.Context, string, string, InstallRecord) error

func (a LibraryActor) check() error {
	if a.Profile == "" || a.Authority == nil {
		return fmt.Errorf("forbidden: a skill library profile is needed")
	}
	return a.Authority()
}
func (e LibraryEntry) visible(a LibraryActor) bool {
	return !e.Removed && (e.Owner == nil || e.Shared || *e.Owner == a.Profile)
}
func (e LibraryEntry) editable(a LibraryActor) bool {
	return !e.Removed && ((e.Owner == nil && a.Admin) || (e.Owner != nil && *e.Owner == a.Profile))
}
func (e LibraryEntry) project(a LibraryActor) LibraryEntry {
	e.CanEdit = e.editable(a)
	e.OwnerLabel = "Team"
	if e.Owner != nil {
		e.OwnerLabel = *e.Owner
	}
	return e
}
func (e LibraryEntry) receipt(a LibraryActor, status string) LibraryReceipt {
	target := "personal"
	if e.Owner == nil || e.Shared {
		target = "team"
	}
	return LibraryReceipt{State: status, Target: target, Entry: e.project(a), SessionActivation: "new-sessions", NextAction: "Attach an exact revision to a session to activate it on the next turn."}
}

func (l Library) index() (map[string]libraryIndexEntry, error) {
	db := make(map[string]libraryIndexEntry)
	if l.Root == "" {
		return nil, fmt.Errorf("skill library unavailable")
	}
	f, err := os.Open(filepath.Join(l.Root, "index.json"))
	if errors.Is(err, os.ErrNotExist) {
		return db, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, (8<<20)+1))
	if err != nil || len(raw) > 8<<20 || json.Unmarshal(raw, &db) != nil || db == nil {
		return nil, fmt.Errorf("skill library index unavailable")
	}
	return db, nil
}
func (l Library) saveIndex(ctx context.Context, a LibraryActor, db map[string]libraryIndexEntry) error {
	raw, err := json.Marshal(db)
	if err != nil || len(raw) > 8<<20 {
		return fmt.Errorf("skill library index exceeds limit")
	}
	f, err := os.CreateTemp(l.Root, ".index-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := a.check(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(l.Root, "index.json"))
}
func (l Library) revisionDir(id, revision string) (string, error) {
	if !librarySkillID.MatchString(id) || !libraryDigest.MatchString(revision) {
		return "", fmt.Errorf("invalid skill library revision reference")
	}
	return filepath.Join(l.Root, "bundles", id, revision), nil
}

func (l Library) List(a LibraryActor, scope string) ([]LibraryEntry, error) {
	libraryLock.Lock()
	defer libraryLock.Unlock()
	if err := a.check(); err != nil {
		return nil, err
	}
	db, err := l.index()
	if err != nil {
		return nil, err
	}
	out := make([]LibraryEntry, 0)
	for _, r := range db {
		e := r.Entry
		if !e.visible(a) {
			continue
		}
		mine := e.Owner != nil && *e.Owner == a.Profile
		if (scope == "mine" && !mine) || (scope == "team" && e.Owner != nil && !e.Shared) {
			continue
		}
		out = append(out, e.project(a))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Slug == out[j].Slug {
			return out[i].ID < out[j].ID
		}
		return out[i].Slug < out[j].Slug
	})
	return out, nil
}

func (l Library) Read(a LibraryActor, id, revision string) (LibraryReadResult, error) {
	libraryLock.Lock()
	defer libraryLock.Unlock()
	if err := a.check(); err != nil {
		return LibraryReadResult{}, err
	}
	return l.read(a, id, revision)
}
func (l Library) read(a LibraryActor, id, revision string) (LibraryReadResult, error) {
	db, err := l.index()
	if err != nil {
		return LibraryReadResult{}, err
	}
	row, ok := db[id]
	if !ok || !row.Entry.visible(a) {
		return LibraryReadResult{}, fmt.Errorf("skill not found")
	}
	tree, rec, err := l.verified(row, revision)
	if err != nil {
		return LibraryReadResult{}, err
	}
	files, err := readLibraryTree(tree)
	if err != nil {
		return LibraryReadResult{}, err
	}
	out := LibraryReadResult{Entry: row.Entry.project(a), Files: []LibraryFile{}, Revisions: []LibraryRevision{}}
	out.Entry.Revision, out.Entry.Name, out.Entry.Description = rec.Revision, rec.Name, rec.Description
	if rec.Revision != row.Entry.Revision {
		out.Entry.CanEdit = false
	}
	for _, rev := range row.Revisions {
		out.Revisions = append(out.Revisions, LibraryRevision{Revision: rev.Revision, CreatedAt: rev.CreatedAt})
	}
	for _, f := range files {
		if f.Path == "SKILL.md" {
			out.Content = f.Content
		} else {
			out.Files = append(out.Files, f)
		}
	}
	return out, nil
}
func (l Library) verified(row libraryIndexEntry, revision string) (string, LibraryRevisionRecord, error) {
	if revision == "" {
		revision = row.Entry.Revision
	}
	for _, r := range row.Revisions {
		if r.Revision != revision {
			continue
		}
		dir, err := l.revisionDir(row.Entry.ID, revision)
		if err != nil {
			return "", r, err
		}
		rec, err := ReadInstallRecord(dir)
		if err != nil || rec.Version != 1 || rec.Digest != revision {
			return "", r, fmt.Errorf("skill provenance cannot be verified")
		}
		if digest, err := SnapshotSkillTree(dir, ""); err != nil || digest != revision {
			return "", r, fmt.Errorf("skill revision bytes changed")
		}
		return dir, r, nil
	}
	return "", LibraryRevisionRecord{}, fmt.Errorf("skill revision not found")
}

func readLibraryTree(dir string) ([]LibraryFile, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var files []LibraryFile
	total := 0
	err = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		if name == LockfileName {
			return nil
		}
		if !d.Type().IsRegular() || len(files) >= 256 || !validLibraryPath(name) {
			return fmt.Errorf("invalid library source tree")
		}
		f, err := root.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, libraryMaxFile+1))
		total += len(b)
		if err != nil || len(b) > libraryMaxFile || total > libraryMaxBundle {
			return fmt.Errorf("invalid library file size")
		}
		file := LibraryFile{Path: name, Content: string(b)}
		if !utf8.Valid(b) {
			if name == "SKILL.md" {
				return fmt.Errorf("invalid skill UTF-8")
			}
			file.Content = base64.StdEncoding.EncodeToString(b)
			file.Encoding = "base64"
		}
		files = append(files, file)
		return nil
	})
	return files, err
}

func validLibraryPath(name string) bool {
	if !relativePattern(name) || len(name) > 512 {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") || strings.EqualFold(part, LockfileName) {
			return false
		}
	}
	return true
}
func writeLibraryTree(dir string, files []LibraryFile) error {
	if len(files) > 256 {
		return fmt.Errorf("invalid skill file count")
	}
	seen := map[string]bool{}
	total := 0
	for _, f := range files {
		key := strings.ToLower(f.Path)
		if !validLibraryPath(f.Path) || seen[key] || (key == "skill.md" && f.Path != "SKILL.md") {
			return fmt.Errorf("invalid or duplicate skill file path")
		}
		seen[key] = true
		data := []byte(f.Content)
		switch f.Encoding {
		case "", "utf8":
			if !utf8.Valid(data) {
				return fmt.Errorf("invalid skill file UTF-8")
			}
		case "base64":
			var err error
			data, err = base64.StdEncoding.Strict().DecodeString(f.Content)
			if err != nil || f.Path == "SKILL.md" {
				return fmt.Errorf("invalid encoded skill file")
			}
		default:
			return fmt.Errorf("invalid skill file encoding")
		}
		total += len(data)
		if len(data) > libraryMaxFile || total > libraryMaxBundle {
			return fmt.Errorf("invalid skill bundle size")
		}
		dest := filepath.Join(dir, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return err
		}
		if err := os.WriteFile(dest, data, 0600); err != nil {
			return err
		}
	}
	if !seen["skill.md"] {
		return fmt.Errorf("invalid skill bundle: SKILL.md is required")
	}
	return nil
}

func (l Library) Save(ctx context.Context, a LibraryActor, r LibrarySaveRequest, policy LibraryPolicy) (LibraryReceipt, error) {
	libraryLock.Lock()
	defer libraryLock.Unlock()
	if err := a.check(); err != nil {
		return LibraryReceipt{}, err
	}
	// Explicit byte retention always binds to the expected previous revision.
	if len(r.RetainFiles) > 0 {
		if r.ID == "" || r.Expected == "" {
			return LibraryReceipt{}, fmt.Errorf("invalid retained file selection")
		}
		prior, err := l.read(a, r.ID, r.Expected)
		if err != nil {
			return LibraryReceipt{}, err
		}
		files := map[string]LibraryFile{}
		for _, f := range prior.Files {
			files[f.Path] = f
		}
		for _, name := range r.RetainFiles {
			f, ok := files[name]
			if !ok {
				return LibraryReceipt{}, fmt.Errorf("invalid retained file selection")
			}
			delete(files, name)
			r.Files = append(r.Files, f)
		}
	}
	return l.publish(ctx, a, r, InstallRecord{Source: "library-authored", Origin: "profile:" + a.Profile}, policy)
}

// ImportVerified loads a stage already verified by the install pipeline, then
// publishes only those same bytes to this profile's library.
func (l Library) ImportVerified(ctx context.Context, a LibraryActor, slug, source string, policy LibraryPolicy) (LibraryReceipt, error) {
	libraryLock.Lock()
	defer libraryLock.Unlock()
	rec, err := ReadInstallRecord(source)
	if err != nil || rec.Version != 1 || rec.Source != "clawhub" {
		return LibraryReceipt{}, fmt.Errorf("invalid skill import provenance")
	}
	files, err := readLibraryTree(source)
	if err != nil {
		return LibraryReceipt{}, err
	}
	r := LibrarySaveRequest{Slug: slug}
	for _, f := range files {
		if f.Path == "SKILL.md" {
			r.Content = f.Content
		} else {
			r.Files = append(r.Files, f)
		}
	}
	return l.publish(ctx, a, r, rec, policy)
}

func (l Library) publish(ctx context.Context, a LibraryActor, r LibrarySaveRequest, origin InstallRecord, policy LibraryPolicy) (LibraryReceipt, error) {
	var zero LibraryReceipt
	if err := a.check(); err != nil {
		return zero, err
	}
	now := time.Now().UnixMilli()
	load := func() (map[string]libraryIndexEntry, libraryIndexEntry, error) {
		db, err := l.index()
		if err != nil {
			return nil, libraryIndexEntry{}, err
		}
		row, exists := db[r.ID]
		if r.ID != "" {
			if !exists || !row.Entry.editable(a) {
				return nil, libraryIndexEntry{}, fmt.Errorf("skill not found or not editable")
			}
			if row.Entry.Revision != r.Expected {
				return nil, libraryIndexEntry{}, fmt.Errorf("invalid request: skill revision conflict")
			}
		} else {
			if len(db) >= 128 {
				return nil, libraryIndexEntry{}, fmt.Errorf("skill library entry limit reached")
			}
			profile := a.Profile
			row.Entry = LibraryEntry{ID: uuid.NewString(), Author: profile, Owner: &profile, Enabled: true, CreatedAt: now}
		}
		for id, e := range db {
			sameOwner := (e.Entry.Owner == nil && row.Entry.Owner == nil) ||
				(e.Entry.Owner != nil && row.Entry.Owner != nil && *e.Entry.Owner == *row.Entry.Owner)
			if id != row.Entry.ID && !e.Entry.Removed && sameOwner && e.Entry.Slug == r.Slug {
				return nil, libraryIndexEntry{}, fmt.Errorf("invalid request: skill slug already exists")
			}
		}
		return db, row, nil
	}
	db, row, err := load()
	if err != nil {
		return zero, err
	}
	if err := os.MkdirAll(l.Root, 0700); err != nil {
		return zero, err
	}
	staging, err := os.MkdirTemp(l.Root, ".bundle-")
	if err != nil {
		return zero, err
	}
	defer os.RemoveAll(staging)
	if !librarySlugName.MatchString(r.Slug) {
		return zero, fmt.Errorf("invalid skill library slug")
	}
	stage := filepath.Join(staging, r.Slug)
	if err := os.Mkdir(stage, 0700); err != nil {
		return zero, err
	}
	files := append([]LibraryFile{{Path: "SKILL.md", Content: r.Content}}, r.Files...)
	if err := writeLibraryTree(stage, files); err != nil {
		return zero, err
	}
	digest, err := SnapshotSkillTree(stage, "")
	if err != nil {
		return zero, err
	}
	if origin.Digest != "" && origin.Digest != digest {
		return zero, fmt.Errorf("invalid verified skill digest")
	}
	mf, err := LoadSkillMD(filepath.Join(stage, "SKILL.md"))
	if err != nil || !LintPaths([]string{filepath.Join(stage, "SKILL.md")}).Valid {
		return zero, fmt.Errorf("invalid skill manifest")
	}
	if row.Entry.Revision == digest && row.Entry.Slug == r.Slug {
		return row.Entry.receipt(a, "unchanged"), nil
	}
	origin.Version, origin.Digest, origin.Trust, origin.Scan = 1, digest, "untrusted", "lint-passed"
	if policy != nil {
		// A policy can wait for an operator; do not block other library
		// operations while it runs. Recheck publication fences afterward.
		policyErr := func() error {
			libraryLock.Unlock()
			defer libraryLock.Lock()
			return policy(ctx, r.Slug, stage, origin)
		}()
		if policyErr != nil {
			return zero, policyErr
		}
		db, row, err = load()
		if err != nil {
			return zero, err
		}
		if checked, err := SnapshotSkillTree(stage, ""); err != nil || checked != digest {
			return zero, fmt.Errorf("staged skill changed during before_install")
		}
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if err := a.check(); err != nil {
		return zero, err
	}
	dest, err := l.revisionDir(row.Entry.ID, digest)
	if err != nil {
		return zero, err
	}
	previous := false
	for _, v := range row.Revisions {
		if v.Revision == digest {
			previous = true
			break
		}
	}
	if !previous {
		if len(row.Revisions) >= libraryMaxRevisions {
			return zero, fmt.Errorf("skill library revision limit reached")
		}
		lock, err := json.Marshal(origin)
		if err != nil {
			return zero, err
		}
		if err := os.WriteFile(filepath.Join(stage, LockfileName), lock, 0600); err != nil {
			return zero, err
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return zero, err
		}
		if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
			return zero, fmt.Errorf("skill revision destination exists")
		}
		if err := os.Rename(stage, dest); err != nil {
			return zero, err
		}
		row.Revisions = append(row.Revisions, LibraryRevisionRecord{Revision: digest, CreatedAt: now, Name: mf.Manifest.Name, Description: mf.Manifest.Description})
	} else if _, _, err := l.verified(row, digest); err != nil {
		return zero, err
	}
	row.Entry.Slug, row.Entry.Revision, row.Entry.UpdatedAt = r.Slug, digest, now
	row.Entry.Name, row.Entry.Description = mf.Manifest.Name, mf.Manifest.Description
	if row.Entry.Name == "" {
		row.Entry.Name = r.Slug
	}
	db[row.Entry.ID] = row
	if err := l.saveIndex(ctx, a, db); err != nil {
		if !previous {
			_ = os.RemoveAll(dest)
		}
		return zero, err
	}
	return row.Entry.receipt(a, "published"), nil
}

func (l Library) Mutate(ctx context.Context, a LibraryActor, id, expected, action, revision string) (LibraryReceipt, error) {
	libraryLock.Lock()
	defer libraryLock.Unlock()
	var zero LibraryReceipt
	if err := a.check(); err != nil {
		return zero, err
	}
	db, err := l.index()
	if err != nil {
		return zero, err
	}
	r, ok := db[id]
	if !ok || !r.Entry.editable(a) {
		return zero, fmt.Errorf("skill not found or not editable")
	}
	if r.Entry.Revision != expected {
		return zero, fmt.Errorf("invalid request: skill revision conflict")
	}
	status := "published"
	switch action {
	case "share":
		r.Entry.Shared = true
	case "unshare":
		if r.Entry.Owner == nil {
			return zero, fmt.Errorf("forbidden: a team skill cannot be made personal")
		}
		r.Entry.Shared = false
	case "transfer":
		if !a.Admin {
			return zero, fmt.Errorf("forbidden: team transfer requires admin")
		}
		for k, row := range db {
			if k != id && row.Entry.Owner == nil && !row.Entry.Removed && row.Entry.Slug == r.Entry.Slug {
				return zero, fmt.Errorf("invalid request: team slug already exists")
			}
		}
		r.Entry.Owner, r.Entry.Shared = nil, true
	case "enable":
		r.Entry.Enabled = true
	case "disable":
		r.Entry.Enabled = false
	case "remove":
		r.Entry.Removed = true
		status = "removed"
	case "rollback":
		_, rev, err := l.verified(r, revision)
		if err != nil {
			return zero, err
		}
		r.Entry.Revision, r.Entry.Description, r.Entry.Name = rev.Revision, rev.Description, rev.Name
	default:
		return zero, fmt.Errorf("invalid skill library mutation")
	}
	r.Entry.UpdatedAt = time.Now().UnixMilli()
	db[id] = r
	if err := l.saveIndex(ctx, a, db); err != nil {
		return zero, err
	}
	return r.Entry.receipt(a, status), nil
}
