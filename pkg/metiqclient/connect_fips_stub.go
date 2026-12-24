//go:build !experimental_fips || !linux

package metiqclient

import (
	"context"
	"fmt"
)

// DialFIPS requires Linux and a build with -tags experimental_fips.
func DialFIPS(ctx context.Context, opts Options, expectedPeer string) (*Client, error) {
	return nil, fmt.Errorf("FIPS gateway requires Linux and -tags experimental_fips")
}
