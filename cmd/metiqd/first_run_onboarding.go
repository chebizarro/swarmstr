package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"metiq/internal/config"
	"metiq/internal/gateway/methods"
	gatewayprotocol "metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/store/state"
)

var onboardingMethodNames = []string{
	methods.MethodSetupDetect,
	methods.MethodSetupAuthStart,
	methods.MethodSetupPrepareStart,
	methods.MethodSetupVerify,
	methods.MethodSetupActivate,
}

func resolveFirstRunPaths(bootstrapPath, configPath string) (string, string, error) {
	var err error
	if strings.TrimSpace(bootstrapPath) == "" {
		bootstrapPath, err = config.DefaultBootstrapPath()
		if err != nil {
			return "", "", err
		}
	}
	if strings.TrimSpace(configPath) == "" {
		configPath, err = config.DefaultConfigPath()
		if err != nil {
			return "", "", err
		}
	}
	return filepath.Clean(bootstrapPath), filepath.Clean(configPath), nil
}

func loadBootstrapDraft(path string) (config.BootstrapConfig, bool, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return config.BootstrapConfig{}, false, nil
	}
	if err != nil {
		return config.BootstrapConfig{}, false, err
	}
	var draft config.BootstrapConfig
	if err := json.Unmarshal(raw, &draft); err != nil {
		return config.BootstrapConfig{}, true, fmt.Errorf("parse bootstrap config: %w", err)
	}
	return draft, true, nil
}

func loadRuntimeConfigDraft(path string) (state.ConfigDoc, error) {
	cfg, err := config.LoadConfigFile(path)
	if errors.Is(err, os.ErrNotExist) || (err != nil && strings.Contains(err.Error(), "no such file or directory")) {
		return state.ConfigDoc{}, nil
	}
	return cfg, err
}

// Called only under the daemon state lock. A resume cannot adopt a
// differently configured instance or reopen its setup listener.
func committedDesktopIdentity(path string, bootstrap config.BootstrapConfig, expected, revision string) bool {
	stateFile, err := os.Open(defaultOnboardingStatePath(path))
	if err != nil {
		return false
	}
	defer stateFile.Close()
	var state onboardingState
	if json.NewDecoder(io.LimitReader(stateFile, 1<<20)).Decode(&state) != nil ||
		state.Version != onboardingStateVersion || !loopbackListenAddr(bootstrap.GatewayWSListenAddr) {
		return false
	}
	if bootstrapIdentityPublicKey(bootstrap) != expected {
		return false
	}
	if state.Sealed {
		return state.Phase == "sealed"
	}
	// Bootstrap commit may survive a crash before the state seal. Admit
	// only that exact verified activation; normal startup persists the seal.
	return revision != "" && state.Phase == "verified" && state.Identity != nil && state.Identity.PublicKey == expected &&
		state.Prepared != nil && state.Prepared.Revision == revision && state.Verification != nil &&
		state.Verification.Revision == revision && state.Verification.Ready && state.Verification.ProviderCheck != nil &&
		state.Verification.ProviderCheck.Revision == revision && state.Verification.ProviderCheck.Status == "passed"
}

func loopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	host = strings.TrimSpace(strings.Trim(host, "[]"))
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// runFirstRunOnboarding starts a deliberately minimal loopback WebSocket that
// advertises only setup.*. It returns only after setup.activate's response has
// been written and the committed bootstrap can be loaded normally.
func runFirstRunOnboarding(ctx context.Context, handoff *desktopHandoff, bootstrapPath, configPath, addrOverride, tokenOverride, pathOverride string) (config.BootstrapConfig, error) {
	draft, _, err := loadBootstrapDraft(bootstrapPath)
	if err != nil {
		return config.BootstrapConfig{}, err
	}
	if strings.TrimSpace(draft.PrivateKey) != "" || strings.TrimSpace(draft.SignerURL) != "" {
		return config.BootstrapConfig{}, fmt.Errorf("bootstrap identity exists; refusing ambiguous first-run recovery")
	}
	live, err := loadRuntimeConfigDraft(configPath)
	if err != nil {
		return config.BootstrapConfig{}, fmt.Errorf("load first-run config draft: %w", err)
	}
	addr := strings.TrimSpace(addrOverride)
	if addr == "" {
		addr = strings.TrimSpace(draft.GatewayWSListenAddr)
	}
	if addr == "" {
		addr = "127.0.0.1:8788"
	}
	if handoff != nil {
		addr = "127.0.0.1:0"
	}
	if !loopbackListenAddr(addr) {
		return config.BootstrapConfig{}, fmt.Errorf("first-run onboarding gateway must bind to loopback, got %q", addr)
	}
	wsPath := strings.TrimSpace(pathOverride)
	if wsPath == "" {
		wsPath = strings.TrimSpace(draft.GatewayWSPath)
	}
	if wsPath == "" {
		wsPath = "/ws"
	}
	gatewayToken := strings.TrimSpace(tokenOverride)
	if gatewayToken == "" {
		gatewayToken = strings.TrimSpace(draft.GatewayWSToken)
	}

	onboarding, setupToken, err := openOnboardingService(onboardingServiceOptions{
		BootstrapPath:  bootstrapPath,
		ConfigPath:     configPath,
		Bootstrap:      draft,
		Config:         live,
		DesktopHandoff: handoff != nil,
	})
	if err != nil {
		return config.BootstrapConfig{}, err
	}
	if handoff != nil {
		if setupToken == "" {
			return config.BootstrapConfig{}, fmt.Errorf("desktop setup is sealed")
		}
		gatewayToken = setupToken
	}
	handler := newControlRPCHandler(controlRPCDeps{onboarding: onboarding, configState: newRuntimeConfigStore(state.ConfigDoc{})})

	activated := make(chan struct{})
	var activatedOnce sync.Once
	runtime, err := gatewayws.Start(ctx, gatewayws.RuntimeOptions{
		Addr:              addr,
		Path:              wsPath,
		Token:             gatewayToken,
		Methods:           onboardingMethodNames,
		ExactMethods:      true,
		MethodDescriptors: methods.MethodDescriptors(onboardingMethodNames),
		Version:           version,
		HandleRequest: func(callCtx context.Context, req gatewayprotocol.RequestFrame) (any, *gatewayprotocol.ErrorShape) {
			principal, _ := gatewayws.PrincipalFromContext(callCtx)
			res, callErr := handler.Handle(callCtx, gatewayControlRPCInbound(principal, req))
			if callErr != nil {
				return nil, mapGatewayWSError(callErr)
			}
			return res.Result, nil
		},
		AfterResponse: func(_ context.Context, req gatewayprotocol.RequestFrame, ok bool) {
			if ok && strings.TrimSpace(req.Method) == methods.MethodSetupActivate {
				activatedOnce.Do(func() { close(activated) })
			}
		},
	})
	if err != nil {
		return config.BootstrapConfig{}, fmt.Errorf("start first-run onboarding gateway: %w", err)
	}
	if handoff != nil {
		if err := handoff.send("setup", runtime.Addr(), wsPath, setupToken, ""); err != nil {
			return config.BootstrapConfig{}, err
		}
	} else {
		logFirstRunGateway(addr, wsPath)
	}
	select {
	case <-activated:
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runtime.Shutdown(shutdownCtx); err != nil {
		return config.BootstrapConfig{}, fmt.Errorf("stop first-run onboarding gateway: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return config.BootstrapConfig{}, err
	}
	cfg, err := config.LoadBootstrap(bootstrapPath)
	if err != nil {
		return config.BootstrapConfig{}, fmt.Errorf("load activated bootstrap: %w", err)
	}
	return cfg, nil
}

func logFirstRunGateway(addr, path string) {
	fmt.Fprintf(os.Stderr, "Metiq first-run onboarding gateway: ws://%s%s\n", addr, path)
	fmt.Fprintln(os.Stderr, "Only native setup.* methods are available until setup.activate succeeds.")
}
