package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/term"

	"metiq/internal/daemonservice"
	"metiq/internal/installer"
	"metiq/internal/installlayout"
	"metiq/internal/releasetrust"
)

func runInstaller(operation string, args []string) error {
	fs := flag.NewFlagSet(operation, flag.ContinueOnError)
	var prefix, source string
	var release installer.Source
	var dry, noService, autostart, reconcile, noOnboard bool
	fs.StringVar(&prefix, "prefix", "", "per-user install prefix (default: current generation's prefix or ~/.local)")
	fs.StringVar(&release.Tag, "version", "", "release tag (default: latest)")
	fs.StringVar(&release.Tag, "tag", "", "release tag (default: latest)")
	fs.StringVar(&release.BaseURL, "base-url", "", "HTTPS release mirror (requires --tag)")
	fs.StringVar(&source, "verified-dir", "", "downloaded release files (verified again against compiled pins)")
	fs.BoolVar(&dry, "dry-run", false, "show the plan without side effects")
	fs.BoolVar(&noService, "no-service", false, "do not register a service during onboarding")
	fs.BoolVar(&noOnboard, "no-onboard", false, "do not run onboarding")
	fs.BoolVar(&autostart, "autostart", false, "offer service registration at login")
	fs.BoolVar(&reconcile, "reconcile-legacy", false, "authorize reconciliation of a recognized legacy systemd registration")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected installer arguments")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if prefix == "" {
		prefix, err = currentInstallPrefix(home)
		if err != nil {
			return err
		}
	}
	prefix, err = filepath.Abs(prefix)
	if err != nil {
		return err
	}
	if dry {
		fmt.Printf("dry run: %s %s on %s/%s; no downloads, writes or service changes\n", operation, prefix, runtime.GOOS, runtime.GOARCH)
		return nil
	}
	opts := installer.Options{Prefix: prefix, Home: home, Identity: releasetrust.PinnedIdentity(),
		ResolveService: func(ctx context.Context, path string) (installer.Service, error) {
			return installerService(ctx, home, path, reconcile && !noService)
		},
		Health: func(ctx context.Context, svc installer.Service, tag string) error {
			return installer.WaitServiceReady(ctx, home, tag, svc)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	if operation == "uninstall" {
		return opts.Uninstall(ctx)
	}
	if operation == "self-install" {
		err := opts.InstallBundle(ctx, "v"+strings.TrimPrefix(version, "v"))
		if errors.Is(err, installer.ErrHeld) {
			printInfo("Bundled helper install skipped: %v", err)
			return nil
		}
		return err
	}
	if operation == "install-release" {
		err = opts.InstallArchive(ctx, source, release.Tag)
	} else {
		if active, readErr := installlayout.Active(prefix); readErr != nil || active == "" {
			return errors.Join(errors.New("no managed CLI generation; install with the signed bootstrap or use the OS package manager"), readErr)
		}
		err = opts.Download(ctx, release)
	}
	if err != nil {
		return err
	}
	if operation != "install-release" {
		return nil
	}
	if err := daemonservice.CreateInstallDefaults(home); err != nil {
		return err
	}
	cli := installlayout.Launcher(prefix, "metiq")
	fmt.Printf("CLI installed at %s. Add its directory to PATH if needed.\n", cli)
	if _, err := os.Lstat(filepath.Join(daemonservice.StateDir(home), "bootstrap.json")); err == nil {
		if reconcile && !noService {
			return runDaemon([]string{"--service", "install", "--reconcile-legacy", "--bin", installlayout.Launcher(prefix, "metiqd")})
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if noOnboard {
		fmt.Printf("Skipping onboarding. Run %q onboard when ready.\n", cli)
		return nil
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Printf("No interactive terminal; run %q onboard when ready.\n", cli)
		return nil
	}
	onboard := []string{"--metiqd", installlayout.Launcher(prefix, "metiqd")}
	if noService {
		onboard = append(onboard, "--no-service")
	} else if autostart {
		onboard = append(onboard, "--install-service")
	}
	return runInteractiveSetup(onboard)
}

func currentInstallPrefix(home string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return "", err
	}
	root := filepath.Dir(filepath.Dir(resolved))
	if filepath.Base(root) == ".metiq-install" && installlayout.ValidGeneration(filepath.Base(filepath.Dir(resolved))) {
		return filepath.Dir(root), nil
	}
	return filepath.Join(home, ".local"), nil
}

func installerService(ctx context.Context, home, path string, reconcile bool) (installer.Service, error) {
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		return nil, nil
	}
	create := daemonservice.New
	if runtime.GOOS == "windows" {
		create = daemonservice.NewUserTask
	}
	b, err := create(home)
	if errors.Is(err, daemonservice.ErrUserTaskHome) {
		return nil, nil // A redirected state home has no current-user task authority.
	}
	if err != nil {
		return nil, err
	}
	return daemonservice.InstallService(ctx, b, path, reconcile)
}
