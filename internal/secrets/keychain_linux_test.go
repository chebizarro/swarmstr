package secrets

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// Run only against an explicitly provisioned, disposable Secret Service.
func TestSecretServiceLive(t *testing.T) {
	if os.Getenv("METIQ_TEST_LIVE_SECRET_SERVICE") != "1" {
		t.Skip("requires an explicitly provisioned private Secret Service session")
	}
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		t.Fatal("private session bus address is required")
	}
	backend := NewOSBackend()
	const key = "linux-qualification"
	assertMissing := func() {
		t.Helper()
		if _, found, err := backend.Get(key); found || err != nil {
			t.Fatalf("expected missing secret: found=%v err=%v", found, err)
		}
	}
	assertMissing()
	t.Cleanup(func() {
		if err := backend.Delete(key); err != nil {
			t.Errorf("clean up live test item: %v", err)
		}
	})
	for _, value := range []string{"original\nsecret", "replacement\x00"} {
		if err := backend.Set(key, value); err != nil {
			t.Fatal(err)
		}
		if got, found, err := backend.Get(key); got != value || !found || err != nil {
			t.Fatalf("live round trip failed: found=%v err=%v", found, err)
		}
	}
	if err := backend.Delete(key); err != nil {
		t.Fatal(err)
	}
	assertMissing()
}

func TestSecretServiceDBus(t *testing.T) {
	daemon, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon not installed for private-bus fixture")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, daemon, "--session", "--nofork", "--print-address=1", "--address=unix:path="+filepath.Join(t.TempDir(), "bus"))
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	address, err := bufio.NewReader(pipe).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	address = strings.TrimSpace(address)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", address)
	conn, err := dbus.Connect(address, dbus.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	const collection dbus.ObjectPath = "/org/freedesktop/secrets/collection/default"
	const item dbus.ObjectPath = collection + "/i1"
	const session dbus.ObjectPath = "/org/freedesktop/secrets/session/s1"
	expected := map[string]string{"service": "metiq", "account": "fixture"}
	fail := func() *dbus.Error { return dbus.NewError("org.freedesktop.DBus.Error.InvalidArgs", nil) }
	var stored atomic.Pointer[serviceSecret]
	var locked, prompt atomic.Bool
	checkSecret := func(secret serviceSecret) bool {
		return secret.Session == session && len(secret.Parameters) == 0 && secret.ContentType == "text/plain; charset=utf8"
	}
	export := func(path dbus.ObjectPath, iface string, methods map[string]any) {
		t.Helper()
		if err := conn.ExportMethodTable(methods, path, iface); err != nil {
			t.Fatal(err)
		}
	}
	export(servicePath, secretAPI+"Service", map[string]any{
		"SearchItems": func(attrs map[string]string) (unlocked, unavailable []dbus.ObjectPath, err *dbus.Error) {
			if !reflect.DeepEqual(attrs, expected) {
				return nil, nil, fail()
			}
			if stored.Load() == nil {
				return nil, nil, nil
			}
			if locked.Load() {
				return nil, []dbus.ObjectPath{item}, nil
			}
			return []dbus.ObjectPath{item}, nil, nil
		},
		"OpenSession": func(algorithm string, input dbus.Variant) (dbus.Variant, dbus.ObjectPath, *dbus.Error) {
			if algorithm != "plain" || input.Value() != "" {
				return dbus.MakeVariant(""), "/", fail()
			}
			return dbus.MakeVariant(""), session, nil
		},
		"ReadAlias": func(alias string) (dbus.ObjectPath, *dbus.Error) {
			if alias != "default" {
				return "/", fail()
			}
			return collection, nil
		},
	})
	export(collection, "org.freedesktop.DBus.Properties", map[string]any{
		"Get": func(iface, prop string) (dbus.Variant, *dbus.Error) {
			if iface != secretAPI+"Collection" || prop != "Locked" {
				return dbus.MakeVariant(false), fail()
			}
			return dbus.MakeVariant(locked.Load()), nil
		},
	})
	export(collection, secretAPI+"Collection", map[string]any{
		"CreateItem": func(props map[string]dbus.Variant, secret serviceSecret, replace bool) (dbus.ObjectPath, dbus.ObjectPath, *dbus.Error) {
			if !checkSecret(secret) || !replace || !reflect.DeepEqual(props[secretAPI+"Item.Attributes"].Value(), expected) {
				return "/", "/", fail()
			}
			if prompt.Load() {
				return "/", "/org/freedesktop/secrets/prompt/p1", nil
			}
			stored.Store(&secret)
			return item, "/", nil
		},
	})
	export(item, secretAPI+"Item", map[string]any{
		"GetSecret": func(path dbus.ObjectPath) (serviceSecret, *dbus.Error) {
			if path != session || stored.Load() == nil {
				return serviceSecret{}, fail()
			}
			return *stored.Load(), nil
		},
		"SetSecret": func(secret serviceSecret) *dbus.Error {
			if !checkSecret(secret) {
				return fail()
			}
			stored.Store(&secret)
			return nil
		},
		"Delete": func() (dbus.ObjectPath, *dbus.Error) { stored.Store(nil); return "/", nil },
	})
	if reply, err := conn.RequestName(serviceName, dbus.NameFlagDoNotQueue); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("fixture bus name: %v %v", reply, err)
	}
	backend := NewOSBackend()
	if _, found, err := backend.Get("fixture"); found || err != nil {
		t.Fatalf("lookup missing: %v %v", found, err)
	}
	locked.Store(true)
	if err := backend.Set("fixture", "unused"); !errors.Is(err, ErrVaultLocked) {
		t.Fatalf("locked collection: %v", err)
	}
	locked.Store(false)
	prompt.Store(true)
	if err := backend.Set("fixture", "unused"); !errors.Is(err, ErrVaultLocked) {
		t.Fatalf("prompt requirement: %v", err)
	}
	prompt.Store(false)
	for _, value := range []string{"original\nsecret", "replacement\x00"} {
		if err := backend.Set("fixture", value); err != nil {
			t.Fatal(err)
		}
		if got, found, err := backend.Get("fixture"); !found || err != nil || got != value {
			t.Fatalf("round trip failed: found=%v err=%v", found, err)
		}
	}
	locked.Store(true)
	if _, found, err := backend.Get("fixture"); found || !errors.Is(err, ErrVaultLocked) {
		t.Fatalf("locked item lookup: %v %v", found, err)
	}
	if err := backend.Delete("fixture"); !errors.Is(err, ErrVaultLocked) {
		t.Fatalf("locked delete: %v", err)
	}
	locked.Store(false)
	if err := backend.Delete("fixture"); err != nil {
		t.Fatal(err)
	}
	if err := backend.Delete("fixture"); err != nil {
		t.Fatal(err)
	}
}
