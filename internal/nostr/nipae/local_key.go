package nipae

import (
	"context"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip44"
)

// LocalKeyHolder keeps key material behind the same operations used by sync's
// signer interface. No conversation key leaves this adapter.
type LocalKeyHolder struct{ secret nostr.SecretKey }

func NewLocalKeyHolder(secret nostr.SecretKey) LocalKeyHolder { return LocalKeyHolder{secret: secret} }

func (k LocalKeyHolder) Sign(ctx context.Context, e *nostr.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return e.Sign(k.secret)
}

func (k LocalKeyHolder) Encrypt(ctx context.Context, peer nostr.PubKey, plain string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ck, err := nip44.GenerateConversationKey(peer, k.secret)
	if err != nil {
		return "", err
	}
	return nip44.Encrypt(plain, ck)
}
func (k LocalKeyHolder) Decrypt(ctx context.Context, peer nostr.PubKey, cipher string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ck, err := nip44.GenerateConversationKey(peer, k.secret)
	if err != nil {
		return "", err
	}
	return nip44.Decrypt(cipher, ck)
}
func (k LocalKeyHolder) Derive(ctx context.Context, peer nostr.PubKey, slug string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ck, err := nip44.GenerateConversationKey(peer, k.secret)
	if err != nil {
		return "", err
	}
	return DeriveAddress(ck, slug)
}
