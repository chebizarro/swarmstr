# Phase 4.5: skill ingestion and OpenClaw manifest classification

Reference revision: OpenClaw `6462ce248`, `docs/plugins/manifest/{capabilities,surfaces,setup-and-auth}.md`. These classifications describe host contracts, not grants. None of these OpenClaw declarations enables Metiq execution simply by appearing in a manifest.

| OpenClaw declaration | Metiq classification | Boundary |
|---|---|---|
| `contracts.trustedToolPolicies` | Unsupported | Managed pre-tool authority is host-owned. Neither Goja nor Node plugins enter a trusted tier based on a manifest claim. |
| `contracts.agentToolResultMiddleware` | Planned | A restricted result transform could be hosted in Goja/Node, but needs explicit runtime registration, redaction and lifecycle ordering. Not interchangeable with observational hooks. |
| `contracts.subagentProfiles` | Planned | Metiq has native profiles, but a plugin registration contract must preserve creator authority, budgets and inheritance. Do not translate automatically. |
| `contracts.externalAuthProviders` | Unsupported | No plugin-to-vault external profile resolver contract. Ordinary model provider registration does not grant credential ownership. |
| `contracts.documentExtractors`, `contracts.webContentExtractors` | Planned | Bounded extraction can be hosted behind typed inputs/outputs; fetch, filesystem, egress and sandbox policy remain host-owned. No execution from declaration alone. |
| Activation triggers | Planned | Require a typed translation to supported activation points. Do not run startup or arbitrary channel code based on an OpenClaw activation field. |
| UI surfaces | Unsupported | OpenClaw UI registries are not a Metiq Goja/Node hosting contract. Display metadata is not permission to render or call anything. |

## Skill activation

`allowed-tools` and `paths` are Claude Code–derived string lists, not OpenClaw metadata. No ordinary prompt discovery activates a skill with either restriction. Invoke restricted skills explicitly as `/<skill-key> [--path <workspace-relative-path>] <args>`; a path-scoped skill requires the path operand. A path is an activation predicate, never a grant. Matching uses the symlink-resolved workspace-relative path with `/`, segment globs and recursive `**`. An empty path list never matches. An empty tool list allows no tool calls during explicit activation. Tool names are exact, and this filter can only remove tools from the session executor.

OpenClaw `command-dispatch: tool` passes `command`, `commandName` and `skillName` to one existing session tool without sampling; empty `command-arg-mode` means `raw`. Invocation still uses Metiq tool hooks and policy. `always` bypasses missing soft requirements, not `os`, enabled state or allowlists. Dependency installers remain opt-in; ingestion never runs one.

## Pinned imports

Use `metiq skills digest <reviewed-directory>` to calculate a content pin, then `metiq skills ingest --source local --origin <directory> --name <skill-key> --sha256 <pin>`. Git requires credential-free HTTPS and a full commit via `--revision`; ClawHub supports its public versioned ZIP endpoint. A checked-out Claude-format marketplace can select a local path or an HTTPS `url`/`git-subdir` entry pinned to a commit. The selected directory must itself be a skill; importing a multi-skill plugin and running its hooks are out of scope. Use an independently reviewed pin, not a digest supplied solely by the artifact source.

The private staging tree is linted and published together with `skill.lock.json`. The lockfile records source, origin, pin, lint result and **untrusted** status; lint is not a malware verdict or publisher attestation. A pin mismatch, scan error, or configured verifier rejection keeps the active tree unchanged. A missing lockfile on a manually installed skill is unknown provenance. Imports never overwrite existing skills; replacement requires an explicit operator decision. No auth tokens, URL userinfo, or query credentials belong in source records.

Set `METIQ_SKILL_INSTALL_POLICY` in the operator's CLI or daemon environment to the absolute path of a trusted executable. It reads one bounded JSON request on stdin (`event: before_install`, `protocolVersion: 1`) and can return `{"decision":"allow"}` on stdout to approve, or `{"decision":"warn","reason":"review this warning"}` to require a one-time acknowledgement. Ingestion calls it after pin and lint checks but before publishing; dependency installation calls it before launching the selected installer. Imported skills cannot execute dependency installers without it. The policy process inherits no environment or arguments, and the executable and its parent directories are checked for ownership and write permissions. Malformed output, refusal, timeouts and execution errors deny the operation. Warnings without a nonempty reason of at most 4096 bytes, or without explicit acknowledgement, also deny.

- **CLI:** `metiq skills ingest` prompts only when stdin and stderr are terminals. The default answer is no.
- **Gateway:** Before starting a skill dependency install or library publication, opt in with `operator.input.list` on the paired operator connection that will submit it (requires `operator.approvals` in addition to the install method’s scope). Display the `skill-warning` event with its target, operation, digest when supplied, and reason. Resolve with an explicit `accept` and no content to continue that invocation. Decline, cancellation, or loss of the initiating install connection denies the operation. No reusable grant or retry flag exists.
- **Linux and macOS:** The verifier checks the executable and ancestor ownership/modes; inability to verify them denies the configured policy. Other Unix builds use the same checks.
- **Windows and other non-Unix builds:** Executable ownership verification is unavailable. Any configured external install policy fails closed; neither acknowledgement nor an allow result bypasses verification.

Private ClawHub artifacts, publisher identity verification and hub-specific discovery are not implemented here.

### Gateway skill library

The gateway library stores immutable trees with `skill.lock.json` beside a
daemon-owned atomic index. Publication requires an authenticated personal
profile and scans the exact bytes; a configured `METIQ_SKILL_INSTALL_POLICY`
must allow them or issue a warning the publishing operator explicitly acknowledges. No uploaded executable bits or dependencies are activated.

For `skills.library.import`, provision an operator-owned pin under
`extra.skills.libraryImports.<source-slug>` with `origin` (credential-free
HTTPS), `version`, and `sha256` (the 4.5 tree digest). An optional absolute
`mirrorDir` supplies bytes offline without replacing the provenance check.
A selector with no version uses that configured pin, not a mutable "latest".
The staged release must have the expected ClawHub skill key.

Native differences: publication does not auto-attach a private skill to new
sessions; attach an exact revision explicitly. Next-turn consumption is in
the managed run path and is prompt-only. Command dispatch, automatic dependency
installation, and executable support files do not acquire execution authority.
Revoking visibility or disabling a skill makes its affected pins ineligible;
a stale or modified revision is never replaced with the latest bytes. Upload
handles are bounded, profile-scoped, and process-local.
