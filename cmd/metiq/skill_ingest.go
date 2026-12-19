package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"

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
	record, err := installer.InstallSkill(ctx, source, root)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(record)
}
