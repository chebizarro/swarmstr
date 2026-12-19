package toolbuiltin

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip22"
	"metiq/internal/testutil"

	"metiq/internal/agent"
)

func TestNIP22KindOneReplyWire(t *testing.T) {
	url := testutil.NewTestRelay(t)
	author := testutil.NewTestKeyPair(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	root := nostr.Event{Kind: nostr.KindTextNote, CreatedAt: nostr.Now(), Content: "root"}
	author.SignEvent(t, &root)
	legacy := nostr.Tags{{"E", root.ID.Hex(), url, "1"}}
	if p, ok := nip22.GetThreadRoot(legacy).(nostr.EventPointer); !ok || p.ID != root.ID {
		t.Fatal("legacy root ID no longer readable")
	}
	pool := nostr.NewPool()
	defer pool.Close("test done")
	tools := agent.NewToolRegistry()
	RegisterNIPTools(tools, NostrToolOpts{Keyer: author.Keyer, Relays: []string{url}})
	_, err := tools.Execute(ctx, agent.ToolCall{Name: "nostr_comment", Args: map[string]any{"root_id": root.ID.Hex(), "root_kind": float64(nostr.KindTextNote), "root_relay": url, "root_pubkey": author.PubKeyHex(), "content": "reply"}})
	if err != nil {
		t.Fatal(err)
	}
	filter := nostr.Filter{Kinds: []nostr.Kind{nostr.KindComment}, Authors: []nostr.PubKey{author.PublicKey}, Tags: nostr.TagMap{"E": []string{root.ID.Hex()}}}
	n := 0
	for got := range pool.FetchMany(ctx, []string{url}, filter, nostr.SubscriptionOptions{}) {
		n++
		ev := got.Event
		parent, ok := nip22.GetImmediateParent(ev.Tags).(nostr.EventPointer)
		if !ok || parent.ID != root.ID || !ev.CheckID() || !ev.VerifySignature() || !ev.Tags.ContainsAny("K", []string{"1"}) || !ev.Tags.ContainsAny("k", []string{"1"}) || !ev.Tags.ContainsAny("P", []string{author.PubKeyHex()}) || !ev.Tags.ContainsAny("p", []string{author.PubKeyHex()}) {
			t.Fatalf("bad kind-1111 reply: %+v", ev)
		}
	}
	if n != 1 {
		t.Fatalf("got %d replies; want one", n)
	}
}

func TestRegisterNIPTools_RegistersDeleteAliasesWithDefinitions(t *testing.T) {
	tools := agent.NewToolRegistry()
	RegisterNIPTools(tools, NostrToolOpts{})

	defs := tools.Definitions()
	hasDelete := false
	hasEventDelete := false
	hasArticlePublish := false
	hasReport := false
	for _, d := range defs {
		switch d.Name {
		case "nostr_delete":
			hasDelete = true
		case "nostr_event_delete":
			hasEventDelete = true
		case "nostr_article_publish":
			hasArticlePublish = true
		case "nostr_report":
			hasReport = true
		}
	}
	if !hasDelete {
		t.Fatal("nostr_delete definition missing")
	}
	if !hasEventDelete {
		t.Fatal("nostr_event_delete definition missing")
	}
	if !hasArticlePublish {
		t.Fatal("nostr_article_publish definition missing")
	}
	if !hasReport {
		t.Fatal("nostr_report definition missing")
	}
}

func TestArticleHelpers_ExtractSummaryImageAndTags(t *testing.T) {
	md := "# Title\n\n![hero](https://img.example/hero.png)\n\nThis is a long body about #Nostr and #AI agents."
	if got := firstMarkdownImage(md); got != "https://img.example/hero.png" {
		t.Fatalf("unexpected image: %q", got)
	}
	s := autoArticleSummary(md)
	if s == "" {
		t.Fatal("expected summary")
	}
	tags := inferHashtags(md)
	if len(tags) != 2 || tags[0] != "nostr" || tags[1] != "ai" {
		t.Fatalf("unexpected tags: %v", tags)
	}
}

func TestNostrEventDelete_NoRelaysValidation(t *testing.T) {
	tools := agent.NewToolRegistry()
	RegisterNIPTools(tools, NostrToolOpts{})

	_, err := tools.Execute(context.Background(), agent.ToolCall{
		Name: "nostr_event_delete",
		Args: map[string]any{"ids": []any{"deadbeef"}},
	})
	if err == nil || !strings.HasPrefix(err.Error(), "nostr_event_delete_error:") {
		t.Fatalf("expected no-relays error, got: %v", err)
	}
}

func TestNostrReport_TargetValidation(t *testing.T) {
	tools := agent.NewToolRegistry()
	RegisterNIPTools(tools, NostrToolOpts{Relays: []string{"wss://example.com"}})

	_, err := tools.Execute(context.Background(), agent.ToolCall{
		Name: "nostr_report",
		Args: map[string]any{"report_type": "spam"},
	})
	if err == nil || !strings.HasPrefix(err.Error(), "nostr_report_error:") {
		t.Fatalf("expected target validation error, got: %v", err)
	}
}

func TestNostrEventDelete_MissingIDsValidation(t *testing.T) {
	tools := agent.NewToolRegistry()
	RegisterNIPTools(tools, NostrToolOpts{Relays: []string{"wss://example.com"}})

	_, err := tools.Execute(context.Background(), agent.ToolCall{Name: "nostr_event_delete", Args: map[string]any{}})
	if err == nil {
		t.Fatal("expected ids-required error")
	}
	var execErr *agent.ToolExecutionError
	if !errors.As(err, &execErr) || execErr.Phase != agent.ToolExecutionPhaseSchemaValidation {
		t.Fatalf("expected schema validation error, got: %T %v", err, err)
	}
	if !strings.Contains(err.Error(), "missing properties") {
		t.Fatalf("expected required-field validation detail, got: %v", err)
	}
}
