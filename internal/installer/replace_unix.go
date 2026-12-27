//go:build !windows

package installer

import "os"

func replace(from, to string) error { return os.Rename(from, to) }
