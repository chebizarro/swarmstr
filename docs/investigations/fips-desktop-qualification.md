# Desktop FIPS qualification (W5.5)

**No desktop platform is qualified.** FIPS is unavailable in the native pairing UI; local loopback and separately paired system-PKI WSS remain choices. A valid FIPS profile is refused before vault access and before a WebSocket transport is created. There is no ordinary IPv6, explicit proxy, redirect or WSS fallback. A bad pin or mismatched address is rejected rather than treated as a different peer. This is a build policy, not runtime autodetection of an arbitrary tunnel.

## Live host observations

| Desktop target | Evidence from the assigned environment | Result |
| --- | --- | --- |
| Linux arm64 (Ubuntu 24.04 VM) | `ip -br link` showed only `lo` and `enp0s1`; `ip -6 route` showed the VM bridge ULA and Ethernet link-local route. No `fipsd` on PATH or FIPS-named listening Unix socket in `ss -lx`. | **Unavailable** — no verified sidecar-backed TUN or live peer. |
| macOS arm64 (host) | `ifconfig -l` and `netstat -rn -f inet6` showed generic `utun` interfaces and a VM bridge ULA, not a verified FIPS route. No `fipsd` on PATH. | **Unavailable** — an `utun` name or private IPv6 route does not attest a FIPS peer. |
| Windows ARM64 (Windows 11 VM, SSH) | `Get-NetAdapter` listed only the VirtIO Ethernet adapter; `Get-Command fipsd` and `Get-Service *fips*` returned no matching command/service. | **Unavailable** — no verifiable host FIPS adapter or peer. |

These are host observations, not live gateway passes. No FIPS connection was opened, and no host networking or trust settings were changed.

## Daemon dependency and qualification boundary

The Linux experimental listener is `cmd/metiqd/gateway_fips.go` (`experimental_fips`), described in [the v4 client contract](../protocols/gateway-v4-client-contract.md#experimental-fips-transport-go-linux). It binds the exact identity-derived address to the sidecar's TUN on port 1339. The FIPS peer allowlist authorizes transport admission only; gateway v4 device pairing and authorization still apply. The [sidecar setup](../experiments/fips-sidecar-setup.md) describes the requisite host integration. The existence of the listener and Go client does not qualify any desktop binary.

Before enabling a platform, demonstrate the desktop dial against a live daemon and sidecar: verify the interface and local derived address, enforce binding to that interface, and confirm admission of the independently pinned peer. Exercise route/sidecar loss, wrong peer, proxy and redirect rejection with no fallback. Address derivation tests alone do not qualify routing. The current negative tests check the earlier fail-closed boundary: matched bindings still cannot select a WebSocket dialer; wrong addresses or malformed npubs are refused. Existing local and WSS dialers are unchanged.
