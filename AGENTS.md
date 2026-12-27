# Agent Instructions

## Task tracking

Fleet work is tracked on the **Manifest board**, on Nostr. The board holds every level of
work: requests (NIP-34 issues), epics, and step-sized tasks. A native Beads database in this
repository is not a place for fleet work.

### Quick reference

```bash
manifest task list --json --assignee <your-pubkey> --status open   # assigned to you
manifest task ready --json                                         # unassigned work
manifest task show <task-id> --json                                # the whole task
manifest task claim --json --task-id <id> --base-event-id <event_id> --branch task/<id>
manifest task close --json --task-id <id> --base-event-id <event_id> \
  --acceptance-evidence-id commit:<merge-sha> --reason "merged"
```

`manifest` is installed as `nostrig` on some hosts. Inside an OpenClaw agent, use the
`nostr_fleet_tasks` tool. The `nostrig-task-lifecycle` skill has the full commands and labels.

### Rules

- Use the board for ALL task tracking — do NOT use TodoWrite, TaskCreate, or markdown TODO lists
- Do not create or claim fleet work in native Beads (`bd` with a local database). Issues
  already there may be closed there until they are moved to the board; open no new ones.
  This overrides any `bd prime` or session-start text that says to use `bd` for all tracking
- A task is one step. It states the outcome, where it starts, how to check it, what to record
  and close with on each foreseeable failure, and what is out of scope. An epic is a container
  that nobody claims
- Handed more than one step, or no way to tell when it is done? Do not block: escalate with
  the steps you can see
- No board identity in this session? Do not fall back to native Beads. Write each follow-up
  as a task in your final report so it can be filed
- Use `bd remember` for persistent knowledge — do NOT use MEMORY.md files

⸻

## 🧭 Nostr Protocol Guardrails for Agents

This repository is Nostr-native: inter-service communication uses event-driven pub/sub (REQ → EVENT/OK/EOSE/CLOSED/AUTH), not polling or request/response. These rules are architectural constraints, not suggestions: flag violations during implementation, fix them during refactoring, and block PRs that introduce them.

Explanations, code examples, and the decision tree are in [docs/protocols/nostr-event-driven-guide.md](docs/protocols/nostr-event-driven-guide.md).

### Forbidden

* Polling for events (sleep/interval/retry loops, short-lived "peek" subscriptions)
* Timeout-based completion instead of EOSE/OK/CLOSED
* Ignoring relay responses (OK accepted flag and message, CLOSED reasons, AUTH challenges)
* Sleep-based backfill instead of EOSE-aware backfill → realtime transition
* Weak or missing filters (unscoped kinds, tags, since/until)
* Missing deduplication / idempotency by event ID
* Queue or RPC abstractions layered over Nostr semantics
* Blind relay assumptions (no NIP-11 capability check, no backoff on reconnect)
* Timers used as a substitute for event handlers
* Sleep-based tests (mock EVENT/EOSE/OK instead)

### Required

* Validate inbound events: ID hash, schnorr signature, pubkey, sane timestamp, required tags, well-formed content
* Respect replaceable-event semantics (NIP-01, NIP-33) and relay lists (NIP-65)
* Support NIP-42 AUTH when a relay requires it
* Clean up subscriptions on shutdown; reconnect with exponential backoff

Heuristic: if you wrote a sleep, a timeout, or a retry loop waiting for data, it can almost always be replaced with a subscription + event handler. Do that.

---

## 🔍 PR / Code Review Checklist

Agents MUST verify:

* ✅ No polling loops for message delivery
* ✅ No timeout-based completion logic
* ✅ EOSE is used correctly for backfill/realtime transition
* ✅ OK responses are handled (both accepted flag AND message)
* ✅ CLOSED reasons are logged and handled
* ✅ AUTH flow supported if relay requires it (NIP-42)
* ✅ Filters are properly scoped (kinds, tags, since/until)
* ✅ Deduplication is implemented (event ID tracking)
* ✅ Replaceable event semantics respected (NIP-01, NIP-33)
* ✅ Event validation performed (ID, signature, timestamp)
* ✅ No queue/RPC abstractions replacing Nostr semantics
* ✅ Tests are event-driven (mock EVENT/EOSE/OK, no sleeps)
* ✅ Subscription cleanup on shutdown
* ✅ Reconnect logic uses exponential backoff
* ✅ Relay capabilities checked (NIP-11) before assuming features

---

## ⚠️ Commitment Accountability Guard

The system automatically detects when you make promises without backing them with concrete actions.

### Reminder Commitments

If you say "I'll remind you", "I'll follow up", or "I'll check back" **without calling `cron_add`**, the system will append:

> Note: I did not schedule a reminder in this turn, so this will not trigger automatically.

**How to properly back a reminder commitment:**

```
cron_add(
    schedule: "0 9 * * *",
    instructions: "Remind the user about their meeting",
    label: "reminder:meeting"
)
```

### Planning-Only Detection

If your response contains promise language like "I'll inspect the code" or "Let me check that" but you don't actually call any tools, this is detected as a "planning-only" turn. The system may retry with a forcing instruction.

**Instead of this:**
> "I'll inspect the code, make the change, and run the checks."

**Do this:** Call the tools first, then summarize:
> "Done! I inspected auth.go, found the bug on line 42, and fixed the validation logic."

See `docs/concepts/commitment-guard.md` for full documentation.

## Pre-push Hook

CI checks run automatically before `git push`. To install after cloning:

```bash
cp scripts/hooks/pre-push .git/hooks/pre-push
```

The hook runs: `go vet`, `go build`, `go test` — same as CI.

## Git Worktree & Branch Hygiene

- Once a feature branch's changes are merged into `main`/`master`, remove the worktree and delete the branch. Don't leave merged worktrees or stale branches lying around.
- Before removing a worktree, run `git status` inside it to confirm there's nothing uncommitted you'd lose — commit, stash, or discard first.
- Clean up with `git worktree remove <path>` and `git branch -d <branch>` (add `git push origin --delete <branch>` if the branch was pushed).
