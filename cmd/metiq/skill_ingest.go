package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"

	"golang.org/x/term"

	"metiq/internal/plugins/installer"
	"metiq/internal/skills"
)

func runSkillsIngest(args []string) error {
	fs := flag.NewFlagSet("skills ingest", flag.ContinueOnError)
	command, configured := os.LookupEnv(installer.SkillInstallPolicyEnv)
	if configured && command == "" {
		return fmt.Errorf("%s is set but empty", installer.SkillInstallPolicyEnv)
	}
	source := installer.SkillSource{PolicyCommand: command}
	fs.StringVar(&source.Kind, "source", "local", "local, git, marketplace, or clawhub")
	fs.StringVar(&source.Origin, "origin", "", "source directory or credential-free HTTPS URL")
	fs.StringVar(&source.Name, "name", "", "skill directory or registry slug")
	fs.StringVar(&source.Revision, "revision", "", "pinned Git commit or ClawHub version")
	fs.StringVar(&source.Digest, "sha256", "", "pinned skill tree digest")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || (source.Origin == "" && source.Kind != "clawhub") {
		return fmt.Errorf("a source origin is required, with no positional arguments")
	}
	if source.Kind == "clawhub" && source.Origin == "" {
		source.Origin = "https://clawhub.ai"
	}
	root := skills.ManagedSkillsDir()
	if root == "" {
		return fmt.Errorf("managed skills directory unavailable")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd())) {
		ctx = installer.WithSkillWarningAcknowledgement(ctx, func(ctx context.Context, req installer.SkillInstallPolicyRequest, warning string) bool {
			fmt.Fprintf(os.Stderr, "before_install warning for %q (%s, digest %q): %q\n", req.TargetName, req.Operation, req.Provenance.Digest, warning)
			ui := terminalMCPUI{in: os.Stdin, out: os.Stderr}
			answer, err := ui.prompt(ctx, "Acknowledge this warning and continue?", true)
			return err == nil && answer == "yes"
		})
	}
	record, err := installer.InstallSkill(ctx, source, root)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(record)
}
