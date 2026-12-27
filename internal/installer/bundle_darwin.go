package installer

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"

	"metiq/internal/releasetrust"
)

var teamPattern = regexp.MustCompile(`^[A-Z0-9]{10}$`)
var helperPrefixPattern = regexp.MustCompile(`^[a-zA-Z0-9.-]+$`)

func (o Options) InstallBundle(ctx context.Context, tag string) error {
	if o.DryRun {
		return nil
	}
	if _, err := o.Identity.PublicKeys(); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir := filepath.Dir(exe)
	if filepath.Base(exe) != "metiq" || filepath.Base(dir) != "Helpers" || filepath.Base(filepath.Dir(dir)) != "Contents" {
		return errors.New("self-install must run from the application's Contents/Helpers/metiq")
	}
	team := o.Identity.MacOSTeamID
	if err := verifyHelpers(dir, team, o.Identity); err != nil {
		return err
	}
	return o.install(ctx, record{Tag: tag, Team: team}, func(dst string) error {
		for _, name := range []string{"metiq", "metiqd"} {
			if err := copyFile(binary(dst, name), binary(dir, name), 0755); err != nil {
				return err
			}
		}
		return verifyHelpers(dst, team, o.Identity)
	}, true)
}

func verifyHelpers(dir, team string, identity releasetrust.Identity) error {
	prefix := identity.MacOSHelperIdentifierPrefix
	if team != identity.MacOSTeamID || !teamPattern.MatchString(team) || !helperPrefixPattern.MatchString(prefix) {
		return errors.New("bundled Metiq helpers need a pinned Developer ID team and identifier prefix")
	}
	for _, name := range []string{"metiq", "metiqd"} {
		path := binary(dir, name)
		st, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			return errors.New("invalid signed bundle helper")
		}
		req := "identifier \"" + prefix + "." + name + "\" and anchor apple generic and certificate leaf[field.1.2.840.113635.100.6.1.13] exists and certificate leaf[subject.OU] = \"" + team + "\""
		if err := exec.Command("/usr/bin/codesign", "--verify", "--strict", "--all-architectures", "-R="+req, path).Run(); err != nil {
			return errors.New("bundled Metiq helper signature rejected: " + name)
		}
	}
	return nil
}
