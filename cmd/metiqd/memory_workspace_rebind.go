package main

import (
	"errors"
	"flag"
	"os"
	"strings"

	"metiq/internal/daemonservice"
	"metiq/internal/memory"
)

func rebindMemoryWorkspace(args []string) error {
	fs := flag.NewFlagSet("workspace-rebind", flag.ContinueOnError)
	agent := fs.String("agent", "", "explicit per-agent workspace slot (omit for the shared slot)")
	id := fs.String("id", "", "existing workspace ID")
	path := fs.String("path", "", "absolute path to the moved workspace directory")
	reason := fs.String("reason", "", "reason for the rebind (recorded in daemon state)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 || *id == "" || *path == "" || strings.TrimSpace(*reason) == "" {
		return errors.New("usage: metiqd workspace-rebind --id ID --path ABS_DIR --reason REASON [--agent AGENT_ID]")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir := daemonservice.StateDir(home)
	release, err := daemonservice.LockState(dir)
	if err != nil {
		return err
	}
	defer release()
	return memory.NewWorkspaceIdentities(dir).Rebind(strings.TrimSpace(*agent), *id, *path, *reason)
}
