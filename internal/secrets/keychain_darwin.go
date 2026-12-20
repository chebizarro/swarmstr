//go:build darwin

package secrets

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

const (
	osSecretService   = "metiq"
	securityHelper    = "/usr/bin/security"
	securityLineLimit = 4095 // Apple's interactive reader has a 4096-byte buffer, including NUL.
)

// keychain is empty for the standard keychain search list. Tests can use a
// dedicated fixture keychain without changing the user's default keychain.
type osBackend struct{ keychain string }

func NewOSBackend() SecretBackend       { return osBackend{} }
func (osBackend) Name() string          { return "macos-keychain" }
func (osBackend) ProtectedAtRest() bool { return true }

func (b osBackend) Get(key string) (string, bool, error) {
	args := b.keychainArgs("find-generic-password", key, "-g")
	stderr, err := runSecurity(args, nil)
	defer clear(stderr)
	if errors.Is(err, ErrVaultNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	value, ok := decodeSecurityPassword(stderr)
	if !ok {
		return "", false, ErrVaultDenied
	}
	return value, true, nil
}

func (b osBackend) Set(key, value string) error {
	args, input, err := b.setCommand(key, value)
	if err != nil {
		return err
	}
	defer clear(input)
	stderr, err := runSecurity(args, input)
	clear(stderr)
	return err
}

func (b osBackend) Delete(key string) error {
	stderr, err := runSecurity(b.keychainArgs("delete-generic-password", key), nil)
	clear(stderr)
	if errors.Is(err, ErrVaultNotFound) {
		return nil
	}
	return err
}

func (b osBackend) keychainArgs(op, key string, options ...string) []string {
	args := append([]string{op, "-s", osSecretService, "-a", key}, options...)
	if b.keychain != "" {
		args = append(args, b.keychain)
	}
	return args
}

func (b osBackend) setCommand(key, value string) ([]string, []byte, error) {
	// security -i reads an internal command from stdin, not from process argv.
	// Quote metadata for Apple's parser (not a shell); hex encodes arbitrary
	// password bytes so they cannot split or inject another command.
	quote := func(s string) string { return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"` }
	if strings.ContainsAny(key+b.keychain, "\r\n\x00") {
		return nil, nil, ErrVaultDenied
	}
	prefix := "add-generic-password -U -s " + osSecretService + " -a " + quote(key) + ` -X "`
	suffix := `"`
	if b.keychain != "" {
		suffix += " " + quote(b.keychain)
	}
	if budget := securityLineLimit - len(prefix) - len(suffix); budget < 0 || len(value) > budget/2 {
		return nil, nil, fmt.Errorf("%w: value exceeds security helper's stdin limit", ErrVaultDenied)
	}
	input := make([]byte, 0, len(prefix)+hex.EncodedLen(len(value))+len(suffix)+1)
	input = append(input, prefix...)
	// Encode directly into the stdin buffer, without creating a hex string copy.
	input = hex.AppendEncode(input, []byte(value))
	input = append(input, suffix...)
	input = append(input, '\n')
	return []string{"-i"}, input, nil
}

func runSecurity(args []string, input []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, securityHelper, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stderr.Bytes(), securityError(err, stderr.Bytes())
}

func securityError(err error, stderr []byte) error {
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return ErrVaultUnavailable
	}
	return securityStatus(exit.ExitCode(), stderr)
}

func securityStatus(code int, stderr []byte) error {
	// POSIX exits have 8 bits; Security.framework returns OSStatus values.
	// For -U the helper can report an update error before returning the create
	// error. Retain a reported interaction requirement rather than hiding it.
	for _, line := range bytes.Split(stderr, []byte{'\n'}) {
		if bytes.HasPrefix(line, []byte("security: ")) && bytes.HasSuffix(line, []byte(": User interaction is not allowed.")) {
			return ErrVaultLocked
		}
	}
	switch code {
	case (-25308) & 255, (-25315) & 255:
		return ErrVaultLocked // interaction is not allowed/required
	case (-25300) & 255:
		return ErrVaultNotFound
	case (-25291) & 255, (-25294) & 255:
		return ErrVaultUnavailable
	default:
		return ErrVaultDenied // includes auth failure and user cancellation
	}
}

// -w is ambiguous: security prints non-printable bytes as bare hex. With -g
// hex is tagged and both legacy and newly written entries round-trip exactly.
func decodeSecurityPassword(stderr []byte) (string, bool) {
	for _, line := range bytes.Split(stderr, []byte{'\n'}) {
		data, ok := bytes.CutPrefix(line, []byte("password: "))
		if !ok {
			continue
		}
		if len(data) == 0 {
			return "", true
		}
		if encoded, ok := bytes.CutPrefix(data, []byte("0x")); ok {
			encoded, _, _ = bytes.Cut(encoded, []byte{' '})
			raw := make([]byte, hex.DecodedLen(len(encoded)))
			defer clear(raw)
			n, err := hex.Decode(raw, encoded)
			if err != nil {
				return "", false
			}
			return string(raw[:n]), true
		}
		if len(data) >= 2 && data[0] == '"' && data[len(data)-1] == '"' {
			return string(data[1 : len(data)-1]), true
		}
		return "", false
	}
	return "", false
}
