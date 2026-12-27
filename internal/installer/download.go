package installer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"metiq/internal/releasetrust"
)

// Source permits a separately operated HTTPS mirror, not different trust roots.
type Source struct {
	Tag, BaseURL, Repository string
}

func (o Options) Download(ctx context.Context, s Source) error {
	if o.DryRun {
		return nil
	}
	held, err := Hold(o.Home)
	if err != nil {
		return err
	}
	if held {
		return ErrHeld
	}
	if _, err := o.Identity.PublicKeys(); err != nil {
		return err
	}
	tag := s.Tag
	if s.BaseURL != "" && (tag == "" || tag == "latest") {
		return errors.New("a mirror requires an explicit release tag")
	}
	if s.Repository == "" {
		s.Repository = o.Identity.Repository
	}
	if s.Repository != o.Identity.Repository {
		return errors.New("use --base-url and an explicit tag for a release mirror")
	}
	work, err := os.MkdirTemp("", "metiq-download-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	if tag == "" || tag == "latest" {
		p := filepath.Join(work, "latest.json")
		if err := fetch(ctx, "https://api.github.com/repos/"+s.Repository+"/releases/latest", p, 1<<20); err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		var latest struct {
			Tag string `json:"tag_name"`
		}
		if err := json.Unmarshal(data, &latest); err != nil {
			return err
		}
		tag = latest.Tag
	}
	base := strings.TrimRight(s.BaseURL, "/")
	if base == "" {
		base = o.Identity.ReleasesURL() + "/download/" + tag
	}
	if err := o.fetchRelease(ctx, work, base, tag, Asset(tag)); err != nil {
		return err
	}
	return o.InstallArchive(ctx, work, tag)
}

func (o Options) fetchRelease(ctx context.Context, work, base, tag, asset string) error {
	if !releasetrust.ValidTag(tag) {
		return errors.New("invalid release tag")
	}
	for _, meta := range []string{"manifest.json", "manifest.json.sig"} {
		if err := fetch(ctx, base+"/"+meta, filepath.Join(work, meta), 1<<20); err != nil {
			return err
		}
	}
	m, err := o.readManifest(work, tag)
	if err != nil {
		return err
	}
	for _, a := range m.Artifacts {
		if a.Name == asset {
			return fetch(ctx, base+"/"+asset, filepath.Join(work, asset), a.Size)
		}
	}
	return fmt.Errorf("incomplete release: missing %s", asset)
}

func fetch(ctx context.Context, from, dest string, size int64) error {
	u, err := url.Parse(from)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return errors.New("downloads require an HTTPS asset URL")
	}
	args := []string{"-q", "--proto", "=https", "--proto-redir", "=https", "--tlsv1.2",
		"--fail", "--silent", "--show-error", "--location", "--max-redirs", "5", "--connect-timeout", "15",
		"--max-time", "1200", "--max-filesize", strconv.FormatInt(size, 10), "--output", dest}
	if ca := os.Getenv("CURL_CA_BUNDLE"); ca != "" {
		args = append(args, "--cacert", ca)
	}
	cmd := exec.CommandContext(ctx, "curl", append(args, "--", from)...)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("download %s: %w", u.Path, err)
	}
	return nil
}
