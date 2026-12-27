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

func (f *fakeDaemonService) Start(context.Context) error { return f.err }

func TestDaemonUserTaskLimitedTokenReceipt(t *testing.T) {
	var out bytes.Buffer
	backend := &fakeDaemonService{err: daemonservice.ErrUserTaskNeedsLimitedToken}
	err := runDaemonCommand([]string{"--json", "--user-task", "start"}, &out, io.Discard, nil,
		func(string) (daemonservice.Backend, error) { return backend, nil })
	var result daemonResult
	if jsonErr := json.Unmarshal(out.Bytes(), &result); jsonErr != nil || !errors.Is(err, backend.err) ||
		result.OK || result.Mode != "user-task" || result.Operation != "start" || result.Status != nil ||
		result.ErrorCode != "user-task-needs-limited-token" {
		t.Fatalf("want machine-readable pre-dispatch refusal, got %s, err=%v", out.String(), err)
	}
}

func TestDaemonUserTaskCLIJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	bin := filepath.Join(home, "metiqd.exe")
	if err := os.WriteFile(bin, nil, 0700); err != nil {
		t.Fatal(err)
	}
	f := new(fakeDaemonService)
	for _, tt := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"install", "--user-task", "--autostart", "--bin", bin}, true},
		{[]string{"--user-task", "uninstall"}, true},
		{[]string{"status", "--user-task", "--service"}, false},
		{[]string{"install", "--user-task", "--state-home", home}, false},
		{[]string{"start", "--user-task", "--", "--gateway-ws-addr", "0.0.0.0:8788"}, false},
	} {
		var out bytes.Buffer
		called := false
		err := runDaemonCommand(append([]string{"--json"}, tt.args...), &out, io.Discard,
			func(string) (daemonservice.Backend, error) { t.Fatal("user task selected SCM"); return nil, nil },
			func(h string) (daemonservice.Backend, error) {
				called = true
				if h != home {
					t.Fatal("incorrect profile home")
				}
				return f, nil
			})
		var result daemonResult
		if jsonErr := json.Unmarshal(out.Bytes(), &result); jsonErr != nil || result.Mode != "user-task" ||
			result.OK != tt.ok || called != tt.ok || (err == nil) != tt.ok {
			t.Fatalf("%v: %s, err: %v, called: %v", tt.args, out.String(), err, called)
		}
	}
	if f.spec.StateHome != "" || !f.spec.Autostart || f.spec.Binary != bin || f.spec.Bootstrap != filepath.Join(home, ".metiq", "bootstrap.json") {
		t.Fatalf("unexpected registration: %+v", f.spec)
	}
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
		err := runDaemonCommand(args, &out, io.Discard, func(string) (daemonservice.Backend, error) { return f, nil }, nil)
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
