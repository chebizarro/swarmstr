package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"fiatjaf.com/nostr"
	"metiq/internal/nostr/nip46"
)

type roleSignerSession struct {
	ClientFingerprint [32]byte
	RemoteSigner      nostr.PubKey
	Identity          nostr.PubKey
	Relays            []string
}

func readRoleSecret(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return nil, errors.New("expected a regular mode-0600 file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil || len(data) > 8192 {
		return nil, errors.New("could not read private role signer file")
	}
	return data, nil
}

// ResolveRoleSigner resumes the authorized client without using the invitation again.
func ResolveRoleSigner(ctx context.Context, cfg RoleAgentConfig) (*nip46.Client, error) {
	return resolveRoleSigner(ctx, cfg, nil)
}

func resolveRoleSigner(ctx context.Context, cfg RoleAgentConfig, transport nip46.Transport) (*nip46.Client, error) {
	path := cfg.ClientKeyFile
	if path == "" {
		path = filepath.Join(cfg.StateDir, "nip46-client.key")
	}
	sessionPath := path + ".session.json"
	if filepath.Clean(cfg.BunkerFile) == filepath.Clean(path) || filepath.Clean(cfg.BunkerFile) == filepath.Clean(sessionPath) {
		return nil, errors.New("bunker_file must be distinct from client key and session paths")
	}
	data, sessionErr := readRoleSecret(sessionPath)
	var session roleSignerSession
	if sessionErr == nil {
		if json.Unmarshal(data, &session) != nil || session.Identity == nostr.ZeroPK {
			return nil, errors.New("invalid role signer session metadata")
		}
	} else if !os.IsNotExist(sessionErr) {
		return nil, errors.New("cannot read role signer session metadata (requires mode 0600)")
	}

	var invitation []byte
	if sessionErr != nil {
		var err error
		invitation, err = readRoleSecret(cfg.BunkerFile)
		if err != nil {
			return nil, errors.New("role signer pairing requires a new invitation in a mode-0600 bunker_file")
		}
		if token, err := nip46.ParseBunkerURL(strings.TrimSpace(string(invitation))); err != nil || token.Secret == "" {
			return nil, errors.New("bunker_file must contain a one-time bunker invitation")
		}
	}
	var sk nostr.SecretKey
	key, err := readRoleSecret(path)
	switch {
	case err == nil:
		raw := strings.TrimSpace(string(key))
		if _, decodeErr := hex.DecodeString(raw); len(raw) != 64 || decodeErr != nil {
			return nil, errors.New("invalid NIP-46 client key file")
		}
		sk, err = nostr.SecretKeyFromHex(raw)
		if err != nil || sk == (nostr.SecretKey{}) {
			return nil, errors.New("invalid NIP-46 client key file")
		}
	case os.IsNotExist(err) && sessionErr != nil && cfg.ClientKeyFile == "":
		sk, err = generateEphemeralKey()
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return nil, err
		}
		_, err = fmt.Fprintln(f, sk.Hex())
		err = errors.Join(err, f.Sync(), f.Close())
		if err != nil {
			return nil, errors.New("could not persist NIP-46 client key")
		}
	default:
		return nil, errors.New("cannot read NIP-46 client key (requires a regular mode-0600 file)")
	}

	pub := sk.Public()
	fingerprint := sha256.Sum256(pub[:])
	if sessionErr == nil {
		if session.ClientFingerprint != fingerprint {
			return nil, errors.New("NIP-46 client key does not match stored session")
		}
		client, err := nip46.NewClient(context.WithoutCancel(ctx), nip46.ClientOptions{
			ClientKey: sk, RemoteSigner: session.RemoteSigner, Relays: session.Relays, Transport: transport,
		})
		if err != nil {
			return nil, errors.New("cannot initialize stored NIP-46 session")
		}
		identity, err := client.GetPublicKey(ctx)
		if err == nil && identity == session.Identity {
			return client, nil
		}
		client.Close()
		var refused *nip46.RPCError
		if errors.As(err, &refused) {
			return nil, errors.New("stored NIP-46 session refused by signer; a new invitation is needed")
		}
		if err != nil {
			return nil, errors.New("could not reach signer to verify stored NIP-46 session")
		}
		return nil, errors.New("stored NIP-46 session returned a different identity")
	}

	perms, err := nip46.ParsePermissions("sign_event")
	if err != nil {
		return nil, err
	}
	client, err := nip46.ConnectBunker(ctx, sk, strings.TrimSpace(string(invitation)), transport, perms, nip46.ClientMetadata{Name: "Metiq role agent"}, nil)
	if err != nil {
		return nil, errors.New("bunker pairing failed; verify the invitation and Signet authorization")
	}
	identity, err := client.GetPublicKey(ctx)
	if err == nil {
		err = WriteJSONAtomic0600(sessionPath, roleSignerSession{fingerprint, client.RemoteSignerPubKey(), identity, client.Relays()})
	}
	if err != nil {
		client.Close()
		return nil, errors.New("could not persist role signer session; a new invitation is needed")
	}
	return client, nil
}
