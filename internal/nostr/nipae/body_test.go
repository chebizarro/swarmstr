package nipae

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestBodyRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		raw       string
		tombstone bool
	}{
		{`{"slug":"mem/example","value":"","profile":{"ignored":true},"metiq":{"version":9007199254740993,"array":[null,{}]}}`, false},
		{`{"slug":"mem/example","value":null,"extension":null}`, true},
		{`{"slug":"core","profile":"ação 🐝","value":false}`, false},
		{`{"slug":"core","profile":""}`, false},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			body, err := DecodeBody([]byte(tc.raw))
			if err != nil || body.IsTombstone() != tc.tombstone {
				t.Fatalf("decode = %#v, %v", body, err)
			}
			wire, err := EncodeBody(body)
			if err != nil {
				t.Fatal(err)
			}
			var got, want map[string]json.RawMessage
			if err := json.Unmarshal(wire, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tc.raw), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("round trip = %s, want %s", wire, tc.raw)
			}
		})
	}
}

func TestBodyInvalid(t *testing.T) {
	for _, wire := range []string{
		`null`, `[]`, `{"Value":null,"slug":"mem/example"}`, `{"slug":"mem/example","value":42}`,
		`{"slug":"mem/example","value":{}}`, `{"slug":"core"}`, `{"slug":"core","profile":null}`,
		`{"slug":"core","profile":[]}`, `{"slug":null,"value":null}`, `{"slug":"mem/Bad","value":null}`,
		`{"slug":"core","profile":"x"} {}`, `{"slug":"core","profile":"x","profile":"x"}`,
		`{"slug":"core","profile":"x","\u0070rofile":"y"}`,
		`{"slug":"core","profile":"x","ext":[{"inner":{"x":0,"x":1}}]}`,
		"{\"slug\":\"mem/example\",\"value\":\"\xff\"}",
	} {
		if _, err := DecodeBody([]byte(wire)); err == nil {
			t.Errorf("decoded invalid body: %q", wire)
		}
	}
	for _, ext := range []map[string]json.RawMessage{
		{"value": json.RawMessage(`null`)}, {"nested": json.RawMessage(`{"x":1,"x":2}`)},
		{"nil": nil}, {"bad": json.RawMessage{'"', 0xff, '"'}},
	} {
		if _, err := EncodeBody(Body{Slug: "mem/example", Extra: ext}); err == nil {
			t.Errorf("encoded invalid extension: %q", ext)
		}
	}
}

func TestBodyPlaintextLimit(t *testing.T) {
	const prefix, suffix = `{"slug":"mem/a","value":"`, `"}`
	value := strings.Repeat("é", (MaxPlaintextBytes-len(prefix)-len(suffix))/2)
	value += strings.Repeat("a", MaxPlaintextBytes-len(prefix)-len(suffix)-len(value))
	for _, extra := range []string{"", "a"} {
		text := value + extra
		raw, encErr := EncodeBody(Body{Slug: "mem/a", Value: &text})
		_, decErr := DecodeBody([]byte(prefix + text + suffix))
		if extra != "" {
			if !errors.Is(encErr, ErrPlaintextTooLarge) || !errors.Is(decErr, ErrPlaintextTooLarge) {
				t.Fatalf("over-limit errors = %v, %v", encErr, decErr)
			}
		} else if encErr != nil || decErr != nil || len(raw) != 65535 {
			t.Fatalf("at-limit size = %d; errors = %v, %v", len(raw), encErr, decErr)
		}
	}
}

func TestSlugGrammar(t *testing.T) {
	maxSlug := "mem/" + strings.Repeat(strings.Repeat("a", 64)+"/", 3) + strings.Repeat("a", 56)
	for _, slug := range []string{"core", "mem/a", "mem/0a", "mem/0a/a_1-2", maxSlug} {
		if !ValidSlug(slug) {
			t.Errorf("rejected %q", slug)
		}
	}
	for _, slug := range []string{"", "Core", "mem/", "mem/_a", "mem/a/-b", "mem/a//b", "mem/a/", "mem/é", "mem/a\n", "mem/" + strings.Repeat("a", 65), maxSlug + "a"} {
		if ValidSlug(slug) {
			t.Errorf("accepted %q", slug)
		}
		if _, err := DeriveAddress([32]byte{}, slug); err == nil {
			t.Errorf("derived invalid slug %q", slug)
		}
	}
}
