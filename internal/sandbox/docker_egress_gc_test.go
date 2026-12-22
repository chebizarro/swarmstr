package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestDockerEgressOwnership(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a Unix fake Docker CLI and process liveness checks")
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	prefix := host + "/" + strconv.Itoa(os.Getuid()) + "/"
	live := prefix + strconv.Itoa(os.Getpid())
	dead := exec.Command("/bin/sh", "-c", "exit 0")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LIVE_OWNER", live)
	t.Setenv("DEAD_OWNER", prefix+strconv.Itoa(dead.Process.Pid))
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	log := filepath.Join(bin, "calls")
	t.Setenv("DOCKER_CALLS", log)
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(`#!/bin/sh
printf '%s\n' "$*" >> "$DOCKER_CALLS"
case "$1 $2" in
  'container ls'|'network ls')
    printf '%s\n' "live $LIVE_OWNER" "foreign other/$DEAD_OWNER" "orphan-$1 $DEAD_OWNER" 'unlabeled '
    ;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}

	if err := collectOrphanedDockerEgress(t.Context()); err != nil {
		t.Fatal(err)
	}
	network, cleanupNetwork, err := createInternalDockerNetwork(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupNetwork()
	cleanupRelay, err := startDockerEgressRelay(t.Context(), network, 8080)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupRelay()

	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(strings.TrimSpace(string(data)), "\n")
	const listFlags = ` ls --no-trunc --filter=label=metiq.sandbox.owner --format={{.ID}} {{.Label "metiq.sandbox.owner"}}`
	wantGC := []string{"container" + listFlags + " --all", "container rm --force orphan-container", "network" + listFlags, "network rm orphan-network"}
	if len(calls) != 6 || !slices.Equal(calls[:4], wantGC) {
		t.Fatalf("unexpected Docker calls: %q", calls)
	}
	label := "--label=metiq.sandbox.owner=" + live
	if calls[4] != "network create --driver=bridge --internal "+label+" "+network {
		t.Errorf("network create arguments: %s", calls[4])
	}
	relay := strings.Fields(calls[5])
	if !slices.Contains(relay, label) || !slices.Contains(relay, "alpine:3@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e") {
		t.Errorf("relay arguments: %s", calls[5])
	}
	workload := (&DockerSandbox{}).dockerRunArgsWithEgress("workload", []string{"true"}, nil, "", &dockerEgressRuntime{network: network})
	if !slices.Contains(workload, label) {
		t.Errorf("workload arguments missing egress owner: %q", workload)
	}
}
