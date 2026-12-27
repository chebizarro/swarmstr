# Desktop release QA helpers

## Signed Linux helper staging

On Linux, point the stager at the native QA CLI and daemon. The prefix must not exist. Keep the public identity in a disposable **source or build copy**, never the checked-in production identity:

```sh
python3 scripts/qa/stage-linux-helpers.py \
  --prefix "$qa_home/.local" --cli "$build/metiq" --daemon "$build/metiqd" \
  > "$qa_source/internal/releasetrust/release-identity.json"
```

This reuses the release archive and manifest producer via the existing signed fixture. It stages `bin/{metiq,metiqd}` → `.metiq-install/active` → a numbered generation, signs the exact manifest bytes with a throwaway key and outputs only the public pin. It does not run either binary, install a service, or touch the operator’s home or keys. Use a home and profile that production code cannot reach, a private credential store, a non-default gateway port and a test-unique user-service name. For example, a disposable Linux source copy can bind the service controller’s account-home discovery and the daemon helper's systemd unit name at build time. Keep signature and path checks intact. Use the actual user bus only for the named test unit; keep the desktop credential store on an isolated session bus. Verify removal of the unit and discard the entire staging directory after the run.
