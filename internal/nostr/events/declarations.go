package events

import (
	"errors"
	"slices"
	"strings"
	"unicode"

	"fiatjaf.com/nostr"
)

// Kind assignments from nostr-protocol/registry-of-kinds.
const (
	KindPaymentTargets         Kind = 10133
	KindSlashCommandDefinition Kind = 31992
)

// PaymentTarget is untrusted display data, not a payment instruction or URL.
type PaymentTarget struct{ Type, Address string }

// ParsePaymentTargets reads NIP-A3, including unknown lowercase network types.
func ParsePaymentTargets(ev nostr.Event) ([]PaymentTarget, error) {
	if !validDeclaration(ev, KindPaymentTargets) {
		return nil, errors.New("invalid payment-target event")
	}
	var result []PaymentTarget
	for _, tag := range ev.Tags {
		if len(tag) != 3 || tag[0] != "payto" || tag[1] == "" || strings.ToLower(tag[1]) != tag[1] || strings.ContainsFunc(tag[1], unicode.IsSpace) || strings.TrimSpace(tag[2]) == "" {
			continue
		}
		result = append(result, PaymentTarget{tag[1], tag[2]})
	}
	return result, nil
}

// SlashCommandDefinition describes a NIP-CD manifest, not an executable command.
// Arguments and scopes retain their wire values and order for display.
type SlashCommandDefinition struct {
	Identifier, Command, Title, Description string
	Arguments                               nostr.Tags
	Scopes                                  []string
}

func ParseSlashCommandDefinition(ev nostr.Event) (SlashCommandDefinition, error) {
	if !validDeclaration(ev, KindSlashCommandDefinition) {
		return SlashCommandDefinition{}, errors.New("invalid slash-command event")
	}
	var out SlashCommandDefinition
	var optionalSeen, textSeen bool
	for _, tag := range ev.Tags {
		if len(tag) < 2 {
			continue
		}
		switch tag[0] {
		case "d", "command", "title", "description":
			field := map[string]*string{"d": &out.Identifier, "command": &out.Command, "title": &out.Title, "description": &out.Description}[tag[0]]
			if *field != "" || strings.TrimSpace(tag[1]) == "" {
				return SlashCommandDefinition{}, errors.New("duplicate or empty slash-command field")
			}
			*field = tag[1]
		case "s":
			out.Scopes = append(out.Scopes, tag[1])
		case "arg":
			if len(tag) < 5 || tag[1] == "" || textSeen || (tag[3] != "required" && tag[3] != "optional") || optionalSeen {
				return SlashCommandDefinition{}, errors.New("invalid slash-command argument")
			}
			switch tag[2] {
			case "pubkey", "event", "address", "relay", "number", "bool", "word", "text":
				if len(tag) != 5 {
					return SlashCommandDefinition{}, errors.New("unexpected slash-command argument choices")
				}
			case "enum":
				if len(tag) < 6 {
					return SlashCommandDefinition{}, errors.New("missing slash-command argument choices")
				}
			default:
				return SlashCommandDefinition{}, errors.New("unknown slash-command argument type")
			}
			optionalSeen = tag[3] == "optional"
			textSeen = tag[2] == "text"
			out.Arguments = append(out.Arguments, slices.Clone(tag))
		}
	}
	if out.Identifier == "" || out.Command == "" || out.Title == "" || out.Description == "" || strings.HasPrefix(out.Command, "/") || strings.ContainsFunc(out.Command, unicode.IsSpace) {
		return SlashCommandDefinition{}, errors.New("missing or invalid slash-command field")
	}
	return out, nil
}

func validDeclaration(ev nostr.Event, kind Kind) bool {
	return ev.Kind == nostr.Kind(kind) && ev.CreatedAt > 0 && ev.CreatedAt <= nostr.Now()+600 && ev.CheckID() && ev.VerifySignature()
}
