package daemonservice

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestUserTaskRefusesForeignRegistration(t *testing.T) {
	b := userTask{home: `C:\Users\test`}
	spec := Spec{Binary: `C:\Metiq Desktop\metiqd.exe`, Bootstrap: `C:\Users\test\bootstrap.json`, Config: `C:\Users\test\config.json`, Log: `C:\Users\test\metiqd.log`}
	valid := taskRecord{XML: "existing", Shape: true, Binary: spec.Binary, Directory: filepath.Dir(spec.Binary), Arguments: b.arguments(spec)}
	for name, edit := range map[string]func(*taskRecord){
		"foreign principal or trigger": func(r *taskRecord) { r.Shape = false },
		"foreign executable":           func(r *taskRecord) { r.Binary = `C:\Metiq Desktop\cmd.exe` },
		"relative executable":          func(r *taskRecord) { r.Binary = `metiqd.exe` },
		"relative working directory":   func(r *taskRecord) { r.Directory = "." },
		"relative config":              func(r *taskRecord) { r.Arguments = strings.Replace(r.Arguments, spec.Config, "config.json", 1) },
		"environment expansion": func(r *taskRecord) {
			r.Arguments = strings.Replace(r.Arguments, spec.Config, `C:\%USERNAME%\config.json`, 1)
		},
		"other state home": func(r *taskRecord) {
			r.Arguments = strings.Replace(r.Arguments, `--service-home `+b.home, `--service-home C:\Users\other`, 1)
		},
		"extra arguments": func(r *taskRecord) { r.Arguments += " --gateway-ws-addr=0.0.0.0:8788" },
	} {
		t.Run(name, func(t *testing.T) {
			foreign := valid
			edit(&foreign)
			b.scheduler = func(_ context.Context, req taskRequest) (taskRecord, error) {
				if req.Op != "inspect" {
					t.Fatalf("mutated foreign task: %s", req.Op)
				}
				return foreign, nil
			}
			ctx := context.Background()
			for verb, err := range map[string]error{"install": b.Install(ctx, spec), "start": b.Start(ctx), "stop": b.Stop(ctx), "restart": b.Restart(ctx), "uninstall": b.Uninstall(ctx)} {
				if !errors.Is(err, errForeignTask) {
					t.Errorf("%s: got %v", verb, err)
				}
			}
			if _, err := b.Status(ctx); !errors.Is(err, errForeignTask) {
				t.Errorf("status: got %v", err)
			}
		})
	}
}

func TestUserTaskLaunchToken(t *testing.T) {
	for _, tc := range []struct {
		name     string
		elevated bool
		kind     uint32
		want     bool
	}{
		{"standard user", false, tokenElevationTypeDefault, true},
		{"unsplit elevated user", true, tokenElevationTypeDefault, false},
		{"split elevated token", true, 2, true},
		{"limited token", false, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := userTaskLaunchTokenAllowed(tc.elevated, tc.kind); got != tc.want {
				t.Fatalf("allowed = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestUserTaskLimitedTokenRefusalDoesNotDispatch(t *testing.T) {
	b := userTask{home: t.TempDir(), checkLaunch: func() error { return ErrUserTaskNeedsLimitedToken }}
	spec := Spec{Binary: `C:\Metiq Desktop\metiqd.exe`, Bootstrap: filepath.Join(b.home, "bootstrap.json"), Config: filepath.Join(b.home, "config.json"), Log: filepath.Join(b.home, "metiqd.log")}
	b.scheduler = func(_ context.Context, req taskRequest) (taskRecord, error) {
		if req.Op != "inspect" {
			t.Fatalf("unexpected operation %s", req.Op)
		}
		return taskRecord{XML: "owned", Shape: true, Binary: spec.Binary, Directory: filepath.Dir(spec.Binary), Arguments: b.arguments(spec), State: 3}, nil
	}
	b.awaitWorker = func(context.Context, string, func() error) error {
		t.Fatal("refused operation registered a readiness wait")
		return nil
	}
	for _, op := range []func(context.Context) error{b.Start, b.Restart} {
		if err := op(context.Background()); !errors.Is(err, ErrUserTaskNeedsLimitedToken) {
			t.Fatalf("got %v, want limited-token refusal", err)
		}
	}
	if state, err := b.Status(context.Background()); err != nil || state.State != Stopped {
		t.Fatalf("status after refused start = %+v, %v", state, err)
	}
}

func TestUserTaskStartRequiresReadyWorker(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after int
		result        int64
		readyErr      error
		wantError     string
	}{
		{"disabled", 1, 1, 267011, nil, "disabled"},
		{"no interactive session", 3, 3, 267011, context.DeadlineExceeded, "interactive session"},
		{"queued without worker", 2, 2, 0, context.DeadlineExceeded, "not confirmed"},
		{"running without worker", 3, 4, 0, windows.ERROR_FILE_NOT_FOUND, "not confirmed"},
		{"worker without running task", 3, 3, 0, nil, "not confirmed"},
		{"worker and running task", 3, 4, 0, nil, ""},
		{"already ready", 4, 4, 0, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := userTask{home: t.TempDir()}
			spec := Spec{Binary: `C:\Metiq Desktop\metiqd.exe`, Bootstrap: filepath.Join(b.home, "bootstrap.json"), Config: filepath.Join(b.home, "config.json"), Log: filepath.Join(b.home, "metiqd.log")}
			valid := taskRecord{XML: "owned", Shape: true, Binary: spec.Binary, Directory: filepath.Dir(spec.Binary), Arguments: b.arguments(spec), State: tc.before}
			inspections, starts, confirmations := 0, 0, 0
			b.scheduler = func(_ context.Context, req taskRequest) (taskRecord, error) {
				switch req.Op {
				case "inspect":
					inspections++
					if inspections == 2 {
						valid.State, valid.LastResult = tc.after, tc.result
					}
					return valid, nil
				case "start":
					starts++
					if req.XML != valid.XML {
						t.Fatal("launch not fenced by registration")
					}
				}
				return taskRecord{}, nil
			}
			b.awaitWorker = func(_ context.Context, binary string, launch func() error) error {
				confirmations++
				if binary != spec.Binary {
					t.Fatal("confirmed the wrong binary")
				}
				if err := launch(); err != nil {
					return err
				}
				return tc.readyErr
			}
			err := b.Start(context.Background())
			if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("Start: %v (want %q)", err, tc.wantError)
			}
			wantStarts := 0
			if tc.before == 3 {
				wantStarts = 1
			}
			wantInspections, wantConfirmations := 2, 1
			if tc.before == 1 {
				wantInspections, wantConfirmations = 1, 0
			}
			if inspections != wantInspections || starts != wantStarts || confirmations != wantConfirmations {
				t.Fatalf("inspections=%d starts=%d confirmations=%d", inspections, starts, confirmations)
			}
		})
	}
}

func taskFixtureName(home string) string {
	return "Metiqd-fixture-" + filepath.Base(filepath.Dir(home)) + "-" + filepath.Base(home)
}

func TestMain(m *testing.M) {
	// The scheduled fixture runs this executable directly, with the exact
	// production registration arguments and without inheriting go test's env.
	if len(os.Args) == 11 && os.Args[1] == "--user-task-worker" {
		os.Exit(runTaskFixture(os.Args[8]))
	}
	os.Exit(m.Run())
}

func fixtureEvent(home string) *uint16 {
	name, _ := windows.UTF16PtrFromString(`Global\` + taskFixtureName(home) + "-ready")
	return name
}

func runTaskFixture(home string) int {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	var session uint32
	if err != nil || token.IsElevated() || windows.ProcessIdToSessionId(uint32(os.Getpid()), &session) != nil || session == 0 {
		return 1
	}
	release, err := LockState(StateDir(home))
	if err != nil {
		return 2
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	b := userTask{name: taskFixtureName(home), sid: user.User.Sid.String(), home: home}
	closeWorker, err := b.watchWorker(cancel)
	if err != nil {
		return 3
	}
	defer closeWorker()
	ready, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, fixtureEvent(home))
	if err != nil {
		return 4
	}
	defer windows.CloseHandle(ready)
	if windows.SetEvent(ready) != nil {
		return 5
	}
	<-ctx.Done()
	if ctx.Err() != context.Canceled {
		return 6
	}
	if os.WriteFile(filepath.Join(home, "graceful-exit"), []byte(strconv.Itoa(os.Getpid())), 0600) != nil {
		return 7
	}
	return 0
}

func newSchedulerFixture(t *testing.T) (userTask, Spec) {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	// Never touch the user's Metiq task or profile state.
	home := t.TempDir()
	b := userTask{name: taskFixtureName(home), sid: user.User.Sid.String(), home: home, scheduler: runTaskScheduler}
	t.Logf("isolated Scheduler fixture: %s", b.name)
	source, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	spec := Spec{Binary: filepath.Join(home, "metiqd.exe"), Bootstrap: filepath.Join(home, "bootstrap.json"), Config: filepath.Join(home, "config.json"), Log: filepath.Join(home, "metiqd.log")}
	if err := os.WriteFile(spec.Binary, exe, 0700); err != nil {
		t.Fatal(err)
	}
	return b, spec
}

func TestUserTaskSchedulerRegistration(t *testing.T) {
	if os.Getenv("METIQ_TEST_USER_TASK") == "" {
		t.Skip("requires opt-in to real Windows Task Scheduler")
	}
	b, spec := newSchedulerFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for _, autostart := range []bool{false, true} {
		spec.Autostart = autostart
		if err := b.Install(ctx, spec); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := b.Uninstall(cleanup); err != nil {
				t.Errorf("cleanup %s: %v", b.name, err)
			}
		})
		r, err := b.inspect(ctx)
		if err != nil || r.XML == "" || r.Autostart != autostart || r.State != 3 {
			t.Fatalf("registration: autostart=%v state=%d err=%v", r.Autostart, r.State, err)
		}
		release, err := LockState(StateDir(b.home))
		if err != nil {
			t.Fatal(err)
		}
		err = b.Start(ctx)
		release()
		if !errors.Is(err, ErrStateInUse) {
			t.Fatalf("state conflict: %v", err)
		}
		if err := b.Uninstall(ctx); err != nil {
			t.Fatal(err)
		}
	}
	assertForeignTaskUntouched(t, ctx, b, spec)
}

func TestUserTaskSchedulerLifecycle(t *testing.T) {
	if os.Getenv("METIQ_TEST_USER_TASK") != "1" {
		t.Skip("requires a real, non-elevated Windows interactive session")
	}
	var session uint32
	if windows.GetCurrentProcessToken().IsElevated() || windows.ProcessIdToSessionId(uint32(os.Getpid()), &session) != nil || session == 0 {
		t.Fatal("test must be run as an unelevated interactive user")
	}
	b, spec := newSchedulerFixture(t)
	home := b.home
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	ready, err := windows.CreateEvent(nil, 0, 0, fixtureEvent(home))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(ready)
	if err := b.Install(ctx, spec); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 50*time.Second)
		defer cancel()
		if err := b.Uninstall(cleanup); err != nil {
			t.Errorf("cleanup %s: %v", b.name, err)
		}
	})
	t.Logf("fixture task %s, controller session %d, elevation false", b.name, session)
	record, err := b.inspect(ctx)
	if err != nil || record.XML == "" || record.Autostart {
		t.Fatalf("expected demand task: autostart=%v err=%v", record.Autostart, err)
	}
	if err := b.Install(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if err := b.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if event, err := windows.WaitForSingleObject(ready, 15000); err != nil || event != windows.WAIT_OBJECT_0 {
		t.Fatalf("worker readiness barrier: %v %v", event, err)
	}
	running, err := b.Status(ctx)
	if err != nil || running.State != Running || running.PID == 0 {
		t.Fatalf("status: %+v %v", running, err)
	}
	proc, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(running.PID))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(proc)
	if err := b.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if event, err := windows.WaitForSingleObject(proc, 0); err != nil || event != windows.WAIT_OBJECT_0 {
		t.Fatalf("stop returned before exit: %v %v", event, err)
	}
	if marker, err := os.ReadFile(filepath.Join(home, "graceful-exit")); err != nil || string(marker) != strconv.Itoa(running.PID) {
		t.Fatalf("worker did not exit through cancellation: %v", err)
	}
	if err := b.Uninstall(ctx); err != nil {
		t.Fatal(err)
	}
	st, err := b.Status(ctx)
	if err != nil || st.State != NotInstalled {
		t.Fatalf("after uninstall: %+v %v", st, err)
	}
}

func assertForeignTaskUntouched(t *testing.T, ctx context.Context, b userTask, spec Spec) {
	t.Helper()
	// A real same-name registration with the right principal and marker
	// remains foreign if its action is not ours. Only the fixture owner
	// uses raw Scheduler access to remove this deliberately foreign task.
	if _, err := b.request(ctx, taskRequest{Op: "create", Binary: spec.Binary, Arguments: "--foreign", Directory: filepath.Dir(spec.Binary)}); err != nil {
		t.Fatal(err)
	}
	foreign, err := b.request(ctx, taskRequest{Op: "inspect"})
	if err != nil || foreign.XML == "" {
		t.Fatalf("fixture foreign registration: %v", err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		current, err := b.request(cleanup, taskRequest{Op: "inspect"})
		if err == nil && current.XML == foreign.XML {
			_, err = b.request(cleanup, taskRequest{Op: "remove", XML: foreign.XML, Enabled: true})
		}
		if err != nil {
			t.Errorf("cleanup foreign fixture: %v", err)
		}
	})
	if err := b.Uninstall(ctx); !errors.Is(err, errForeignTask) {
		t.Fatalf("removed foreign registration: %v", err)
	}
	if _, err := b.request(ctx, taskRequest{Op: "remove", XML: foreign.XML, Enabled: true}); err != nil {
		t.Fatal(err)
	}
}
