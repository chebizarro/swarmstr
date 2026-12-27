# Desktop release QA helpers

## Sparkle upgrade rehearsal

Build a disposable `Metiq.app` with `apps/macos/build-app.sh` and
`METIQ_HELPER_DIR` set to the release helper pair. Build the upstream
`sparkle-cli` scheme from the Sparkle revision in
`apps/macos/Package.resolved`; use its `sparkle.app/Contents/MacOS/sparkle`.
For local ad-hoc rehearsal, sign that tool bundle ad hoc before running:

```sh
python3 scripts/qa/sparkle-upgrade.py /scratch/Metiq.app /scratch/sparkle.app/Contents/MacOS/sparkle \
  /scratch/new-sparkle-rehearsal /path/to/openssl-3
```

The harness uses a unique bundle identifier, isolated home, loopback-only feed,
and a throwaway Ed25519 key; it does not launch Metiq or touch a service.
Success requires Sparkle to replace the disposable v1 bundle with v2 and
`codesign --verify --deep --strict` to accept the result. This does not qualify
Developer ID trust, notarization, or the app's interactive update menu.
Remove the rehearsal directory afterwards.

## Signed Linux helper staging

On Linux, point the stager at the native QA CLI and daemon. The prefix must not exist. Keep the public identity in a disposable **source or build copy**, never the checked-in production identity:

```sh
python3 scripts/qa/stage-linux-helpers.py \
  --prefix "$qa_home/.local" --cli "$build/metiq" --daemon "$build/metiqd" \
  > "$qa_source/internal/releasetrust/release-identity.json"
```

This reuses the release archive and manifest producer via the existing signed fixture. It stages `bin/{metiq,metiqd}` → `.metiq-install/active` → a numbered generation, signs the exact manifest bytes with a throwaway key and outputs only the public pin. It does not run either binary, install a service, or touch the operator’s home or keys. Use a home and profile that production code cannot reach, a private credential store, a non-default gateway port and a test-unique user-service name. For example, a disposable Linux source copy can bind the service controller’s account-home discovery and the daemon helper's systemd unit name at build time. Keep signature and path checks intact. Use the actual user bus only for the named test unit; keep the desktop credential store on an isolated session bus. Verify removal of the unit and discard the entire staging directory after the run.
