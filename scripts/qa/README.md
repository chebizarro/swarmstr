# Desktop release QA helpers

## Sparkle upgrade rehearsal

Build a disposable `Metiq.app` with `apps/macos/build-app.sh` and
`METIQ_HELPER_DIR` set to the release helper pair if available. Run the
rehearsal from unprotected writable scratch, for example
`~/Library/Caches`. Do not run the replacement in Desktop, Documents, or
Downloads. On the qualification host, the same CLI control passed in
`~/Library/Caches` and stalled in `renamex_np` in Autoupdate's installer queue
when the target was inside Documents. Download and signature validation had
already passed; changing signing identity or adding XPC services was not the
fix.

```sh
python3 scripts/qa/sparkle-upgrade.py /scratch/Metiq.app \
  /scratch/new-sparkle-rehearsal /path/to/openssl-3
```

The harness copies the bundle, selects a small AppKit probe as its executable,
and exercises the Sparkle framework and installer helpers shipped in that copy.
It serves an Ed25519-signed DMG over a loopback-only appcast with a unique bundle
identifier and isolated home. The probe accepts the update and reports both
launches; the harness requires the v1 process to quit, v2 to launch with a
different PID, and strict signature verification to pass on the replaced bundle.
It does not open the real Metiq app, profiles, Keychain, or daemon. This is not
Developer ID, notarization, or interactive update-menu qualification.
Remove the rehearsal directory afterwards.

Metiq's Sparkle feed does not expose an application downgrade or rollback
operation. `metiq update rollback` restores only the retained, verified CLI and
daemon generation, not the desktop bundle.

## Signed Linux helper staging

On Linux, point the stager at the native QA CLI and daemon. The prefix must not exist. Keep the public identity in a disposable **source or build copy**, never the checked-in production identity:

```sh
python3 scripts/qa/stage-linux-helpers.py \
  --prefix "$qa_home/.local" --cli "$build/metiq" --daemon "$build/metiqd" \
  > "$qa_source/internal/releasetrust/release-identity.json"
```

This reuses the release archive and manifest producer via the existing signed fixture. It stages `bin/{metiq,metiqd}` → `.metiq-install/active` → a numbered generation, signs the exact manifest bytes with a throwaway key and outputs only the public pin. It does not run either binary, install a service, or touch the operator’s home or keys. Use a home and profile that production code cannot reach, a private credential store, a non-default gateway port and a test-unique user-service name. For example, a disposable Linux source copy can bind the service controller’s account-home discovery and the daemon helper's systemd unit name at build time. Keep signature and path checks intact. Use the actual user bus only for the named test unit; keep the desktop credential store on an isolated session bus. Verify removal of the unit and discard the entire staging directory after the run.
