//go:build experimental_fips

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"metiq/pkg/metiqclient"
)

const fixtureDeviceToken = "fixture-paired-device-token"
const fixtureLocalToken = "fixture-local-gateway-token"

type gatewaySigner []byte

func (s gatewaySigner) PublicKey(context.Context) (ed25519.PublicKey, error) {
	return ed25519.NewKeyFromSeed(s).Public().(ed25519.PublicKey), nil
}
func (s gatewaySigner) Sign(_ context.Context, payload []byte) ([]byte, error) {
	return ed25519.Sign(ed25519.NewKeyFromSeed(s), payload), nil
}

func gatewayFixture(args []string) error {
	fs := flag.NewFlagSet("gateway-fixture", flag.ContinueOnError)
	dir := fs.String("dir", "", "isolated fixture directory")
	peer := fs.String("peer", "", "admitted peer")
	key := fs.String("key", "", "local FIPS fixture key file")
	relay := fs.String("relay", "", "isolated relay")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" || *peer == "" || *key == "" || *relay == "" {
		return errors.New("gateway-fixture needs dir, peer, key and relay")
	}
	secret, err := os.ReadFile(*key)
	if err != nil {
		return err
	}
	// A fresh disposable device key, separate from both FIPS identities.
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(pub)
	deviceID := hex.EncodeToString(sum[:])
	if err := os.WriteFile(filepath.Join(*dir, "device.seed"), priv.Seed(), 0600); err != nil {
		return err
	}
	write := func(name string, v any) error {
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(*dir, name), data, 0600)
	}
	if err := write("bootstrap.json", map[string]any{
		"private_key": strings.TrimSpace(string(secret)), "relays": []string{*relay},
		"gateway_ws_listen_addr": "127.0.0.1:8788", "gateway_ws_token": fixtureLocalToken,
	}); err != nil {
		return err
	}
	return write("config.json", map[string]any{
		"relays": map[string]any{"read": []string{*relay}, "write": []string{*relay}},
		// The daemon applies its standard control policy after gateway admission.
		// Authorize the fixture *device* only; the gateway scope must still reject
		// sessions.patch despite the method being allowed by the control policy.
		"control": map[string]any{"require_auth": true, "admins": []any{
			map[string]any{"pubkey": deviceID, "methods": []string{"health", "sessions.patch"}},
		}},
		"fips": map[string]any{"enabled": true, "gateway_enabled": true, "gateway_allowed_peers": []string{*peer}},
		"pairing": map[string]any{"device_paired": []any{map[string]any{
			"device_id": deviceID, "tokens": map[string]any{"operator": map[string]any{
				"token": fixtureDeviceToken, "scopes": []string{"operator.read"},
			}},
		}}},
	})
}

func gatewayCheck(args []string) error {
	fs := flag.NewFlagSet("gateway-check", flag.ContinueOnError)
	peer := fs.String("peer", "", "expected gateway peer")
	key := fs.String("device", "", "fixture device seed file")
	local := fs.Bool("local", false, "exercise ordinary loopback WS instead")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	opts := metiqclient.Options{Client: metiqclient.ClientMetadata{ID: "metiq-cli", Version: "fixture", Platform: "linux", Mode: "cli"}}
	if *local {
		opts.Endpoint = "ws://127.0.0.1:8788/ws"
		opts.Credentials = func(context.Context) (metiqclient.Credentials, error) {
			return metiqclient.Credentials{Token: fixtureLocalToken}, nil
		}
		c, err := metiqclient.Dial(ctx, opts)
		if err != nil {
			return err
		}
		defer c.Close()
		_, err = c.Call(ctx, "events.list", nil)
		return err
	}
	if c, err := metiqclient.DialFIPS(ctx, opts, *peer); err == nil {
		c.Close()
		return errors.New("transport npub alone admitted a client")
	} else {
		var rejection *metiqclient.GatewayError
		if !errors.As(err, &rejection) || rejection.Method != "connect" || rejection.Message != "unauthorized" {
			return fmt.Errorf("expected explicit gateway auth rejection: %w", err)
		}
	}
	seed, err := os.ReadFile(*key)
	if err != nil {
		return err
	}
	if len(seed) != ed25519.SeedSize {
		return errors.New("invalid fixture signer")
	}
	opts.DeviceSigner = gatewaySigner(seed)
	wrongAdapter := opts
	wrongAdapter.FIPSInterface = "lo"
	wrongAdapter.Credentials = func(context.Context) (metiqclient.Credentials, error) {
		return metiqclient.Credentials{}, errors.New("credential provider used before adapter verification")
	}
	if c, err := metiqclient.DialFIPS(ctx, wrongAdapter, *peer); err == nil {
		c.Close()
		return errors.New("connected through wrong local adapter")
	} else if !strings.Contains(err.Error(), "expected sidecar TUN") {
		return fmt.Errorf("expected wrong adapter rejection: %w", err)
	}
	opts.Credentials = func(context.Context) (metiqclient.Credentials, error) {
		return metiqclient.Credentials{DeviceToken: fixtureDeviceToken}, nil
	}
	c, err := metiqclient.DialFIPS(ctx, opts, *peer)
	if err != nil {
		return err
	}
	defer c.Close()
	features := c.Features()
	if features.Protocol != 4 || !slices.Equal(features.Scopes, []string{"operator.read"}) {
		return fmt.Errorf("unexpected gateway v4 grant: protocol=%d scopes=%v", features.Protocol, features.Scopes)
	}
	if _, err := c.Call(ctx, "health", nil); err != nil {
		return fmt.Errorf("scoped health: %w", err)
	}
	if _, err := c.Call(ctx, "sessions.patch", json.RawMessage(`{}`)); err == nil {
		return errors.New("unexpected administrative RPC success")
	} else {
		var rejection *metiqclient.GatewayError
		if !errors.As(err, &rejection) || rejection.Message != "missing scope: operator.admin" {
			return fmt.Errorf("expected scope rejection: %w", err)
		}
	}
	sub, err := c.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: []string{"presence"}})
	if err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}
	// Establish a second generation after subscription acknowledgement. Its
	// presence is observable on the first connection without a timer or replay.
	opts.Client.InstanceID = "fips-reconnected"
	next, err := metiqclient.DialFIPS(ctx, opts, *peer)
	if err != nil {
		return fmt.Errorf("second generation: %w", err)
	}
	defer next.Close()
	if err := waitGatewayPresence(ctx, sub, opts.Client.InstanceID); err != nil {
		return err
	}
	if err := c.Close(); err != nil {
		return err
	}
	if _, err := next.Call(ctx, "health", nil); err != nil {
		return fmt.Errorf("independent generation: %w", err)
	}
	fmt.Println("gateway v4: paired hello, scoped RPC, presence and independent generations verified")
	return nil
}

func waitGatewayPresence(ctx context.Context, sub *metiqclient.Subscription, instance string) error {
	for {
		select {
		case event, ok := <-sub.Events:
			if !ok {
				return fmt.Errorf("presence subscription ended: %v", sub.State().Err)
			}
			var payload struct {
				Presence []struct {
					InstanceID string `json:"instanceId"`
				}
			}
			if event.Name != "presence" {
				return fmt.Errorf("unexpected event %q", event.Name)
			}
			if err := json.Unmarshal(event.Payload, &payload); err != nil {
				return fmt.Errorf("invalid presence payload: %w", err)
			}
			for _, entry := range payload.Presence {
				if entry.InstanceID == instance {
					return nil
				}
			}
		case <-ctx.Done():
			return fmt.Errorf("presence delivery: %w", ctx.Err())
		}
	}
}
