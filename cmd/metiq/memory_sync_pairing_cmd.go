package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/pkg/metiqclient"
)

func runMemorySyncPairing(action string, args []string) error {
	fs := flag.NewFlagSet("memory sync "+action, flag.ContinueOnError)
	endpoint := fs.String("ws-url", "", "daemon WebSocket URL")
	token := fs.String("token", "", "gateway token")
	bootstrap := fs.String("bootstrap", "", "bootstrap config path")
	jsonOut := fs.Bool("json", jsonFlagDefault(), "output JSON")
	params := map[string]any{}
	var bunker, invite, label string
	var relays []string
	if action == "connect" {
		fs.StringVar(&bunker, "bunker", "", "signer's bunker URI")
	}
	if action == "pair" {
		fs.StringVar(&invite, "accept", "", "pairing invitation from the source")
	}
	if action == "connect" || action == "pair" {
		fs.StringVar(&label, "label", "", "device label")
		fs.Func("relay", "ceremony wss relay (repeat up to three times)", func(s string) error { relays = append(relays, s); return nil })
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected memory sync arguments")
	}
	if relays != nil {
		params["relays"] = relays
	}
	if label != "" {
		params["label"] = label
	}
	var method string
	switch action {
	case "connect":
		method = methods.MethodMemorySyncConnectStart
		if bunker != "" {
			params["signerUri"] = bunker
		}
	case "pair":
		method = methods.MethodMemorySyncPairStart
		if invite != "" {
			method = methods.MethodMemorySyncPairAccept
			params["uri"] = invite
		}
	case "disconnect":
		method = methods.MethodMemorySyncDisconnect
	case "devices":
		method = methods.MethodMemorySyncDevicesList
	default:
		return errors.New("unsupported memory sync command")
	}
	endpointURL, cred, err := resolveGatewayWSURL(*endpoint, *token, *bootstrap)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	dialCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	client, err := dialGatewayWS(dialCtx, endpointURL, cred, protocol.MethodScopeOperatorAdmin)
	cancel()
	if err != nil {
		return err
	}
	defer client.Close()
	var sub *metiqclient.Subscription
	if action == "connect" || action == "pair" {
		sub, err = client.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: []string{"memory.sync.pairing"}})
		if err != nil {
			return err
		}
	}
	data, err := json.Marshal(params)
	if err != nil {
		return errors.New("invalid pairing parameters")
	}
	raw, err := client.Call(ctx, method, data)
	if err != nil {
		return err
	}
	if *jsonOut || sub == nil {
		fmt.Println(string(raw))
	}
	if sub == nil {
		return nil
	}

	var started struct {
		ConnectID string `json:"connectId"`
		PairingID string `json:"pairingId"`
		URI       string `json:"uri"`
	}
	if err := json.Unmarshal(raw, &started); err != nil {
		return errors.New("invalid pairing start response")
	}
	id := started.PairingID
	if id == "" {
		id = started.ConnectID
	}
	if id == "" {
		return errors.New("missing pairing identifier")
	}
	if started.URI != "" && !*jsonOut {
		fmt.Printf("Open this invitation on the other device or signer:\n%s\n", started.URI)
	}
	prompt := newPrompter(os.Stdin, os.Stderr)
	prompt.ctx = ctx
	asked := false
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-sub.Events:
			if !ok {
				return fmt.Errorf("pairing event stream closed: %w", sub.State().Err)
			}
			var e methods.MemorySyncPairingEvent
			if json.Unmarshal(event.Payload, &e) != nil {
				return errors.New("invalid pairing event")
			}
			if e.ID != id {
				continue
			}
			if *jsonOut {
				fmt.Println(string(event.Payload))
			}
			switch e.State {
			case "authorize":
				if !*jsonOut {
					fmt.Printf("Authorize with the signer: %q\n", e.AuthURL)
				}
			case "compare":
				if asked {
					continue
				}
				asked = true
				fmt.Fprintf(os.Stderr, "Compare this code on both devices: %s\n", e.Code)
				same, err := prompt.confirm("Do the codes match?", false)
				if err != nil {
					return err
				}
				var pass []byte
				if same {
					pass, err = readMemoryPairPassphrase(prompt)
					if err != nil {
						clear(pass)
						return err
					}
				}
				err = confirmMemoryPairCLI(ctx, client, id, same, pass)
				clear(pass)
				if err != nil {
					return err
				}
			case "failed":
				return fmt.Errorf("memory pairing: %s", e.Reason)
			case "complete":
				if !*jsonOut {
					fmt.Println("Memory pairing complete.")
				}
				return nil
			}
		}
	}
}

func readMemoryPairPassphrase(prompt *prompter) ([]byte, error) {
	fmt.Fprint(prompt.out, "Key-copy passphrase (entered on both devices): ")
	if prompt.secretFd < 0 {
		s, err := prompt.in.ReadString('\n')
		return []byte(strings.TrimSuffix(strings.TrimSuffix(s, "\n"), "\r")), err
	}
	saved, err := term.GetState(prompt.secretFd)
	if err != nil {
		return nil, err
	}
	defer term.Restore(prompt.secretFd, saved)
	s, err := prompt.await(func() (string, error) {
		raw, err := term.ReadPassword(prompt.secretFd)
		defer clear(raw)
		return string(raw), err
	})
	fmt.Fprintln(prompt.out)
	return []byte(s), err
}

func confirmMemoryPairCLI(ctx context.Context, client *metiqclient.Client, id string, matches bool, pass []byte) error {
	raw, err := json.Marshal(struct {
		ID         string `json:"pairingId"`
		Matches    bool   `json:"matches"`
		Passphrase string `json:"passphrase"`
	}{id, matches, string(pass)})
	if err != nil {
		return errors.New("could not encode pairing confirmation")
	}
	defer clear(raw)
	_, err = client.Call(ctx, methods.MethodMemorySyncPairConfirm, raw)
	return err
}
