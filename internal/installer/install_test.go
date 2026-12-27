package installer

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"metiq/internal/daemonservice"
	"metiq/internal/installlayout"
	"metiq/internal/releasetrust"
)

func TestMain(m *testing.M) {
	// Real child processes exercise the candidate version probe on all targets.
	if name := filepath.Base(os.Args[0]); name == installlayout.Binary("metiq") || name == installlayout.Binary("metiqd") {
		if len(os.Args) == 2 && os.Args[1] == "installer-fixture-hold" {
			fmt.Println("ready")
			_, _ = io.Copy(io.Discard, os.Stdin)
			return
		}
		fmt.Println(strings.TrimSuffix(name, ".exe"), os.Getenv("METIQ_INSTALL_TEST_TAG"))
		return
	}
	os.Exit(m.Run())
}

type fixtureEntry struct {
	name, data string
	link       bool
}

func archiveFixture(t *testing.T, path string, entries ...fixtureEntry) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var add func(fixtureEntry) (io.Writer, error)
	var closeArchive func() error
	if strings.HasSuffix(path, ".zip") {
		z := zip.NewWriter(f)
		closeArchive = z.Close
		add = func(e fixtureEntry) (io.Writer, error) {
			h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
			if e.link {
				h.SetMode(os.ModeSymlink | 0777)
			} else {
				h.SetMode(0755)
			}
			return z.CreateHeader(h)
		}
	} else {
		gz := gzip.NewWriter(f)
		z := tar.NewWriter(gz)
		closeArchive = func() error { return errors.Join(z.Close(), gz.Close()) }
		add = func(e fixtureEntry) (io.Writer, error) {
			h := &tar.Header{Name: e.name, Mode: 0755, Size: int64(len(e.data)), Typeflag: tar.TypeReg}
			if e.link {
				h.Typeflag, h.Linkname, h.Size = tar.TypeSymlink, "../escape", 0
			}
			return z, z.WriteHeader(h)
		}
	}
	for _, e := range entries {
		w, err := add(e)
		if err != nil {
			t.Fatal(err)
		}
		if !e.link {
			if _, err = io.WriteString(w, e.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := closeArchive(); err != nil {
		t.Fatal(err)
	}
}

func TestInstallRejectsUnsafeArchive(t *testing.T) {
	for _, target := range []string{"linux", "windows"} {
		ext := ".tar.gz"
		cli, daemon := "metiq", "metiqd"
		if target == "windows" {
			ext, cli, daemon = ".zip", "metiq.exe", "metiqd.exe"
		}
		for _, tc := range []struct {
			name    string
			entries []fixtureEntry
		}{
			{"traversal", []fixtureEntry{{"../escape", "x", false}, {daemon, "ok", false}}},
			{"symlink", []fixtureEntry{{cli, "", true}, {daemon, "ok", false}}},
			{"duplicate", []fixtureEntry{{cli, "ok", false}, {cli, "ok", false}}},
			{"incomplete", []fixtureEntry{{cli, "ok", false}}},
		} {
			t.Run(target+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "archive"+ext)
				archiveFixture(t, path, tc.entries...)
				if err := extractPair(path, dir, target); err == nil {
					t.Fatal("accepted unsafe archive")
				}
				if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("escape: %v", err)
				}
			})
		}
	}
}

func TestDryRunNoSideEffects(t *testing.T) {
	root := t.TempDir()
	opts := Options{Prefix: filepath.Join(root, "prefix"), Home: filepath.Join(root, "home"), DryRun: true,
		ResolveService: func(context.Context, string) (Service, error) { t.Fatal("dry run inspected service"); return nil, nil }}
	ctx := t.Context()
	if err := opts.Download(ctx, Source{BaseURL: "https://127.0.0.1:1"}); err != nil {
		t.Fatal(err)
	}
	if err := opts.InstallArchive(ctx, "does-not-exist", "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	if err := opts.Uninstall(ctx); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
		t.Fatalf("dry run mutated filesystem: %v %v", files, err)
	}
}

type serviceFixture struct {
	running bool
	starts  []string
	prefix  string
}

func (s *serviceFixture) Status(context.Context) (daemonservice.Status, error) {
	state := daemonservice.Stopped
	if s.running {
		state = daemonservice.Running
	}
	return daemonservice.Status{State: state}, nil
}
func (s *serviceFixture) Stop(context.Context) error      { s.running = false; return nil }
func (s *serviceFixture) Uninstall(context.Context) error { return nil }
func (s *serviceFixture) Start(context.Context) error {
	g, err := installlayout.Active(s.prefix)
	if err != nil {
		return err
	}
	r, err := loadRecord(filepath.Join(installlayout.Root(s.prefix), g))
	if err != nil {
		return err
	}
	s.starts = append(s.starts, r.Tag)
	s.running = true
	return nil
}

// This service stands in for a running supervisor. Stop is called only after
// the installer has durably written its activation record, before switching.
type interruptedActivationService struct{ serviceFixture }

func (*interruptedActivationService) Stop(context.Context) error {
	fmt.Println("ready to stop service")
	_, err := io.Copy(io.Discard, os.Stdin)
	return errors.Join(errors.New("crash checkpoint released without killing installer"), err)
}

func TestActivationCrashChild(t *testing.T) {
	archive := os.Getenv("METIQ_INSTALL_CRASH_ARCHIVE")
	if archive == "" {
		return
	}
	prefix := os.Getenv("METIQ_INSTALL_CRASH_PREFIX")
	svc := &interruptedActivationService{serviceFixture{prefix: prefix, running: true}}
	opts := Options{
		Prefix: prefix,
		Home:   os.Getenv("METIQ_INSTALL_CRASH_HOME"),
		Identity: releasetrust.Identity{RSAKeys: []string{
			os.Getenv("METIQ_INSTALL_CRASH_KEY"),
		}},
		ResolveService: func(context.Context, string) (Service, error) { return svc, nil },
	}
	t.Fatalf("installer survived crash checkpoint: %v", opts.InstallArchive(t.Context(), archive, "v1.0.2"))
}

func TestUpgradeRollbackKeepsConfig(t *testing.T) {
	root := t.TempDir()
	opts := Options{Prefix: filepath.Join(root, "prefix with spaces"), Home: root}
	svc := &serviceFixture{prefix: opts.Prefix}
	opts.ResolveService = func(context.Context, string) (Service, error) { return svc, nil }
	opts.Health = func(context.Context, Service, string) error {
		if svc.starts[len(svc.starts)-1] == "v1.0.2" {
			return errors.New("fixture health failure")
		}
		return nil
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	opts.Identity = releasetrust.Identity{RSAKeys: []string{string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub}))}}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	release := func(tag string) string {
		t.Helper()
		dir := t.TempDir()
		a := Asset(tag)
		path := filepath.Join(dir, a)
		archiveFixture(t, path, fixtureEntry{installlayout.Binary("metiq"), string(data), false}, fixtureEntry{installlayout.Binary("metiqd"), string(data), false})
		payload, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(payload)
		m := releasetrust.Manifest{Schema: 1, Tag: tag, Commit: strings.Repeat("a", 40), Artifacts: []releasetrust.Artifact{
			{Name: a, OS: runtime.GOOS, Arch: runtime.GOARCH, Component: "cli-daemon", Size: int64(len(payload)), SHA256: hex.EncodeToString(digest[:])},
		}}
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.Sum256(raw)
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, h[:])
		if err != nil {
			t.Fatal(err)
		}
		for name, b := range map[string][]byte{"manifest.json": raw, "manifest.json.sig": sig} {
			if err := os.WriteFile(filepath.Join(dir, name), b, 0600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	install := func(tag, dir string) error {
		t.Setenv("METIQ_INSTALL_TEST_TAG", tag)
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		return opts.InstallArchive(ctx, dir, tag)
	}
	if err := daemonservice.CreateInstallDefaults(root); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(daemonservice.StateDir(root), ".env")
	if err := os.WriteFile(config, []byte("user data"), 0600); err != nil {
		t.Fatal(err)
	}
	v1 := release("v1.0.1")
	v2 := release("v1.0.2")
	if err := install("v1.0.1", v1); err != nil {
		t.Fatal(err)
	}
	if err := install("v1.0.1", v1); err != nil {
		t.Fatal(err)
	}
	before, err := installlayout.Active(opts.Prefix)
	if err != nil || before == "" {
		t.Fatalf("active: %s %v", before, err)
	}
	if err := SetHold(root, true); err != nil {
		t.Fatal(err)
	}
	if err := install("v1.0.2", v2); !errors.Is(err, ErrHeld) {
		t.Fatalf("installed through hold: %v", err)
	}
	if err := SetHold(root, false); err != nil {
		t.Fatal(err)
	}
	svc.running = true
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, exe, "-test.run=^TestActivationCrashChild$")
	child.Env = append(os.Environ(), "METIQ_INSTALL_TEST_TAG=v1.0.2",
		"METIQ_INSTALL_CRASH_ARCHIVE="+v2, "METIQ_INSTALL_CRASH_PREFIX="+opts.Prefix,
		"METIQ_INSTALL_CRASH_HOME="+opts.Home, "METIQ_INSTALL_CRASH_KEY="+opts.Identity.RSAKeys[0])
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	ready, readErr := bufio.NewReader(stdout).ReadString('\n')
	killErr := child.Process.Kill()
	waitErr := child.Wait()
	if readErr != nil || strings.TrimSpace(ready) != "ready to stop service" || killErr != nil || waitErr == nil || ctx.Err() != nil {
		t.Fatalf("activation interruption: checkpoint=%q read=%v kill=%v wait=%v context=%v", ready, readErr, killErr, waitErr, ctx.Err())
	}
	journal := filepath.Join(opts.root(), pendingName)
	if _, err := os.Stat(journal); err != nil {
		t.Fatalf("activation journal missing after crash: %v", err)
	}
	if got, err := installlayout.Active(opts.Prefix); err != nil || got != before {
		t.Fatalf("activation crash changed active generation: %q: %v", got, err)
	}
	if err := install("v1.0.2", v2); err == nil || !strings.Contains(err.Error(), "restored previous generation") {
		t.Fatalf("rollback: %v", err)
	}
	if got, _ := installlayout.Active(opts.Prefix); got != before || !svc.running || strings.Join(svc.starts, ",") != "v1.0.2,v1.0.1" {
		t.Fatalf("rollback did not restore active pair and service: %s %v", got, svc.starts)
	}
	opts.Health = nil
	if err := install("v1.0.2", v2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(journal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("activation journal not cleared after retry: %v", err)
	}
	if err := install("v1.0.1", v1); err == nil {
		t.Fatal("accepted downgrade")
	}
	opts.Health = func(_ context.Context, _ Service, tag string) error {
		svc.starts = append(svc.starts, tag)
		if tag == "v1.0.1" {
			return errors.New("retained pair picked up an incompatible live configuration")
		}
		return nil
	}
	if err := opts.Rollback(context.Background()); err == nil || !strings.Contains(err.Error(), "restored previous generation") {
		t.Fatalf("failed rollback did not restore the newer running pair: %v", err)
	}
	opts.Health = nil
	if err := opts.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	rolledBack, err := installlayout.Active(opts.Prefix)
	if err != nil || !svc.running {
		t.Fatalf("rollback active=%q running=%v: %v", rolledBack, svc.running, err)
	}
	if got, err := loadRecord(filepath.Join(opts.root(), rolledBack)); err != nil || got.Tag != "v1.0.1" {
		t.Fatalf("wrong retained generation activated: %+v: %v", got, err)
	}
	if err := opts.InstallPackagedArchive(context.Background(), v2, "v1.0.2"); err != nil {
		t.Fatal(err)
	}
	if got, err := installlayout.Active(opts.Prefix); err != nil || got != rolledBack {
		t.Fatalf("relaunching the newer desktop undid explicit rollback: %q: %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(opts.Prefix, "bin", "user-added"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := opts.Uninstall(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(opts.Prefix, "bin", "user-added")); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(config)
	if err != nil || string(got) != "user data" {
		t.Fatalf("config altered: %q %v", got, err)
	}
}
