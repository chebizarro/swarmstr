package installer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"metiq/internal/skills"
)

var skillToken = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
var skillCommit = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
var skillDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

// SkillSource pins the selected tree independently of the transport.
type SkillSource struct {
	Kind, Origin, Name, Revision, Digest string
	MirrorDir                            string // optional operator-managed mirror of the exact ClawHub release
	PolicyCommand                        string // optional operator-configured before_install executable
	// Verify is an optional managed pre-activation policy. Errors deny activation.
	Verify func(context.Context, skills.InstallRecord) error
}

// InstallSkill never replaces an active skill. Only a fully verified tree and
// its lockfile are published, together, via same-directory rename.
func InstallSkill(ctx context.Context, source SkillSource, root string) (skills.InstallRecord, error) {
	var result skills.InstallRecord
	if !skillToken.MatchString(source.Name) || !skillDigest.MatchString(source.Digest) {
		return result, fmt.Errorf("skill name and pinned lowercase SHA-256 tree digest are required")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return result, err
	}
	tmp, err := os.MkdirTemp(root, ".metiq-parity-agent=w3-skills-mcp-")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(tmp)
	stage := filepath.Join(tmp, "verified", source.Name)
	if err := os.MkdirAll(stage, 0700); err != nil {
		return result, err
	}
	dir, origin, revision, err := materializeSkill(ctx, source, tmp)
	if err != nil {
		return result, err
	}
	digest, err := skills.SnapshotSkillTree(dir, stage)
	if err != nil {
		return result, err
	}
	if digest != source.Digest {
		return result, fmt.Errorf("skill tree digest does not match pin")
	}
	skillPath := filepath.Join(stage, "SKILL.md")
	skill, err := skills.LoadSkillMD(skillPath)
	if err != nil {
		return result, err
	}
	if skill.SkillKey != source.Name {
		return result, fmt.Errorf("skill key does not match requested name")
	}
	if scan := skills.LintPaths([]string{skillPath}); !scan.Valid || len(scan.Reports) != 1 {
		return result, fmt.Errorf("skill lint verification failed")
	}
	result = skills.InstallRecord{Version: 1, Source: source.Kind, Origin: origin, Revision: revision, Digest: digest, Trust: "untrusted", Scan: "lint-passed"}
	if source.PolicyCommand != "" {
		if err := CheckSkillInstallPolicy(ctx, source.PolicyCommand, SkillInstallPolicyRequest{TargetName: source.Name, SourcePath: stage, Operation: "ingest", Provenance: result}); err != nil {
			return skills.InstallRecord{}, err
		}
		// An approval only applies to the pinned bytes already scanned.
		if got, err := skills.SnapshotSkillTree(stage, ""); err != nil || got != digest {
			return skills.InstallRecord{}, fmt.Errorf("staged skill changed during verification")
		}
	}
	if source.Verify != nil {
		if err := source.Verify(ctx, result); err != nil {
			return skills.InstallRecord{}, fmt.Errorf("before_install denied skill: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return skills.InstallRecord{}, err
	}
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return skills.InstallRecord{}, err
	}
	if err := os.WriteFile(filepath.Join(stage, skills.LockfileName), append(data, '\n'), 0600); err != nil {
		return skills.InstallRecord{}, err
	}
	dest := filepath.Join(root, source.Name)
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		return skills.InstallRecord{}, fmt.Errorf("skill destination already exists or cannot be verified")
	}
	if err := os.Rename(stage, dest); err != nil {
		return skills.InstallRecord{}, err
	}
	return result, nil
}

func materializeSkill(ctx context.Context, s SkillSource, tmp string) (dir, origin, revision string, err error) {
	switch s.Kind {
	case "local":
		dir, err = filepath.Abs(s.Origin)
		return dir, dir, "", err
	case "git":
		dir, origin, err = pinnedGitSkill(ctx, tmp, s.Origin, s.Revision)
		return dir, origin, s.Revision, err
	case "marketplace":
		return marketplaceSkill(ctx, tmp, s)
	case "clawhub":
		if s.MirrorDir != "" {
			origin, err := publicSkillOrigin(s.Origin)
			if err != nil || !filepath.IsAbs(s.MirrorDir) || !skillToken.MatchString(s.Revision) || strings.EqualFold(s.Revision, "latest") {
				return "", "", "", fmt.Errorf("invalid pinned ClawHub mirror")
			}
			return s.MirrorDir, origin.String() + "#" + s.Name, s.Revision, nil
		}
		return NewClawHubClient(s.Origin, nil).stageSkill(ctx, tmp, s.Name, s.Revision)
	default:
		return "", "", "", fmt.Errorf("unsupported skill source %q", s.Kind)
	}
}

func publicSkillOrigin(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("skill source requires credential-free HTTPS URL")
	}
	return u, nil
}

func pinnedGitSkill(ctx context.Context, tmp, repo, revision string) (string, string, error) {
	u, err := publicSkillOrigin(repo)
	if err != nil {
		return "", "", err
	}
	if !skillCommit.MatchString(revision) {
		return "", "", fmt.Errorf("Git skill requires a full commit ID")
	}
	checkout := filepath.Join(tmp, "git")
	if err := os.Mkdir(checkout, 0700); err != nil {
		return "", "", err
	}
	filename := filepath.Join(tmp, "git.zip")
	commands := [][]string{{"init", "--quiet", "--template="}, {"-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "http.followRedirects=false", "fetch", "--no-tags", "--depth=1", u.String(), revision}, {"archive", "--format=zip", "--output=" + filename, revision}}
	for _, args := range commands {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = checkout
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + tmp, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0"}
		if err := cmd.Run(); err != nil {
			return "", "", fmt.Errorf("stage pinned Git skill: %w", err)
		}
	}
	dir := filepath.Join(tmp, "git-tree")
	if err := extractZipLayout(filename, dir, false); err != nil {
		return "", "", err
	}
	return dir, u.String(), nil
}

func marketplaceSkill(ctx context.Context, tmp string, s SkillSource) (string, string, string, error) {
	root, err := os.OpenRoot(s.Origin)
	if err != nil {
		return "", "", "", err
	}
	defer root.Close()
	f, err := root.Open(".claude-plugin/marketplace.json")
	if err != nil {
		return "", "", "", err
	}
	defer f.Close()
	var manifest struct {
		Plugins []struct {
			Name   string
			Source json.RawMessage
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(data) > 1<<20 || json.Unmarshal(data, &manifest) != nil {
		return "", "", "", fmt.Errorf("invalid marketplace manifest")
	}
	var selected json.RawMessage
	for _, plugin := range manifest.Plugins {
		if plugin.Name == s.Name {
			if selected != nil {
				return "", "", "", fmt.Errorf("duplicate marketplace entry")
			}
			selected = plugin.Source
		}
	}
	if selected == nil {
		return "", "", "", fmt.Errorf("marketplace skill not found")
	}
	var relative string
	origin, err := filepath.Abs(s.Origin)
	if err != nil {
		return "", "", "", err
	}
	tree := origin
	revision := ""
	if json.Unmarshal(selected, &relative) != nil {
		var entry struct{ Source, URL, Path, SHA string }
		if json.Unmarshal(selected, &entry) != nil || (entry.Source != "git-subdir" && entry.Source != "url") {
			return "", "", "", fmt.Errorf("unsupported marketplace source")
		}
		revision = s.Revision
		if revision == "" {
			revision = entry.SHA
		}
		if entry.SHA != "" && revision != entry.SHA {
			return "", "", "", fmt.Errorf("marketplace Git pin mismatch")
		}
		var repo string
		tree, repo, err = pinnedGitSkill(ctx, tmp, entry.URL, revision)
		if err != nil {
			return "", "", "", err
		}
		origin += " -> " + repo
		relative = entry.Path
	}
	relative = strings.TrimPrefix(relative, "./")
	if relative == "" {
		relative = "."
	}
	if !filepath.IsLocal(relative) {
		return "", "", "", fmt.Errorf("invalid marketplace skill path")
	}
	real, err := filepath.EvalSymlinks(filepath.Join(tree, relative))
	if err != nil {
		return "", "", "", err
	}
	base, err := filepath.EvalSymlinks(tree)
	if err != nil {
		return "", "", "", err
	}
	rel, err := filepath.Rel(base, real)
	if err != nil || !filepath.IsLocal(rel) {
		return "", "", "", fmt.Errorf("marketplace path escapes source")
	}
	return real, origin, revision, nil
}
