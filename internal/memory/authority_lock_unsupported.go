//go:build !windows && !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris

package memory

import (
	"errors"
	"os"
)

func tryAuthorityLock(*os.File) error               { return errors.ErrUnsupported }
func replaceAuthoritySnapshot(string, string) error { return errors.ErrUnsupported }

func singleAuthorityLink(*os.File) (bool, error) { return false, errors.ErrUnsupported }
func syncAuthorityDirectory(string) error        { return errors.ErrUnsupported }
