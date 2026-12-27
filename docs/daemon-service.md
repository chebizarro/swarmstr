# Local Metiq daemon service

Manual `metiq daemon start|stop|restart|status` is unchanged by service registration. To opt into supervisor ownership, use:

```sh
metiq daemon install --bin /absolute/path/to/metiqd [--autostart]
metiq daemon start --service
metiq daemon status --service --json
metiq daemon restart --service
metiq daemon stop --service
metiq daemon uninstall
```

`install` registers without launching. It enables start at login only with `--autostart`, which `metiq onboard` passes when you accept the background service. Finish local onboarding and preflight before requesting `start`. Stop a manual daemon before requesting service start. Bundling the binaries does not register or start a service; clients using a remote profile must not invoke these local operations implicitly.

`register-service` and `unregister-service` are aliases. Registration takes `--bin`, `--bootstrap`, `--config`, and `--log-file`; Unix defaults are the sibling or PATH binary and the corresponding files under `~/.metiq`. Paths are resolved to absolute paths; do not pass credentials on the command line. PID file and admin API flags belong to manual mode; the supervisor tracks service PIDs itself. Uninstall removes the owned registration and stops its process; it does not delete configuration, logs, state or migration backups.

- **Linux:** Uses the user's systemd manager and `${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/metiqd.service`. No root service or linger. `--autostart` adds `[Install] WantedBy=default.target` and runs `systemctl --user enable` (start at login, not at boot without a session); reinstalling without it or uninstalling disables it again. The packaged/shipped and default shell-installer legacy templates are recognized by their directives, not just their filename. Stop a recognized legacy service yourself, then run `metiq daemon install --reconcile-legacy` to save `metiqd.service.legacy-backup`, disable the old boot/login activation, and replace the registration. A customized unit, mask or override is a conflict; review it before migrating manually.
- **macOS:** Uses the logged-in GUI user and `~/Library/LaunchAgents/com.metiq.metiqd.plist`. Start explicitly loads the job if needed and requests a launch. Stop unloads the job but retains its plist so it can be started again. Registration sets `RunAtLoad` only with `--autostart` (start at login) and never sets `KeepAlive`.
- **Windows:** Manual mode remains an option without elevation. SCM registration requires an elevated terminal, `--service-identity "NT SERVICE\Metiqd"`, and explicit absolute `--state-home` and `--bootstrap` paths. Provision a local, dedicated service home and a separately onboarded service bootstrap; grant the virtual account read/execute on the binary, read on its bootstrap, and write access to the service state/log locations. Protect those locations and the binary from modification by untrusted users. No ACLs or secrets are copied from the interactive account. Default config/log/state are under `<state-home>\.metiq`. To change SCM registration options, uninstall and reinstall; data is retained. `--autostart` does not change the SCM start type. SCM changes require elevation; status depends on SCM query permissions.

## Desktop-managed service boundary (W8.1)

The [desktop plan (DD3)](plans/metiq-desktop-app-2026-12-24.md#dd3-desktop-onboarding-and-supervisor-ownership)
allows one desktop-managed local instance per OS user. Use the verified CLI
by absolute path and target the registered local instance, never an arbitrary
loopback endpoint or the currently selected remote profile. Additional
instances are externally provisioned with separate state homes, keys,
endpoints and locks; see [Multiple Instances](gateway/multiple-gateways.md).
Linux retains the systemd user unit and macOS retains the launchd agent.
Daemon start at login is separate from desktop app autostart.

The desktop service controls require an initial status check. They never
retry a mutation automatically. After a missing, failed or malformed mutation
receipt, the adapter checks status once under the same operation lock. If
that also fails, check status explicitly before attempting another change.
Supervisor state is not gateway readiness. Controls do not change the
selected connection, enable login activation, or remove local data.

### Linux

Connections → **Local Metiq Service** uses `/usr/bin/metiq` in OS packages.
The desktop package, authenticated by the signed release manifest, embeds
SHA-256 pins from the exact pair staged into its matching `metiq` package.
The app checks those pins, root ownership, executable mode and protected
parent directories. The package files have no separate executable signature.

An unpackaged desktop build instead uses the default `~/.local` installer
prefix. It checks the expected stable links and resolves the active paired
generation, verifies its retained manifest signature with pinned release
keys, then checks the archive digest and the installed CLI against its archive
member. Install and onboarding also verify the daemon. Standalone builds do
not fall back to unsigned files or `PATH`; install a signed generation first.

**DD8 evaluation (swarmstr-5v4ua.46):** `AdwPreferencesGroup`, `AdwActionRow`,
`AdwComboRow` and `GtkButton` supply the existing preferences layout, labeled
status, keyboard-operable selection and explicit activation. The toolkit
composition fits without an external widget or manifest exception.

### macOS

App Settings → **Local Metiq Service** uses the verified active generation
under `~/.local`. On first launch the app verifies both nested helpers before
requesting self-install. The app checks path ownership, modes and ACLs, then
validates the exact helper with Security.framework against the Developer ID
team and helper identifiers from the bundled release identity. Install also
verifies the paired daemon and registers the stable launcher. Debug builds
can opt in to unsigned bundled helpers by launching with
`METIQ_DEV_UNSIGNED_HELPERS=1`; the title marks this mode, ownership checks
still apply, and it never self-installs that pair. Release builds ignore it.

**DD8 evaluation (swarmstr-5v4ua.46):** SwiftUI `Section`, `LabeledContent`,
`Picker` and `Button` fit the existing settings form and supply native
labeling and keyboard navigation. No external widget or manifest exception.

### Windows user task

Connections → **Local Metiq Service** invokes the CLI at
`%USERPROFILE%\AppData\Local\Metiq\Helpers\metiq.exe`. Use a stable, local,
non-reparse directory with a protected owner/DACL. The app checks
Authenticode trust and the verified leaf's SHA-256 certificate fingerprint
against the embedded release identity. The verified file stays open without
write/delete sharing through the invocation. Debug builds may explicitly use
`METIQ_DEV_UNSIGNED_HELPERS=1`; the title marks this mode and ACL checks still
apply. Release builds ignore it. A successful start or restart receipt is
followed by an independently verified status call; a queued or stopped task
is not reported as running.

**DD8 evaluation (swarmstr-5v4ua.46):** WinUI `TextBlock`, `ComboBox` and
`Button` provide a labeled, keyboard-operable selection and explicit command,
with status marked as a polite live region. No external widget or manifest
exception.

`metiq daemon … --user-task --json`
manages the per-user `Metiqd-<SID>` Task Scheduler registration for the current
interactive user without elevation. It is demand-start unless a logon
trigger is explicitly requested with `install --autostart`. Use `install`,
`start`, `status`, `stop`, `restart`, or `uninstall`. Registration uses the
current Windows profile for state; `--state-home` and `--service-identity`
are SCM-only. The CLI verifies the principal, action and absolute paths,
refuses foreign registrations and never falls back to a Startup-folder
shortcut. Stop uses a same-user local cancellation pipe and confirms process
exit. If startup has not exposed the pipe yet, query status before retrying. Existing elevated SCM behavior is unchanged
and remains externally administered.

For fresh local setup, the planned wizard (W8.2) uses the
[private handoff](security/pre-identity-onboarding.md#planned-desktop-handoff-w21)
(W2.1). After activation, pair explicitly on the normal gateway endpoint and
store the device token before saving the profile. Close the handoff pipe,
confirm the child exited and released the state lock, then register and start
the supervisor and authenticate again. Service registration failure does not
undo committed setup; resume service setup or use an existing daemon. A
missing or ambiguous service result means status is unknown: query before
retrying. Quit does not stop the supervised daemon.

## Structured results

Invoke the separately verified installed CLI by absolute path. With `--json`, stdout contains one JSON object, for example:

```json
{"schema_version":1,"operation":"status","mode":"service","ok":true,"status":{"state":"running","readiness":"unknown","pid":1234}}
```

Operations use canonical names even when invoked with an alias. `mode` is `manual`, `service`, or `user-task`. On failure `ok` is false, `error` contains a diagnostic, `status` is omitted, and the CLI exits nonzero. A platform operation can have succeeded before its follow-up status query fails; query again before retrying. A successful command is not a readiness check. Service state includes `not-installed`, `stopped`, `starting`, `running`, `failed` and transient `stopping` (plus `paused` if SCM reports it). `pid` is omitted if unavailable. Readiness is `unknown` for running or starting processes; authenticate to the gateway to check readiness. For manual start the result describes the launch request, not successful daemon initialization.
