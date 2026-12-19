//go:build linux

package secrets

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	osSecretService                 = "metiq"
	serviceName                     = "org.freedesktop.secrets"
	secretAPI                       = "org.freedesktop.Secret."
	servicePath     dbus.ObjectPath = "/org/freedesktop/secrets"
)

type osBackend struct{}

func NewOSBackend() SecretBackend       { return osBackend{} }
func (osBackend) Name() string          { return "linux-secret-service" }
func (osBackend) ProtectedAtRest() bool { return true }

type serviceSecret struct {
	Session     dbus.ObjectPath
	Parameters  []byte
	Value       []byte
	ContentType string
}

type secretService struct {
	conn  *dbus.Conn
	ctx   context.Context
	owner string
}

func useSecretService(fn func(secretService) error) error {
	// Plain Secret Service sessions are used only on the local Unix session
	// bus. Do not autolaunch a session bus or send secret data over TCP.
	addr := os.Getenv("DBUS_SESSION_BUS_ADDRESS")
	if addr == "" {
		addr = "unix:path=/run/user/" + strconv.Itoa(os.Getuid()) + "/bus"
	}
	if !strings.HasPrefix(addr, "unix:") || strings.Contains(addr, ";") {
		return ErrVaultUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dbus.Connect(addr, dbus.WithContext(ctx))
	if err != nil {
		return ErrVaultUnavailable
	}
	defer conn.Close()
	var owner string
	bus := conn.BusObject()
	const getOwner = "org.freedesktop.DBus.GetNameOwner"
	err = bus.CallWithContext(ctx, getOwner, 0, serviceName).Store(&owner)
	if dbusVaultErrorName(err) == "org.freedesktop.DBus.Error.NameHasNoOwner" {
		if err = bus.CallWithContext(ctx, "org.freedesktop.DBus.StartServiceByName", 0, serviceName, uint32(0)).Err; err == nil {
			err = bus.CallWithContext(ctx, getOwner, 0, serviceName).Store(&owner)
		}
	}
	if err != nil {
		return secretServiceError(err)
	}
	if !strings.HasPrefix(owner, ":") {
		return ErrVaultUnavailable
	}
	// Pin the owner for the lifetime of this operation/session.
	return fn(secretService{conn: conn, ctx: ctx, owner: owner})
}

func (s secretService) call(path dbus.ObjectPath, method string, args ...any) *dbus.Call {
	return s.conn.Object(s.owner, path).CallWithContext(s.ctx, method, dbus.FlagNoAutoStart, args...)
}

func secretAttributes(key string) map[string]string {
	return map[string]string{"service": osSecretService, "account": key}
}

func (s secretService) lookup(key string) (dbus.ObjectPath, error) {
	var unlocked, locked []dbus.ObjectPath
	if err := s.call(servicePath, secretAPI+"Service.SearchItems", secretAttributes(key)).Store(&unlocked, &locked); err != nil {
		return "", secretServiceError(err)
	}
	if len(locked) != 0 {
		return "", ErrVaultLocked
	}
	switch len(unlocked) {
	case 0:
		return "", nil
	case 1:
		if usablePath(unlocked[0]) {
			return unlocked[0], nil
		}
	}
	return "", fmt.Errorf("%w: ambiguous or invalid item lookup", ErrVaultDenied)
}

func usablePath(path dbus.ObjectPath) bool { return path.IsValid() && path != "/" }

func (s secretService) openSession() (dbus.ObjectPath, error) {
	var output dbus.Variant
	var path dbus.ObjectPath
	if err := s.call(servicePath, secretAPI+"Service.OpenSession", "plain", dbus.MakeVariant("")).Store(&output, &path); err != nil {
		return "", secretServiceError(err)
	}
	if !usablePath(path) || output.Value() != "" {
		return "", ErrVaultDenied
	}
	return path, nil
}

func (osBackend) Get(key string) (value string, found bool, err error) {
	err = useSecretService(func(s secretService) error {
		item, err := s.lookup(key)
		if err != nil || item == "" {
			return err
		}
		session, err := s.openSession()
		if err != nil {
			return err
		}
		var secret serviceSecret
		if err := s.call(item, secretAPI+"Item.GetSecret", session).Store(&secret); err != nil {
			return secretServiceError(err)
		}
		if secret.Session != session || len(secret.Parameters) != 0 {
			return ErrVaultDenied
		}
		value, found = string(secret.Value), true
		clear(secret.Value)
		return nil
	})
	if errors.Is(err, ErrVaultNotFound) {
		return "", false, nil
	}
	return value, found, err
}

func (osBackend) Set(key, value string) error {
	return useSecretService(func(s secretService) error {
		item, err := s.lookup(key)
		if err != nil {
			return err
		}
		var collection dbus.ObjectPath
		if item == "" {
			if err := s.call(servicePath, secretAPI+"Service.ReadAlias", "default").Store(&collection); err != nil {
				return secretServiceError(err)
			}
			if !usablePath(collection) {
				return ErrVaultUnavailable
			}
			var locked dbus.Variant
			if err := s.call(collection, "org.freedesktop.DBus.Properties.Get", secretAPI+"Collection", "Locked").Store(&locked); err != nil {
				return secretServiceError(err)
			}
			isLocked, ok := locked.Value().(bool)
			if !ok {
				return ErrVaultDenied
			}
			if isLocked {
				return ErrVaultLocked
			}
		}
		session, err := s.openSession()
		if err != nil {
			return err
		}
		secret := serviceSecret{Session: session, Value: []byte(value), ContentType: "text/plain; charset=utf8"}
		defer clear(secret.Value)
		if item != "" {
			return secretServiceError(s.call(item, secretAPI+"Item.SetSecret", secret).Err)
		}
		properties := map[string]dbus.Variant{
			secretAPI + "Item.Label":      dbus.MakeVariant("metiq " + key),
			secretAPI + "Item.Attributes": dbus.MakeVariant(secretAttributes(key)),
		}
		var created, prompt dbus.ObjectPath
		if err := s.call(collection, secretAPI+"Collection.CreateItem", properties, secret, true).Store(&created, &prompt); err != nil {
			return secretServiceError(err)
		}
		return noninteractiveResult(prompt, created)
	})
}

func (osBackend) Delete(key string) error {
	err := useSecretService(func(s secretService) error {
		item, err := s.lookup(key)
		if err != nil || item == "" {
			return err
		}
		var prompt dbus.ObjectPath
		if err := s.call(item, secretAPI+"Item.Delete").Store(&prompt); err != nil {
			return secretServiceError(err)
		}
		return noninteractiveResult(prompt, item)
	})
	if errors.Is(err, ErrVaultNotFound) {
		return nil
	}
	return err
}

// A prompt is not a successful mutation. Do not initiate a UI from the daemon.
func noninteractiveResult(prompt, result dbus.ObjectPath) error {
	if usablePath(prompt) {
		return ErrVaultLocked
	}
	if prompt != "/" || !usablePath(result) {
		return ErrVaultDenied
	}
	return nil
}

func dbusVaultErrorName(err error) string {
	var busErr dbus.Error
	if errors.As(err, &busErr) {
		return busErr.Name
	}
	var ptr *dbus.Error
	if errors.As(err, &ptr) && ptr != nil {
		return ptr.Name
	}
	return ""
}

func secretServiceError(err error) error {
	if err == nil {
		return nil
	}
	switch dbusVaultErrorName(err) {
	case secretAPI + "Error.IsLocked", "org.freedesktop.DBus.Error.InteractiveAuthorizationRequired":
		return ErrVaultLocked
	case secretAPI + "Error.NoSuchObject":
		return ErrVaultNotFound
	case "org.freedesktop.DBus.Error.AccessDenied", "org.freedesktop.DBus.Error.AuthFailed":
		return ErrVaultDenied
	case "org.freedesktop.DBus.Error.ServiceUnknown", "org.freedesktop.DBus.Error.NameHasNoOwner", "org.freedesktop.DBus.Error.NoReply", "org.freedesktop.DBus.Error.Disconnected":
		return ErrVaultUnavailable
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, dbus.ErrClosed) {
		return ErrVaultUnavailable
	}
	// Error bodies are untrusted and may echo request data.
	return ErrVaultDenied
}
