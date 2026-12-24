//go:build !experimental_fips || !linux

package main

import (
	"context"
	"fmt"

	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/store/state"
)

func startFIPSGateway(context.Context, state.FIPSConfig, string, *fipsDaemonRuntime, *gatewayws.Runtime) (func(), error) {
	return nil, fmt.Errorf("FIPS gateway requires Linux and -tags experimental_fips")
}
