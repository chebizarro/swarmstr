package config

import (
	"errors"

	"fiatjaf.com/nostr"
	"metiq/internal/nostr/nipae"
)

// ResolveLocalMemoryKeyHolder resolves bootstrap material at the configuration
// boundary. The replication worker receives only the key-holder interface.
func ResolveLocalMemoryKeyHolder(cfg BootstrapConfig, expected nostr.PubKey) (nipae.LocalKeyHolder, error) {
	sk, err := ResolveMemoryCopyKey(cfg, expected)
	if err != nil {
		return nipae.LocalKeyHolder{}, err
	}
	return nipae.NewLocalKeyHolder(sk), nil
}

// ResolveMemoryCopyKey provides local bootstrap material only to the device
// key-copy ceremony. An external signer is never asked to export a key.
func ResolveMemoryCopyKey(cfg BootstrapConfig, expected nostr.PubKey) (nostr.SecretKey, error) {
	raw, err := ResolvePrivateKey(cfg)
	if err != nil {
		return nostr.SecretKey{}, err
	}
	sk, err := parsePrivateKey(raw)
	if err != nil {
		return nostr.SecretKey{}, err
	}
	if nostr.GetPublicKey(sk) != expected {
		return nostr.SecretKey{}, errors.New("local memory key does not match daemon identity")
	}
	return sk, nil
}
