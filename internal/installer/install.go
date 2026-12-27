// Package installer stages verified CLI/daemon pairs and manages their active
// generation. It has no onboarding or configuration migration authority.
package installer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"metiq/internal/daemonservice"
	"metiq/internal/installlayout"
	"metiq/internal/releasetrust"
)

type Service interface {
	Status(context.Context) (daemonservice.Status, error)
	Stop(context.Context) error
	Start(context.Context) error
	Uninstall(context.Context) error
}

type Options struct {
	Prefix, Home string
	DryRun       bool
	Identity     releasetrust.Identity
	// ResolveService returns only the registration bound to this prefix.
	ResolveService func(context.Context, string) (Service, error)
	Health         func(context.Context, Service, string) error
}

type record struct {
	Tag      string
	Previous string
	Team     string // only set for a same-Team signed macOS helper pair
}

const recordName = "generation.json"
const pendingName = "activation.json"

type activation struct {
	Old, Next string
	Running   bool
	Rollback  bool `json:",omitempty"`
}

func Asset(tag string) string {
	ext := ".tar.gz"
	if runtime.GOOS == "windows" {
		ext = ".zip"
	}
	return fmt.Sprintf("metiq-%s-%s-%s%s", tag, runtime.GOOS, runtime.GOARCH, ext)
}

func binary(dir, name string) string { return filepath.Join(dir, installlayout.Binary(name)) }

func (o Options) root() string { return installlayout.Root(o.Prefix) }

func (o Options) locked(hold bool, run func() error) error {
	if o.DryRun {
		return nil
	}
	if !filepath.IsAbs(o.Prefix) || !filepath.IsAbs(o.Home) {
		return errors.New("prefix and home must be absolute")
	}
	if hold {
		unlock, err := daemonservice.LockUpdatePolicy(daemonservice.StateDir(o.Home))
		if err != nil {
			return err
		}
		defer unlock()
		held, err := Hold(o.Home)
		if err != nil {
			return err
		}
		if held {
			return ErrHeld
		}
	}
	if err := mkdirOwned(o.root()); err != nil {
		return err
	}
	unlock, err := daemonservice.LockInstall(o.root())
	if err != nil {
		return err
	}
	defer unlock()
	return run()
}

func mkdirOwned(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode().Perm()&0022 != 0 && runtime.GOOS != "windows" {
		return fmt.Errorf("not a private installation directory: %s", path)
	}
	return nil
}

func loadRecord(dir string) (record, error) {
	var r record
	st, err := os.Lstat(dir)
	if err != nil {
		return r, err
	}
	if !st.IsDir() {
		return r, errors.New("invalid generation directory")
	}
	data, err := os.ReadFile(filepath.Join(dir, recordName))
	if err == nil {
		err = json.Unmarshal(data, &r)
	}
	if err == nil && (!releasetrust.ValidTag(r.Tag) || r.Previous != "" && (!installlayout.ValidGeneration(r.Previous) || filepath.Base(dir) == r.Previous)) {
		err = errors.New("invalid generation record")
	}
	return r, err
}

func (o Options) readManifest(dir, tag string) (releasetrust.Manifest, error) {
	m, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return releasetrust.Manifest{}, err
	}
	s, err := os.ReadFile(filepath.Join(dir, "manifest.json.sig"))
	if err != nil {
		return releasetrust.Manifest{}, err
	}
	return o.Identity.Verify(m, s, tag, "")
}

func (o Options) verifyGeneration(dir string, r record) error {
	if r.Team != "" {
		return verifyHelpers(dir, r.Team, o.Identity)
	}
	m, err := o.readManifest(dir, r.Tag)
	if err != nil {
		return err
	}
	asset := Asset(r.Tag)
	if err := m.VerifyAsset(dir, asset, runtime.GOOS, runtime.GOARCH, "cli-daemon"); err != nil {
		return err
	}
	return readPair(filepath.Join(dir, asset), runtime.GOOS, func(name string, src io.Reader) error {
		path := filepath.Join(dir, name)
		st, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("invalid installed binary %s", name)
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		a, b := sha256.New(), sha256.New()
		if _, err := io.Copy(a, src); err != nil {
			return err
		}
		if _, err := io.Copy(b, f); err != nil {
			return err
		}
		if string(a.Sum(nil)) != string(b.Sum(nil)) {
			return fmt.Errorf("installed binary differs from verified archive: %s", name)
		}
		return nil
	})
}

// InstallArchive consumes files already downloaded by a verified bootstrap
// or Download. It still verifies them with the CLI's compiled-in pins.
func (o Options) InstallArchive(ctx context.Context, src, tag string) error {
	return o.installArchive(ctx, src, tag, false)
}

func (o Options) InstallPackagedArchive(ctx context.Context, src, tag string) error {
	return o.installArchive(ctx, src, tag, true)
}

func (o Options) installArchive(ctx context.Context, src, tag string, packaged bool) error {
	return o.install(ctx, record{Tag: tag}, func(dir string) error {
		asset := Asset(tag)
		for _, name := range []string{"manifest.json", "manifest.json.sig", asset} {
			if err := copyFile(filepath.Join(dir, name), filepath.Join(src, name), 0600); err != nil {
				return err
			}
		}
		m, err := o.readManifest(dir, tag)
		if err != nil {
			return err
		}
		if err := m.VerifyAsset(dir, asset, runtime.GOOS, runtime.GOARCH, "cli-daemon"); err != nil {
			return err
		}
		return extractPair(filepath.Join(dir, asset), dir, runtime.GOOS)
	}, packaged)
}

// Rollback activates only the protected, locally retained and reverified pair.
func (o Options) Rollback(ctx context.Context) error {
	return o.install(ctx, record{}, nil, false)
}

func (o Options) install(ctx context.Context, candidate record, stage func(string) error, packaged bool) error {
	rollback := stage == nil
	if !rollback && !releasetrust.ValidTag(candidate.Tag) {
		return errors.New("invalid release tag")
	}
	return o.locked(true, func() error {
		if err := o.recoverActivation(context.WithoutCancel(ctx)); err != nil {
			return err
		}
		active, err := installlayout.Active(o.Prefix)
		if err != nil {
			return err
		}
		var installed record
		if active != "" {
			installed, err = loadRecord(filepath.Join(o.root(), active))
			if err != nil {
				return err
			}
			if err = o.verifyGeneration(filepath.Join(o.root(), active), installed); err != nil {
				return fmt.Errorf("active generation: %w", err)
			}
			if packaged && candidate.Tag == installed.Tag {
				return nil
			}
			if packaged && installed.Previous != "" {
				previous, err := loadRecord(filepath.Join(o.root(), installed.Previous))
				if err != nil {
					return err
				}
				if candidate.Tag == previous.Tag {
					// The user explicitly restored the older generation. Relaunching
					// the same desktop bundle must not silently undo that choice.
					return nil
				}
			}
		}
		if rollback {
			if !installlayout.ValidGeneration(installed.Previous) || installed.Previous == active {
				return errors.New("no previous generation retained")
			}
			src := filepath.Join(o.root(), installed.Previous)
			candidate, err = loadRecord(src)
			if err != nil {
				return err
			}
			if err := (releasetrust.Manifest{Tag: candidate.Tag}).CheckLocalRollback(installed.Tag, candidate.Tag); err != nil {
				return err
			}
			if err := o.verifyGeneration(src, candidate); err != nil {
				return err
			}
			stage = func(dir string) error {
				for _, name := range []string{"metiq", "metiqd"} {
					if err := copyFile(binary(dir, name), binary(src, name), 0755); err != nil {
						return err
					}
				}
				if candidate.Team == "" {
					for _, name := range []string{"manifest.json", "manifest.json.sig", Asset(candidate.Tag)} {
						if err := copyFile(filepath.Join(dir, name), filepath.Join(src, name), 0600); err != nil {
							return err
						}
					}
				}
				return o.verifyGeneration(dir, candidate)
			}
		} else if err := (releasetrust.Manifest{Tag: candidate.Tag}).CheckUpgrade(installed.Tag); err != nil {
			if packaged && installed.Tag != "" {
				// App older than CLI: keep the newer installed generation.
				return nil
			}
			return err
		}
		dir, err := os.MkdirTemp(o.root(), "gen-")
		if err != nil {
			return err
		}
		keep := false
		defer func() {
			if !keep {
				_ = os.RemoveAll(dir)
			}
		}()
		if err := stage(dir); err != nil {
			return err
		}
		if installed.Tag == candidate.Tag {
			return nil
		}
		if err := checkPair(ctx, dir, candidate.Tag); err != nil {
			return err
		}
		candidate.Previous = active
		data, err := json.Marshal(candidate)
		if err != nil {
			return err
		}
		if err := atomicWrite(dir, recordName, data); err != nil {
			return err
		}
		undoLaunchers, err := o.launchers(dir, active != "")
		if err != nil {
			return err
		}
		defer func() {
			if !keep {
				undoLaunchers()
			}
		}()
		if err := o.activate(ctx, active, filepath.Base(dir), installed, candidate, rollback); err != nil {
			// Never delete a generation still referenced after a failed rollback.
			current, readErr := installlayout.Active(o.Prefix)
			_, pending := os.Lstat(filepath.Join(o.root(), pendingName))
			keep = readErr != nil || current == filepath.Base(dir) || !errors.Is(pending, os.ErrNotExist)
			return err
		}
		keep = true
		if installed.Previous != "" {
			return o.removeGeneration(installed.Previous)
		}
		return nil
	})
}

func checkPair(ctx context.Context, dir, tag string) error {
	for _, item := range []struct{ name, arg string }{{"metiq", "version"}, {"metiqd", "--version"}} {
		args := []string{item.arg}
		if item.name == "metiq" {
			args = []string{"--no-color", item.arg}
		}
		out, err := exec.CommandContext(ctx, binary(dir, item.name), args...).Output()
		if err != nil {
			return fmt.Errorf("cannot run %s: %w", item.name, err)
		}
		fields := strings.Fields(strings.Replace(string(out), "metiq version ", "metiq ", 1))
		if len(fields) < 2 || fields[0] != item.name || "v"+strings.TrimPrefix(fields[1], "v") != tag {
			return fmt.Errorf("%s does not identify itself as %s", item.name, tag)
		}
	}
	return nil
}

func (o Options) switchTo(gen string) error {
	p := filepath.Join(o.root(), "active")
	if gen == "" {
		return os.Remove(p)
	}
	if runtime.GOOS == "windows" {
		return atomicWrite(o.root(), "active", []byte(gen))
	}
	tmp, err := os.MkdirTemp(o.root(), ".activate-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	link := filepath.Join(tmp, "active")
	if err := os.Symlink(gen, link); err != nil {
		return err
	}
	return replace(link, p)
}

func (o Options) service(ctx context.Context) (Service, error) {
	if o.ResolveService == nil {
		return nil, nil
	}
	return o.ResolveService(ctx, installlayout.Launcher(o.Prefix, "metiqd"))
}

func (o Options) activate(ctx context.Context, old, next string, oldRecord, nextRecord record, rollback bool) error {
	svc, err := o.service(ctx)
	if err != nil {
		return err
	}
	running := false
	if svc != nil {
		st, err := svc.Status(ctx)
		if err != nil {
			return err
		}
		if st.State == daemonservice.Starting || st.State == "stopping" {
			return errors.New("service transition already in progress")
		}
		running = st.State == daemonservice.Running
	}
	pending := activation{Old: old, Next: next, Running: running, Rollback: rollback}
	data, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	if err := atomicWrite(o.root(), pendingName, data); err != nil {
		return err
	}
	clear := func() error { return os.Remove(filepath.Join(o.root(), pendingName)) }
	if running {
		if err := svc.Stop(ctx); err != nil {
			return errors.Join(err, clear())
		}
	}
	if err := o.switchTo(next); err != nil {
		return errors.Join(err, o.restore(context.WithoutCancel(ctx), pending, svc, oldRecord, nextRecord))
	}
	if running {
		if err := o.startHealthy(ctx, svc, nextRecord.Tag); err != nil {
			if rollbackErr := o.restore(context.WithoutCancel(ctx), pending, svc, oldRecord, nextRecord); rollbackErr != nil {
				return errors.Join(err, fmt.Errorf("rollback incomplete: %w", rollbackErr))
			}
			return fmt.Errorf("activation failed; restored previous generation: %w", err)
		}
	}
	return clear()
}

func (o Options) startHealthy(ctx context.Context, svc Service, tag string) error {
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	if o.Health != nil {
		if err := clearServiceReady(o.Home); err != nil {
			return err
		}
	}
	if err := svc.Start(ctx); err != nil {
		return err
	}
	if o.Health != nil {
		return o.Health(ctx, svc, tag)
	}
	return nil
}

func (o Options) recoverActivation(ctx context.Context) error {
	data, err := os.ReadFile(filepath.Join(o.root(), pendingName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var p activation
	if err := json.Unmarshal(data, &p); err != nil || !installlayout.ValidGeneration(p.Next) ||
		(p.Old != "" && !installlayout.ValidGeneration(p.Old)) || p.Next == p.Old {
		return errors.New("invalid interrupted activation record")
	}
	next, err := loadRecord(filepath.Join(o.root(), p.Next))
	if err != nil || next.Previous != p.Old {
		return errors.New("invalid interrupted candidate generation")
	}
	var old record
	if p.Old != "" {
		old, err = loadRecord(filepath.Join(o.root(), p.Old))
		if err != nil {
			return err
		}
	}
	svc, err := o.service(ctx)
	if err != nil {
		return err
	}
	if err := o.restore(ctx, p, svc, old, next); err != nil {
		return err
	}
	return o.removeGeneration(p.Next)
}

func (o Options) restore(ctx context.Context, p activation, svc Service, old, next record) error {
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	current, err := installlayout.Active(o.Prefix)
	if err != nil {
		return err
	}
	if current != p.Next && current != p.Old {
		return errors.New("active generation does not match interrupted transaction")
	}
	if p.Old != "" {
		if err := o.verifyGeneration(filepath.Join(o.root(), p.Old), old); err != nil {
			return fmt.Errorf("rollback verification: %w", err)
		}
		var err error
		if p.Rollback {
			// Failure while explicitly activating the retained older pair:
			// restore the verified newer pair that was active before it.
			err = (releasetrust.Manifest{Tag: old.Tag}).CheckUpgrade(next.Tag)
		} else {
			err = (releasetrust.Manifest{Tag: old.Tag}).CheckLocalRollback(next.Tag, old.Tag)
		}
		if err != nil {
			return err
		}
	}
	if p.Running && svc == nil {
		return errors.New("the service registration changed; refusing recovery")
	}
	if current == p.Next {
		if p.Running {
			if err := svc.Stop(ctx); err != nil {
				return err
			}
		}
		if err := o.switchTo(p.Old); err != nil {
			return err
		}
	}
	if p.Running {
		st, err := svc.Status(ctx)
		if err != nil {
			return err
		}
		if st.State != daemonservice.Running {
			if err := o.startHealthy(ctx, svc, old.Tag); err != nil {
				return err
			}
		}
	}
	return os.Remove(filepath.Join(o.root(), pendingName))
}

func (o Options) launchers(dir string, existing bool) (func(), error) {
	var created []string
	cleanup := func() {
		for _, path := range created {
			_ = os.Remove(path)
		}
	}
	for _, name := range []string{"metiq", "metiqd"} {
		file := installlayout.Binary(name)
		path := installlayout.Launcher(o.Prefix, name)
		if _, err := os.Lstat(path); err == nil {
			owned, err := installlayout.OwnedLauncher(o.Prefix, file)
			if err != nil || !owned {
				cleanup()
				return nil, fmt.Errorf("refusing to replace unmanaged launcher %s; move legacy binaries aside first", path)
			}
			continue
		} else if !errors.Is(err, os.ErrNotExist) || existing {
			cleanup()
			return nil, fmt.Errorf("missing or inaccessible managed launcher %s: %w", path, err)
		}
		if err := mkdirOwned(filepath.Dir(path)); err != nil {
			cleanup()
			return nil, err
		}
		var err error
		if runtime.GOOS == "windows" {
			owner := filepath.Join(o.root(), "launcher-"+file)
			err = copyFile(owner, binary(dir, "metiq"), 0755)
			if err == nil {
				created = append(created, owner)
				err = os.Link(owner, path)
			}
		} else {
			err = os.Symlink(filepath.Join("..", ".metiq-install", "active", file), path)
		}
		if err != nil {
			cleanup()
			return nil, err
		}
		created = append(created, path)
	}
	return cleanup, nil
}

func (o Options) removeGeneration(gen string) error {
	dir := filepath.Join(o.root(), gen)
	r, err := loadRecord(dir)
	if err != nil {
		return err
	}
	// Do not recursively remove a published generation: users may have added files.
	for _, name := range []string{installlayout.Binary("metiq"), installlayout.Binary("metiqd"), Asset(r.Tag), "manifest.json", "manifest.json.sig", recordName} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// An otherwise nonempty directory belongs to the user.
	entries, err := os.ReadDir(dir)
	if err == nil && len(entries) == 0 {
		err = os.Remove(dir)
	}
	return err
}

func (o Options) Uninstall(ctx context.Context) error {
	if runtime.GOOS == "windows" && !o.DryRun {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		if err := checkUninstallOrigin(o.Prefix, exe); err != nil {
			return err
		}
	}
	active, err := installlayout.Active(o.Prefix)
	if err != nil || active == "" || o.DryRun {
		return err
	}
	return o.locked(false, func() error {
		if err := o.recoverActivation(context.WithoutCancel(ctx)); err != nil {
			return err
		}
		active, err := installlayout.Active(o.Prefix)
		if err != nil || active == "" {
			return err
		}
		r, err := loadRecord(filepath.Join(o.root(), active))
		if err != nil {
			return err
		}
		for _, name := range []string{"metiq", "metiqd"} {
			owned, err := installlayout.OwnedLauncher(o.Prefix, installlayout.Binary(name))
			if err != nil || !owned {
				return fmt.Errorf("refusing unmanaged launcher %s", name)
			}
		}
		svc, err := o.service(ctx)
		if err != nil {
			return err
		}
		if svc != nil {
			if err := svc.Uninstall(ctx); err != nil {
				return err
			}
		}
		if err := o.switchTo(""); err != nil {
			return err
		}
		for _, name := range []string{"metiq", "metiqd"} {
			if err := os.Remove(installlayout.Launcher(o.Prefix, name)); err != nil {
				return err
			}
			if runtime.GOOS == "windows" {
				if err := os.Remove(filepath.Join(o.root(), "launcher-"+installlayout.Binary(name))); err != nil {
					return err
				}
			}
		}
		if err := o.removeGeneration(active); err != nil {
			return err
		}
		if r.Previous != "" {
			return o.removeGeneration(r.Previous)
		}
		return nil
	})
}

func checkUninstallOrigin(prefix, executable string) error {
	exe, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return err
	}
	for _, root := range []string{installlayout.Root(prefix), filepath.Join(prefix, "bin")} {
		abs, err := filepath.EvalSymlinks(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(abs, exe)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return errors.New("Windows cannot unlink its running executable; run uninstall from an external copy of the verified CLI")
		}
	}
	return nil
}
