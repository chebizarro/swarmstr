# Desktop config and credential contracts

`config.desktopSchema` describes only verified leaf fields. `config.desktopGet` returns the matching projection and its optimistic revision. A sensitive `present` flag means a value/reference is configured, not that it was resolved or accepted by a service. An empty `agent.default_model` leaves model selection to the existing daemon/agent defaults. Operator read access does not imply access to legacy config reads.

Submit a single `config.desktopPatch` with the reviewed `baseHash` and distinct `{path,value}` assignments. Always send `restart: "defer"` from the desktop. On conflict fetch a new snapshot and require user review; on an indeterminate write reconcile touched values before making another submission. A restart-required write can be durable before all running components use it. `config.updated` invalidates the snapshot, never carries config values, and does not acknowledge a particular client submission.

## Credential entry: two separate operations

1. Use authenticated `secrets.store.set` with `kind: "secret"`, a **new**, user-approved entry name, and the credential entered in a secure field. Do not send credentials as `kind: "env"`; the legacy list contract returns env-kind values. Do not use `secrets.resolve`.
2. Use authenticated admin `config.desktopSetCredential` with `{baseHash, kind, target, secretName, restart: "defer"}`. This associates a name from the protected store with one existing runtime config target. It stores no credential value in the runtime document and returns only `{ok,hash,restart_pending}`. No generic field selection or section replacement is supported.

If step 2 is rejected after step 1 succeeds, report the entry by name as unassociated with the requested target. `secrets.store.list` shows its presence without its secret value. Offer explicit `secrets.store.delete` of the newly created entry if the user does not want to retain it for a reviewed retry. Never delete an existing/shared entry automatically or treat loss of the association reply as proof it failed. Do not save credentials or stage an association offline.

## Writer and adapter audit

| Target | Existing writer / consumer | Desktop boundary |
|---|---|---|
| Provider | Legacy config replacement accepts `providers.*.api_key` as a string and named session profiles already resolve env references. The normal configured runtime otherwise treats that string as the effective key. | Existing `openai` entry with a single API-key slot only. The setter stores `stored:NAME`; normal, fallback-chain, and pinned provider construction resolve it through the protected store. A missing stored credential is not passed to the provider or replaced by an env credential. The setter does not replace a key pool. Restart if reported; running providers may retain credentials until rebuilt. |
| Channel | Legacy runtime config writes channel config maps. Both configured account start and account-scoped actions already resolve structured top-level store refs. | For existing Slack, Discord or Mattermost accounts, associate the declared `bot_token` slot with `{source:"store",provider:"gateway-store",id:"NAME"}` (the gateway-store provider is selected by the daemon). A connected account may need stop/start to replace its live credential; no reconnect is implied by the association. Native Nostr, nested fields, and other plugin-specific flows are not generic token editors. |
| MCP | `mcp.put` can replace a server entry including `oauth.client_secret_ref`; OAuth start/refresh had legacy literal/env resolution. Transport header and process-env maps are separate writer surfaces. | For an existing daemon-configured OAuth server, assign `oauth.client_secret_ref` without rewriting the server. OAuth start/refresh resolve `stored:NAME` in preference to old credentials and fail if the reference is unavailable. This does not authorize, refresh, or reauthenticate a server. Header/env credentials, imported definitions, and non-OAuth servers are not enabled by this contract. |

The `stored:` syntax is only resolved at the audited credential boundaries, not by generic `secrets.resolve`. Compatibility writers remain available to their existing callers, but desktop forms must not round-trip their redacted results. New adapter targets require an explicit writer and consumer audit before they can be exposed.
