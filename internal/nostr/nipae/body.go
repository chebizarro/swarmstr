// Package nipae implements the Buzz NIP-AE engram wire format and head rules.
// It does not query relays or apply records to a memory store.
package nipae

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"unicode/utf8"
)

const (
	CoreSlug          = "core"
	DerivationLabel   = "agent-memory/v1/d-tag"
	MaxPlaintextBytes = 65535
)

var (
	memorySlug           = regexp.MustCompile(`^mem/[a-z0-9][a-z0-9_-]{0,63}(/[a-z0-9][a-z0-9_-]{0,63})*$`)
	ErrPlaintextTooLarge = errors.New("NIP-AE plaintext exceeds 65,535 bytes")
)

// ValidSlug reports whether slug identifies a core or memory record.
func ValidSlug(slug string) bool {
	return slug == CoreSlug || (len(slug) <= 255 && memorySlug.MatchString(slug))
}

// DeriveAddress derives the d tag from an established NIP-44 conversation key.
// Remote key holders can derive it without exposing the conversation key.
func DeriveAddress(key [32]byte, slug string) (string, error) {
	if !ValidSlug(slug) {
		return "", errors.New("invalid NIP-AE slug")
	}
	mac := hmac.New(sha256.New, key[:])
	mac.Write([]byte(DerivationLabel + "\x00" + slug))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// Body is discriminated by Slug. Value is used only for memory records (nil
// is a tombstone), and Profile only for core. Extra preserves extension fields
// as JSON, including fields defined only for the other record type.
type Body struct {
	Slug    string
	Value   *string
	Profile string
	Extra   map[string]json.RawMessage
}

func (b Body) IsTombstone() bool {
	return ValidSlug(b.Slug) && b.Slug != CoreSlug && b.Value == nil
}

// DecodeBody validates and decodes one decrypted NIP-AE body.
func DecodeBody(plaintext []byte) (Body, error) {
	if len(plaintext) > MaxPlaintextBytes {
		return Body{}, ErrPlaintextTooLarge
	}
	if !utf8.Valid(plaintext) {
		return Body{}, errors.New("NIP-AE body is not UTF-8")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(plaintext, &fields); err != nil || fields == nil {
		return Body{}, errors.New("NIP-AE body must be a JSON object")
	}
	// Unmarshal checked syntax and nesting depth but keeps the last duplicate.
	// Scan all objects, including ignored extensions.
	dec := json.NewDecoder(bytes.NewReader(plaintext))
	dec.UseNumber()
	if err := uniqueMembers(dec); err != nil {
		return Body{}, err
	}
	slug, ok := jsonString(fields["slug"])
	if !ok || !ValidSlug(slug) {
		return Body{}, errors.New("invalid NIP-AE slug")
	}
	delete(fields, "slug")
	b := Body{Slug: slug}
	if slug == CoreSlug {
		if b.Profile, ok = jsonString(fields["profile"]); !ok {
			return Body{}, errors.New("NIP-AE core profile must be a string")
		}
		delete(fields, "profile")
	} else {
		raw := fields["value"]
		if !bytes.Equal(raw, []byte("null")) {
			value, ok := jsonString(raw)
			if !ok {
				return Body{}, errors.New("NIP-AE memory value must be a string or null")
			}
			b.Value = &value
		}
		delete(fields, "value")
	}
	if len(fields) != 0 {
		b.Extra = fields
	}
	return b, nil
}

// EncodeBody validates the record and the exact bytes passed to NIP-44.
func EncodeBody(b Body) ([]byte, error) {
	if !ValidSlug(b.Slug) {
		return nil, errors.New("invalid NIP-AE slug")
	}
	fields := make(map[string]any, len(b.Extra)+2)
	field := "value"
	if b.Slug == CoreSlug {
		field = "profile"
		if b.Value != nil || !utf8.ValidString(b.Profile) {
			return nil, errors.New("invalid NIP-AE core profile")
		}
		fields[field] = b.Profile
	} else {
		if b.Profile != "" || (b.Value != nil && !utf8.ValidString(*b.Value)) {
			return nil, errors.New("invalid NIP-AE memory value")
		}
		fields[field] = b.Value
	}
	fields["slug"] = b.Slug
	for key, raw := range b.Extra {
		if key == "slug" || key == field || !utf8.ValidString(key) || len(raw) == 0 {
			return nil, errors.New("invalid NIP-AE extension field")
		}
		fields[key] = raw
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(fields); err != nil {
		return nil, err
	}
	plaintext := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if _, err := DecodeBody(plaintext); err != nil {
		return nil, err
	}
	return plaintext, nil
}

func jsonString(raw json.RawMessage) (string, bool) {
	var value string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func uniqueMembers(dec *json.Decoder) error {
	token, err := dec.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		seen := make(map[string]struct{})
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return err
			}
			name := key.(string) // Syntax checked before traversal.
			if _, ok := seen[name]; ok {
				return errors.New("duplicate member in NIP-AE body")
			}
			seen[name] = struct{}{}
			if err := uniqueMembers(dec); err != nil {
				return err
			}
		}
	case json.Delim('['):
		for dec.More() {
			if err := uniqueMembers(dec); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = dec.Token()
	return err
}
