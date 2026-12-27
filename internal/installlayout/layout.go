// Package installlayout defines the stable launcher ABI for per-user installs.
package installlayout

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

func Root(prefix string) string { return filepath.Join(prefix, ".metiq-install") }

func Binary(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func Launcher(prefix, name string) string {
	return filepath.Join(prefix, "bin", Binary(name))
}

var generationName = regexp.MustCompile("^gen-[0-9]+$")

func ValidGeneration(g string) bool { return generationName.MatchString(g) }

func Active(prefix string) (string, error) {
	p := filepath.Join(Root(prefix), "active")
	var value string
	var err error
	if runtime.GOOS == "windows" {
		var data []byte
		data, err = os.ReadFile(p)
		value = string(data)
	} else {
		value, err = os.Readlink(p)
	}
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !ValidGeneration(value) {
		return "", errors.New("invalid Metiq active pointer")
	}
	return value, nil
}

// ResolveLauncher preserves ordinary Windows task paths. Only a launcher at
// an owned installation path may resolve through the active-generation pointer.
func ResolveLauncher(path string) (string, error) {
	dir := filepath.Dir(path)
	if !strings.EqualFold(filepath.Base(dir), "bin") {
		return path, nil
	}
	prefix := filepath.Dir(dir)
	if _, err := os.Lstat(filepath.Join(Root(prefix), "launcher-"+filepath.Base(path))); errors.Is(err, os.ErrNotExist) {
		return path, nil
	} else if err != nil {
		return "", err
	}
	owned, err := OwnedLauncher(prefix, filepath.Base(path))
	if err != nil {
		return "", err
	}
	if !owned {
		return "", errors.New("Metiq launcher ownership mismatch")
	}
	gen, err := Active(prefix)
	if err != nil {
		return "", err
	}
	if gen == "" {
		return "", errors.New("Metiq has no active generation")
	}
	return filepath.Join(Root(prefix), gen, filepath.Base(path)), nil
}

func OwnedLauncher(prefix, file string) (bool, error) {
	path := filepath.Join(prefix, "bin", file)
	if runtime.GOOS != "windows" {
		link, err := os.Readlink(path)
		if err != nil {
			return false, err
		}
		return link == filepath.Join("..", ".metiq-install", "active", file), nil
	}
	a, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	b, err := os.Lstat(filepath.Join(Root(prefix), "launcher-"+file))
	if err != nil {
		return false, err
	}
	return a.Mode().IsRegular() && b.Mode().IsRegular() && os.SameFile(a, b), nil
}
