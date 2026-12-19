package metiqclient

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"testing"
	"time"

	"metiq/internal/gateway/protocol/contractfixture"
)

type fixtureSigner struct {
	key      ed25519.PrivateKey
	preimage string
}

func (s *fixtureSigner) PublicKey(context.Context) (ed25519.PublicKey, error) {
	return s.key.Public().(ed25519.PublicKey), nil
}
func (s *fixtureSigner) Sign(_ context.Context, p []byte) ([]byte, error) {
	s.preimage = hex.EncodeToString(p)
	return ed25519.Sign(s.key, p), nil
}

func TestClientDeviceSigningVectors(t *testing.T) {
	vectors, err := contractfixture.DeviceVectors()
	if err != nil || len(vectors) == 0 {
		t.Fatalf("device vectors: %v", err)
	}
	for _, v := range vectors {
		t.Run(v.Name, func(t *testing.T) {
			raw, err := hex.DecodeString(v.SeedHex)
			if err != nil || len(raw) != ed25519.SeedSize {
				t.Fatal("invalid synthetic seed")
			}
			signer := &fixtureSigner{key: ed25519.NewKeyFromSeed(raw)}
			p := v.Connect
			creds := Credentials{Token: p.Auth.Token, DeviceToken: p.Auth.DeviceToken, Password: p.Auth.Password}
			if p.Auth.BootstrapToken != nil {
				creds.BootstrapToken = *p.Auth.BootstrapToken
			}
			got, err := connectParamsWithClock(context.Background(), Options{MinProtocol: 4, MaxProtocol: 4, Client: ClientMetadata(p.Client), Role: p.Role, Scopes: p.Scopes, DeviceSigner: signer,
				Credentials: func(context.Context) (Credentials, error) { return creds, nil }, StoreDeviceToken: func(context.Context, string) error { return nil }}, p.Auth.Nonce, func() time.Time { return time.UnixMilli(p.Device.SignedAt) })
			if err != nil {
				t.Fatal(err)
			}
			if got.Device == nil || *got.Device != *p.Device || got.Auth.Nonce != p.Auth.Nonce || signer.preimage != v.PreimageHex {
				t.Fatal("signed connect differs from vector")
			}
		})
	}
}
