package config

import (
	"errors"

	"fiatjaf.com/nostr"
	"metiq/internal/nostr/nipae"
)

// ResolveLocalMemoryKeyHolder resolves bootstrap material at the configuration
// boundary. The replication worker receives only the key-holder interface.
func ResolveLocalMemoryKeyHolder(cfg BootstrapConfig, expected nostr.PubKey) (nipae.LocalKeyHolder, error) {
	raw, err := ResolvePrivateKey(cfg)
	if err != nil {
		return nipae.LocalKeyHolder{}, err
	}
	sk, err := parsePrivateKey(raw)
	if err != nil {
		return nipae.LocalKeyHolder{}, err
	}
	if nostr.GetPublicKey(sk) != expected {
		return nipae.LocalKeyHolder{}, errors.New("local memory key does not match daemon identity")
	}
	return nipae.NewLocalKeyHolder(sk), nil
}
