package daemonservice

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestLaunchdXPCProxyIsStartingNotRunning(t *testing.T) {
	d := launchd{home: t.TempDir(), domain: "gui/501"}
	if err := os.MkdirAll(filepath.Dir(d.path()), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.path(), []byte("<!-- "+marker+" -->\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.run = func(_ context.Context, command string, args ...string) (string, error) {
		if command != "/bin/launchctl" || len(args) != 2 || args[0] != "print" || args[1] != d.target() {
			t.Fatalf("unexpected call: %s %v", command, args)
		}
		return "\tpath = " + d.path() + "\n\tstate = xpcproxy\n\tpid = 123\n", nil
	}
	got, err := d.Status(t.Context())
	if err != nil || got != (Status{State: Starting, Readiness: "unknown", PID: 123}) {
		t.Fatalf("Status = %+v, %v; want starting with unknown readiness", got, err)
	}
}
