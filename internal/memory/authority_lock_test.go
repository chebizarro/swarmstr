package memory

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func openLockTestAuthority(kind, path string) (func() error, error) {
	if kind == "sqlite" {
		b, err := OpenSQLiteBackendWithRecoveryOptions(path, SQLiteRecoveryOptions{BackupEnabledSet: true})
		if err != nil {
			return nil, err
		}
		return b.Close, nil
	}
	g, err := OpenJSONGraph(context.Background(), path, JSONGraphLegacySources{})
	if err != nil {
		return nil, err
	}
	return g.Close, nil
}

func TestMemoryAuthorityLockAcrossProcesses(t *testing.T) {
	for _, kind := range []string{"sqlite", "json"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "memory."+kind)
			cmd := exec.Command(testExecutable(t), "-test.run=^TestAuthorityChild$", "--", kind, path)
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer stdin.Close()
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd.Stderr = os.Stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waited := false
			defer func() {
				if !waited {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			if msg, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || msg != "locked\n" {
				t.Fatalf("readiness: %q %v", msg, err)
			}
			if close, err := openLockTestAuthority(kind, path); !errors.Is(err, ErrAuthorityLocked) {
				if close != nil {
					_ = close()
				}
				t.Fatalf("second writer not refused: %v", err)
			}
			if kind == "sqlite" {
				ro, err := OpenSQLiteBackendReadOnly(path)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := ro.MemoryHealth(context.Background()); err != nil {
					t.Fatal(err)
				}
				if _, err := ro.MemoryOutboxStats(context.Background()); err != nil {
					t.Fatal(err)
				}
				if err := ro.db.Ping(); err != nil {
					t.Fatal(err)
				}
				if _, err := ro.db.Exec(`CREATE TABLE refused (x INT)`); err == nil {
					t.Fatal("read-only handle can write")
				}
				if err := ro.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				ro, err := OpenJSONGraphReadOnly(context.Background(), path)
				if err != nil {
					t.Fatal(err)
				}
				if err := ro.WriteMemoryRecord(WithMemoryWriteActor(context.Background(), graphTestActor()), MemoryRecord{ID: "No", Text: "readonly"}); !isGraphUnavailable(err) {
					t.Fatalf("read-only JSON handle accepted a write: %v", err)
				}
				if err := ro.Close(); err != nil {
					t.Fatal(err)
				}

			}
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			err = cmd.Wait()
			waited = true
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatalf("child did not die: %v", err)
			}
			if _, err := os.Stat(path + ".lock"); err != nil {
				t.Fatalf("lock file should survive death: %v", err)
			}
			close, err := openLockTestAuthority(kind, path)
			if err != nil {
				t.Fatal(err)
			}
			if err := close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMemoryAuthorityRejectsHardLinkAliases(t *testing.T) {
	for _, kind := range []string{"sqlite", "json"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path, alias := filepath.Join(dir, "authority"), filepath.Join(dir, "alias")
			close, err := openLockTestAuthority(kind, path)
			if err != nil {
				t.Fatal(err)
			}
			defer close()
			if err := os.Link(path, alias); err != nil {
				t.Skipf("filesystem does not allow hard links: %v", err)
			}
			if second, err := openLockTestAuthority(kind, alias); err == nil {
				second()
				t.Fatal("hard-link alias bypassed writer exclusion")
			}
		})
	}
}
