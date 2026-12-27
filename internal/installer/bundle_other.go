//go:build !darwin

package installer

import (
	"context"
	"errors"

	"metiq/internal/releasetrust"
)

func (o Options) InstallBundle(context.Context, string) error {
	return errors.New("bundle self-install is only supported on macOS")
}

func verifyHelpers(_, _ string, _ releasetrust.Identity) error {
	return errors.New("unexpected macOS bundle generation")
}
