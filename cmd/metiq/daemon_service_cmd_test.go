package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"metiq/internal/daemonservice"
)

type fakeDaemonService struct {
	daemonservice.Backend
	spec   daemonservice.Spec
	status daemonservice.Status
	err    error
}

func (f *fakeDaemonService) Install(_ context.Context, s daemonservice.Spec) error {
	f.spec = s
	f.status = daemonservice.Status{State: daemonservice.Stopped, Readiness: "not-applicable"}
	return f.err
}
func (f *fakeDaemonService) Uninstall(context.Context) error {
	f.status = daemonservice.Status{State: daemonservice.NotInstalled, Readiness: "not-applicable"}
	return f.err
}
func (f *fakeDaemonService) Status(context.Context) (daemonservice.Status, error) {
	return f.status, f.err
}

func TestDaemonServiceCLIJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	binary := filepath.Join(home, "Binary With Spaces")
	if err := os.WriteFile(binary, nil, 0700); err != nil {
		t.Fatal(err)
	}
	f := new(fakeDaemonService)
	invoke := func(args ...string) (daemonResult, error) {
		t.Helper()
		var out bytes.Buffer
		err := runDaemonCommand(args, &out, io.Discard, func(string) (daemonservice.Backend, error) { return f, nil })
		dec := json.NewDecoder(&out)
		var r daemonResult
		if jsonErr := dec.Decode(&r); jsonErr != nil {
			t.Fatalf("invalid response (%v): %v", err, jsonErr)
		}
		if jsonErr := dec.Decode(new(any)); jsonErr != io.EOF {
			t.Fatalf("extra stdout: %v", jsonErr)
		}
		return r, err
	}
	args := []string{"register-service", "--json", "--bin", binary}
	if runtime.GOOS == "windows" {
		args = append(args, "--state-home", home, "--bootstrap", filepath.Join(home, "bootstrap.json"), "--service-identity", `NT SERVICE\Metiqd`)
	}
	r, err := invoke(args...)
	if err != nil || !r.OK || r.SchemaVersion != 1 || r.Mode != "service" || r.Operation != "install" || r.Status == nil || r.Status.State != daemonservice.Stopped || f.spec.Binary != binary {
		t.Fatalf("install: %+v err=%v spec=%+v", r, err, f.spec)
	}
	r, err = invoke("--json", "unregister-service")
	if err != nil || !r.OK || r.Operation != "uninstall" || r.Status == nil || r.Status.State != daemonservice.NotInstalled {
		t.Fatalf("uninstall: %+v err=%v", r, err)
	}
	f.err = errors.New("supervisor unavailable")
	r, err = invoke("status", "--service", "--json")
	if err == nil || r.OK || r.Mode != "service" || r.Status != nil || r.Error != f.err.Error() {
		t.Fatalf("failed status: %+v err=%v", r, err)
	}
}
