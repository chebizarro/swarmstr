package installer

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

var teamPattern = regexp.MustCompile(`^[A-Z0-9]{10}$`)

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
	out, err := exec.CommandContext(ctx, "/usr/bin/codesign", "-dv", "--verbose=4", exe).CombinedOutput()
	if err != nil {
		return errors.New("cannot inspect bundled Metiq signature")
	}
	var team string
	for _, line := range strings.Split(string(out), "\n") {
		if value, ok := strings.CutPrefix(line, "TeamIdentifier="); ok {
			team = value
		}
	}
	if err := verifyHelpers(dir, team); err != nil {
		return err
	}
	return o.install(ctx, record{Tag: tag, Team: team}, func(dst string) error {
		for _, name := range []string{"metiq", "metiqd"} {
			if err := copyFile(binary(dst, name), binary(dir, name), 0755); err != nil {
				return err
			}
		}
		return verifyHelpers(dst, team)
	})
}

func verifyHelpers(dir, team string) error {
	if !teamPattern.MatchString(team) {
		return errors.New("bundled Metiq helpers need a Developer ID team")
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
		req := "identifier \"org.metiq.desktop.helpers." + name + "\" and anchor apple generic and certificate leaf[subject.OU] = \"" + team + "\""
		if err := exec.Command("/usr/bin/codesign", "--verify", "--strict", "--all-architectures", "-R="+req, path).Run(); err != nil {
			return errors.New("bundled Metiq helper signature rejected: " + name)
		}
	}
	return nil
}
