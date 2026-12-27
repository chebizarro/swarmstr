package nipae

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"fiatjaf.com/nostr"
	cascadia "git.sharegap.net/cascadia/cascadia-go"

	"metiq/internal/nostr/nostrhex"
)

var (
	addressTag = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// ErrDerivationUnavailable indicates an unsupported derivation capability,
	// not a denial, a bad address, or a temporary signer failure.
	ErrDerivationUnavailable = errors.New("NIP-AE address derivation unavailable")
)

// Address identifies one engram in an agent/owner space.
type Address struct {
	Agent, Owner nostr.PubKey
	D            string
}

// Validator uses key-holder operations bound to the specified agent and owner.
// Decrypt must authenticate and decrypt NIP-44 v2 content. Derive may be nil
// when the key holder does not support checking addresses.
type Validator struct {
	Agent, Owner nostr.PubKey
	Decrypt      func(context.Context, string) (string, error)
	Derive       func(context.Context, string) (string, error)
}

// ValidateEnvelope checks everything that can be verified before decryption.
// The injected time applies the Metiq profile's future-timestamp bound.
func (v Validator) ValidateEnvelope(event nostr.Event, now time.Time) (Address, error) {
	if event.Kind != cascadia.NIPAE_AGENT_ENGRAM || event.PubKey != v.Agent {
		return Address{}, errors.New("wrong NIP-AE kind or author")
	}
	if event.CreatedAt < 0 || int64(event.CreatedAt) > now.Add(10*time.Minute).Unix() {
		return Address{}, errors.New("invalid NIP-AE timestamp")
	}
	var d, p string
	var dCount, pCount int
	for _, tag := range event.Tags {
		if len(tag) == 0 {
			continue
		}
		switch tag[0] {
		case cascadia.TagD:
			dCount++
			if len(tag) > 1 {
				d = tag[1]
			}
		case cascadia.TagP:
			pCount++
			if len(tag) > 1 {
				p = tag[1]
			}
		}
	}
	if dCount != 1 || pCount != 1 || !addressTag.MatchString(d) || p != v.Owner.Hex() {
		return Address{}, errors.New("invalid NIP-AE d or p tag")
	}
	if _, err := nostrhex.PubKey(p); err != nil {
		return Address{}, errors.New("invalid NIP-AE owner key")
	}
	if !event.CheckID() || !event.VerifySignature() {
		return Address{}, errors.New("invalid NIP-AE event ID or signature")
	}
	return Address{Agent: v.Agent, Owner: v.Owner, D: d}, nil
}

// Candidate passed envelope, decryption and body checks. It is not valid for
// head selection until Verified reports that the address was checked as well.
type Candidate struct {
	address   Address
	id        nostr.ID
	createdAt nostr.Timestamp
	body      Body
	verified  bool
}

func (c Candidate) Address() Address           { return c.address }
func (c Candidate) ID() nostr.ID               { return c.id }
func (c Candidate) CreatedAt() nostr.Timestamp { return c.createdAt }
func (c Candidate) Verified() bool             { return c.verified }

// Body returns a copy of the checked body. An unverified candidate's body must
// not be applied; it is available for staging only.
func (c Candidate) Body() Body {
	b := c.body
	if b.Value != nil {
		value := *b.Value
		b.Value = &value
	}
	if b.Extra != nil {
		b.Extra = make(map[string]json.RawMessage, len(c.body.Extra))
		for key, raw := range c.body.Extra {
			b.Extra[key] = bytes.Clone(raw)
		}
	}
	return b
}

// Validate checks an event against NIP-AE's head-selection rules. If and only
// if derivation is unsupported, an otherwise checked candidate is returned
// with Verified false. A derivation mismatch or any other error returns none.
func (v Validator) Validate(ctx context.Context, event nostr.Event, now time.Time) (*Candidate, error) {
	address, err := v.ValidateEnvelope(event, now)
	if err != nil {
		return nil, err
	}
	if v.Decrypt == nil {
		return nil, errors.New("NIP-AE decrypt operation is required")
	}
	plaintext, err := v.Decrypt(ctx, event.Content)
	if err != nil {
		return nil, fmt.Errorf("decrypt NIP-AE event: %w", err)
	}
	body, err := DecodeBody([]byte(plaintext))
	if err != nil {
		return nil, err
	}
	candidate := &Candidate{address: address, id: event.ID, createdAt: event.CreatedAt, body: body}
	if v.Derive == nil {
		return candidate, nil
	}
	d, err := v.Derive(ctx, body.Slug)
	if errors.Is(err, ErrDerivationUnavailable) {
		return candidate, nil
	}
	if err != nil {
		return nil, fmt.Errorf("derive NIP-AE address: %w", err)
	}
	if d != address.D {
		return nil, errors.New("NIP-AE slug does not derive to d tag")
	}
	candidate.verified = true
	return candidate, nil
}

// HeadSelection keeps the best unchecked candidate separate from the valid
// head. The unchecked candidate never displaces a valid head.
type HeadSelection struct {
	Head       *Candidate
	Unverified *Candidate
}

// SelectHead ranks checked candidates for one address by descending timestamp
// and then ascending event ID. A tombstone participates just like any record.
func SelectHead(address Address, candidates ...*Candidate) HeadSelection {
	var result HeadSelection
	for _, c := range candidates {
		if c == nil || c.address.D == "" || c.address != address {
			continue
		}
		best := &result.Unverified
		if c.verified {
			best = &result.Head
		}
		if *best == nil || c.createdAt > (*best).createdAt ||
			(c.createdAt == (*best).createdAt && bytes.Compare(c.id[:], (*best).id[:]) < 0) {
			*best = c
		}
	}
	return result
}
