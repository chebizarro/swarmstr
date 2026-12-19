package daemonservice

import (
	"slices"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

func TestSCMPathsWithSpaces(t *testing.T) {
	s := fixtureSpec(`C:\Service Home`)
	s.StateHome = `C:\State Home`
	args, err := windowsServiceArgs(s)
	if err != nil {
		t.Fatal(err)
	}
	escaped := make([]string, len(args))
	for i, arg := range args {
		escaped[i] = syscall.EscapeArg(arg)
	}
	decoded, err := windows.DecomposeCommandLine(strings.Join(escaped, " "))
	if err != nil || !slices.Equal(decoded, args) {
		t.Fatalf("SCM argv=%q, want %q; %v", decoded, args, err)
	}
}
