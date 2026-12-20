// Package grasp implements a NIP-34 git repository client for GRASP servers.
//
// GRASP (Git Relays Authorized via Signed-Nostr Proofs) is a protocol for
// hosting git repositories on Nostr relays with git smart HTTP access.
// Spec: https://github.com/GRASP-Protocol/grasp
//
// NIP-34 event roles used by this package:
//
//   - Repository announcement (parameterized replaceable)
//   - Repository state announcement (parameterized replaceable)
//   - Patch (git format-patch output)
//   - Pull request
//   - Pull request update
//   - Issue
//   - Status: Open / Applied / Closed / Draft
//   - User GRASP server list
package grasp

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	nostr "fiatjaf.com/nostr"

	"metiq/internal/nostr/events"
	"metiq/internal/nostr/nostrhex"
	"metiq/internal/nostr/relaypool"
)

const (
	// Backward-compatible aliases for shared NIP-34 event kinds.
	KindRepoAnnouncement = int(events.KindRepoAnnouncement)
	KindRepoState        = int(events.KindRepoState)
	KindPatch            = int(events.KindPatch)
	KindPR               = int(events.KindPR)
	KindPRUpdate         = int(events.KindPRUpdate)
	KindIssue            = int(events.KindIssue)
	KindStatusOpen       = int(events.KindStatusOpen)
	KindStatusApplied    = int(events.KindStatusApplied)
	KindStatusMerged     = int(events.KindStatusApplied)
	KindStatusClosed     = int(events.KindStatusClosed)
	KindStatusDraft      = int(events.KindStatusDraft)
	KindGRASPList        = 10317
)

// Repo represents a NIP-34 repository announcement event.
type Repo struct {
	ID             string   `json:"id"`                        // d-tag (kebab-case identifier)
	Name           string   `json:"name,omitempty"`            // human-readable name
	Description    string   `json:"description,omitempty"`     // brief description
	WebURLs        []string `json:"web,omitempty"`             // browsable web URLs
	CloneURLs      []string `json:"clone,omitempty"`           // git clone URLs
	Relays         []string `json:"relays,omitempty"`          // relay URLs for patches/issues
	EarliestCommit string   `json:"earliest_commit,omitempty"` // root commit ID ("euc")
	Maintainers    []string `json:"maintainers,omitempty"`     // additional maintainer pubkeys
	Labels         []string `json:"labels,omitempty"`          // hashtag labels
	PersonalFork   bool     `json:"personal_fork,omitempty"`   // not a maintained repo
	PubKey         string   `json:"pubkey,omitempty"`
	EventID        string   `json:"event_id,omitempty"`
	CreatedAt      int64    `json:"created_at,omitempty"`
}

// Issue represents a NIP-34 issue event.
type Issue struct {
	RepoAddr  string   `json:"repo_addr"`         // "<repo-announcement-kind>:<owner-pubkey>:<repo-id>"
	Subject   string   `json:"subject,omitempty"` // optional subject/title
	Content   string   `json:"content"`           // markdown text
	Labels    []string `json:"labels,omitempty"`
	PubKey    string   `json:"pubkey,omitempty"`
	EventID   string   `json:"event_id,omitempty"`
	CreatedAt int64    `json:"created_at,omitempty"`
}

// Patch represents a NIP-34 patch event.
type Patch struct {
	RepoAddr  string `json:"repo_addr"`           // "<repo-announcement-kind>:<owner-pubkey>:<repo-id>"
	Content   string `json:"content"`             // git format-patch output
	CommitID  string `json:"commit_id,omitempty"` // current commit id
	PubKey    string `json:"pubkey,omitempty"`
	EventID   string `json:"event_id,omitempty"`
	CreatedAt int64  `json:"created_at,omitempty"`
}

// PR represents a NIP-34 pull request event.
type PR struct {
	RepoAddr   string   `json:"repo_addr"` // "<repo-announcement-kind>:<owner-pubkey>:<repo-id>"
	Subject    string   `json:"subject,omitempty"`
	Content    string   `json:"content"`              // markdown description
	CommitTip  string   `json:"commit_tip,omitempty"` // tip commit (c tag)
	CloneURLs  []string `json:"clone_urls,omitempty"` // where to fetch the commit
	BranchName string   `json:"branch_name,omitempty"`
	MergeBase  string   `json:"merge_base,omitempty"`
	Labels     []string `json:"labels,omitempty"`
	PubKey     string   `json:"pubkey,omitempty"`
	EventID    string   `json:"event_id,omitempty"`
	CreatedAt  int64    `json:"created_at,omitempty"`
}

// AnnounceRepo publishes a NIP-34 repository announcement event.
func AnnounceRepo(ctx context.Context, pool *relaypool.Pool, keyer nostr.Keyer, relays []string, r Repo) (string, error) {
	if r.ID == "" {
		return "", fmt.Errorf("grasp: repo ID (d-tag) is required")
	}

	tags := nostr.Tags{{"d", r.ID}}
	if r.Name != "" {
		tags = append(tags, nostr.Tag{"name", r.Name})
	}
	if r.Description != "" {
		tags = append(tags, nostr.Tag{"description", r.Description})
	}
	for _, u := range r.WebURLs {
		tags = append(tags, nostr.Tag{"web", u})
	}
	for _, u := range r.CloneURLs {
		tags = append(tags, nostr.Tag{"clone", u})
	}
	if len(r.Relays) > 0 {
		relayTag := nostr.Tag{"relays"}
		relayTag = append(relayTag, r.Relays...)
		tags = append(tags, relayTag)
	}
	if r.EarliestCommit != "" {
		tags = append(tags, nostr.Tag{"r", r.EarliestCommit, "euc"})
	}
	if len(r.Maintainers) > 0 {
		maintTag := nostr.Tag{"maintainers"}
		maintTag = append(maintTag, r.Maintainers...)
		tags = append(tags, maintTag)
	}
	if r.PersonalFork {
		tags = append(tags, nostr.Tag{"t", "personal-fork"})
	}
	for _, label := range r.Labels {
		tags = append(tags, nostr.Tag{"t", label})
	}

	evt := nostr.Event{
		Kind:      nostr.Kind(events.KindRepoAnnouncement),
		CreatedAt: nostr.Now(),
		Tags:      tags,
		Content:   "",
	}
	if err := keyer.SignEvent(ctx, &evt); err != nil {
		return "", fmt.Errorf("grasp: sign repo announcement: %w", err)
	}
	return publishEvent(ctx, pool, relays, evt)
}

// ListRepos fetches NIP-34 repository announcement events from relays.
// If pubkey is empty, fetches from all authors.
func ListRepos(ctx context.Context, pool *relaypool.Pool, relays []string, pubkey string, limit int) ([]Repo, error) {
	if limit <= 0 {
		limit = 20
	}
	filter := nostr.Filter{
		Kinds: []nostr.Kind{nostr.Kind(events.KindRepoAnnouncement)},
		Limit: limit,
	}
	if pubkey != "" {
		pk, err := nostrhex.PubKey(pubkey)
		if err != nil {
			return nil, fmt.Errorf("grasp: invalid pubkey: %w", err)
		}
		filter.Authors = []nostr.PubKey{pk}
	}

	ctx2, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var repos []Repo
	seen := make(map[string]bool)
	for re := range pool.FetchMany(ctx2, relays, filter, nostr.SubscriptionOptions{}) {
		id := re.Event.ID.Hex()
		if seen[id] {
			continue
		}
		seen[id] = true
		repos = append(repos, decodeRepoEvent(re.Event))
	}
	sort.Slice(repos, func(i, j int) bool {
		return repos[i].CreatedAt > repos[j].CreatedAt
	})
	return repos, nil
}

// CreateIssue publishes a NIP-34 issue event.
func CreateIssue(ctx context.Context, pool *relaypool.Pool, keyer nostr.Keyer, relays []string, issue Issue) (string, error) {
	if err := ValidateRepoAddr(issue.RepoAddr); err != nil {
		return "", fmt.Errorf("grasp: issue: %w", err)
	}
	if issue.Content == "" {
		return "", fmt.Errorf("grasp: content is required for issue")
	}

	ownerPubkey := extractAddrPubkey(issue.RepoAddr)
	tags := nostr.Tags{{"a", issue.RepoAddr}}
	if ownerPubkey != "" {
		tags = append(tags, nostr.Tag{"p", ownerPubkey})
	}
	if issue.Subject != "" {
		tags = append(tags, nostr.Tag{"subject", issue.Subject})
	}
	for _, label := range issue.Labels {
		tags = append(tags, nostr.Tag{"t", label})
	}

	evt := nostr.Event{
		Kind:      nostr.Kind(events.KindIssue),
		CreatedAt: nostr.Now(),
		Tags:      tags,
		Content:   issue.Content,
	}
	if err := keyer.SignEvent(ctx, &evt); err != nil {
		return "", fmt.Errorf("grasp: sign issue: %w", err)
	}
	return publishEvent(ctx, pool, relays, evt)
}

// ListIssues fetches NIP-34 issue events for a repository.
func ListIssues(ctx context.Context, pool *relaypool.Pool, relays []string, repoAddr string, limit int) ([]Issue, error) {
	if err := ValidateRepoAddr(repoAddr); err != nil {
		return nil, fmt.Errorf("grasp: list issues: %w", err)
	}
	if limit <= 0 {
		limit = 20
	}
	filter := nostr.Filter{
		Kinds: []nostr.Kind{nostr.Kind(events.KindIssue)},
		Tags:  nostr.TagMap{"a": []string{repoAddr}},
		Limit: limit,
	}

	ctx2, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var issues []Issue
	seen := make(map[string]bool)
	for re := range pool.FetchMany(ctx2, relays, filter, nostr.SubscriptionOptions{}) {
		id := re.Event.ID.Hex()
		if seen[id] {
			continue
		}
		seen[id] = true
		issues = append(issues, decodeIssueEvent(re.Event))
	}
	sort.Slice(issues, func(i, j int) bool {
		return issues[i].CreatedAt > issues[j].CreatedAt
	})
	return issues, nil
}

// SubmitPatch publishes a NIP-34 patch event.
func SubmitPatch(ctx context.Context, pool *relaypool.Pool, keyer nostr.Keyer, relays []string, patch Patch) (string, error) {
	if err := ValidateRepoAddr(patch.RepoAddr); err != nil {
		return "", fmt.Errorf("grasp: patch: %w", err)
	}
	if patch.Content == "" {
		return "", fmt.Errorf("grasp: content (git format-patch output) is required")
	}

	ownerPubkey := extractAddrPubkey(patch.RepoAddr)
	tags := nostr.Tags{
		{"a", patch.RepoAddr},
		{"t", "root"},
	}
	if ownerPubkey != "" {
		tags = append(tags, nostr.Tag{"p", ownerPubkey})
	}
	if patch.CommitID != "" {
		tags = append(tags, nostr.Tag{"commit", patch.CommitID})
		tags = append(tags, nostr.Tag{"r", patch.CommitID})
	}

	evt := nostr.Event{
		Kind:      nostr.Kind(events.KindPatch),
		CreatedAt: nostr.Now(),
		Tags:      tags,
		Content:   patch.Content,
	}
	if err := keyer.SignEvent(ctx, &evt); err != nil {
		return "", fmt.Errorf("grasp: sign patch: %w", err)
	}
	return publishEvent(ctx, pool, relays, evt)
}

// CreatePR publishes a NIP-34 pull request event.
func CreatePR(ctx context.Context, pool *relaypool.Pool, keyer nostr.Keyer, relays []string, pr PR) (string, error) {
	if err := ValidateRepoAddr(pr.RepoAddr); err != nil {
		return "", fmt.Errorf("grasp: PR: %w", err)
	}

	ownerPubkey := extractAddrPubkey(pr.RepoAddr)
	tags := nostr.Tags{{"a", pr.RepoAddr}}
	if ownerPubkey != "" {
		tags = append(tags, nostr.Tag{"p", ownerPubkey})
	}
	if pr.Subject != "" {
		tags = append(tags, nostr.Tag{"subject", pr.Subject})
	}
	if pr.CommitTip != "" {
		tags = append(tags, nostr.Tag{"c", pr.CommitTip})
	}
	for _, u := range pr.CloneURLs {
		tags = append(tags, nostr.Tag{"clone", u})
	}
	if pr.BranchName != "" {
		tags = append(tags, nostr.Tag{"branch-name", pr.BranchName})
	}
	if pr.MergeBase != "" {
		tags = append(tags, nostr.Tag{"merge-base", pr.MergeBase})
	}
	for _, label := range pr.Labels {
		tags = append(tags, nostr.Tag{"t", label})
	}

	evt := nostr.Event{
		Kind:      nostr.Kind(events.KindPR),
		CreatedAt: nostr.Now(),
		Tags:      tags,
		Content:   pr.Content,
	}
	if err := keyer.SignEvent(ctx, &evt); err != nil {
		return "", fmt.Errorf("grasp: sign PR: %w", err)
	}
	return publishEvent(ctx, pool, relays, evt)
}

// ── helpers ───────────────────────────────────────────────────────────────────

func decodeRepoEvent(ev nostr.Event) Repo {
	r := Repo{
		PubKey:    ev.PubKey.Hex(),
		EventID:   ev.ID.Hex(),
		CreatedAt: int64(ev.CreatedAt),
	}
	for _, tag := range ev.Tags {
		if len(tag) < 2 {
			continue
		}
		switch tag[0] {
		case "d":
			r.ID = tag[1]
		case "name":
			r.Name = tag[1]
		case "description":
			r.Description = tag[1]
		case "web":
			r.WebURLs = append(r.WebURLs, tag[1:]...)
		case "clone":
			r.CloneURLs = append(r.CloneURLs, tag[1:]...)
		case "relays":
			r.Relays = append(r.Relays, tag[1:]...)
		case "maintainers":
			r.Maintainers = append(r.Maintainers, tag[1:]...)
		case "r":
			if len(tag) >= 3 && tag[2] == "euc" {
				r.EarliestCommit = tag[1]
			}
		case "t":
			if tag[1] == "personal-fork" {
				r.PersonalFork = true
			} else {
				r.Labels = append(r.Labels, tag[1])
			}
		}
	}
	return r
}

func decodeIssueEvent(ev nostr.Event) Issue {
	issue := Issue{
		PubKey:    ev.PubKey.Hex(),
		EventID:   ev.ID.Hex(),
		Content:   ev.Content,
		CreatedAt: int64(ev.CreatedAt),
	}
	for _, tag := range ev.Tags {
		if len(tag) < 2 {
			continue
		}
		switch tag[0] {
		case "a":
			issue.RepoAddr = tag[1]
		case "subject":
			issue.Subject = tag[1]
		case "t":
			issue.Labels = append(issue.Labels, tag[1])
		}
	}
	return issue
}

// ValidateRepoAddr checks that a NIP-34 repository address has the correct
// format: "<repo-announcement-kind>:<hex-pubkey>:<repo-id>".
// Returns a descriptive error if the format is wrong.
func ValidateRepoAddr(addr string) error {
	repoKindPrefix := strconv.Itoa(int(events.KindRepoAnnouncement))
	format := repoKindPrefix + ":<owner-hex-pubkey>:<repo-id>"
	if addr == "" {
		return fmt.Errorf("repo_addr is empty — expected format: %s", format)
	}
	parts := strings.SplitN(addr, ":", 3)
	if len(parts) != 3 {
		return fmt.Errorf("repo_addr %q has %d colon-separated parts, expected 3 (format: %s)", addr, len(parts), format)
	}
	if parts[0] != repoKindPrefix {
		return fmt.Errorf("repo_addr kind prefix is %q, expected %q (format: %s)", parts[0], repoKindPrefix, format)
	}
	if len(parts[1]) != 64 {
		return fmt.Errorf("repo_addr pubkey %q is %d chars, expected 64-char hex pubkey", parts[1], len(parts[1]))
	}
	for _, c := range parts[1] {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return fmt.Errorf("repo_addr pubkey %q contains non-hex character %q — must be lowercase hex", parts[1], string(c))
		}
	}
	if parts[2] == "" {
		return fmt.Errorf("repo_addr repo-id (d-tag) is empty — expected format: %s", format)
	}
	return nil
}

// extractAddrPubkey extracts the pubkey from a NIP-34 address "<kind>:<pubkey>:<d-tag>".
func extractAddrPubkey(addr string) string {
	parts := strings.SplitN(addr, ":", 3)
	if len(parts) >= 2 {
		return parts[1]
	}
	return ""
}

func publishEvent(ctx context.Context, pool *relaypool.Pool, relays []string, evt nostr.Event) (string, error) {
	if len(relays) == 0 {
		return "", fmt.Errorf("no relays configured — set relays in config or pass relay URLs explicitly")
	}
	published := false
	var errs []string
	for result := range pool.PublishMany(ctx, relays, evt) {
		if result.Error == nil {
			published = true
		} else {
			errs = append(errs, fmt.Sprintf("%s: %v", result.RelayURL, result.Error))
		}
	}
	if !published {
		if ctx.Err() != nil {
			return "", fmt.Errorf("publish timed out or was cancelled (tried %d relays: %s)", len(relays), strings.Join(errs, "; "))
		}
		if len(errs) == 0 {
			return "", fmt.Errorf("no relay accepted the event (tried %d relays, no error details returned)", len(relays))
		}
		return "", fmt.Errorf("all %d relays rejected the event: %s", len(relays), strings.Join(errs, "; "))
	}
	return evt.ID.Hex(), nil
}

// MarshalJSON serializes a value as indented JSON string.
func MarshalJSON(v any) string {
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}
