# W8.5 Windows ARM64 release qualification — 2026-12-27

These are local Windows 11 ARM64 qualification results, not production-signed release or hosted CI evidence.

## Initial attempt (interactive session unavailable)

The fixture was built from local `feature/desktop-app` at `4c1eb7eb`.

| Check | Result | Evidence |
| --- | --- | --- |
| Build, sign, and verify MSIX v1 and v2 | PASS (0) | Both `1.0.0.65535` and `1.0.1.65535` verified with SignTool using the same throwaway identity. Each MSIX contained its bootstrap and signed helper archive, and its App Installer descriptor matched the MSIX identity and version. |
| Standard-user App Installer fresh install and v1→v2 upgrade | NOT RUN | The locked session preflight never reached RDP setup. |
| Standard-user PowerShell bootstrap | NOT RUN | The standard-user test task did not start. |
| Live user-service upgrade and `metiq update rollback` | NOT RUN | No user service was registered or started in this run. Earlier isolated helper rollback did not exercise a running service. |

The first build stopped before signing when Windows certificate enrollment returned `NTE_PERM`. The completed build used a throwaway PFX generated off-VM, without changing Windows policy.

The session runner held `lockf /tmp/swarmstr-beads/winvm.lock` without `-t` throughout preflight. The active `bizarro` console session (ID 1) remained present through all 30 checks, spaced at least 60 seconds apart. The preflight exited `1` at the 30-minute deadline. It did not disconnect or log off the console, enable RDP, register a task, or install either package. A free interactive session remains necessary for runtime qualification.

The Windows build directory and both test trust-store entries were verified absent after the run. Local fixture scratch, signed test packages, and private keys were removed. Local receipts: `/tmp/swarmstr-beads/w85-final-win-pfx-build.log` and `/tmp/swarmstr-beads/w85-final-win-session.log`.

## Authorized interactive run

The fixtures were rebuilt from `57f1e47b` (based on `feature/desktop-app` at `e7d10cff`). The runner held `lockf /tmp/swarmstr-beads/winvm.lock` from session preflight through cleanup. With operator approval, `tsdiscon 1` returned `0` and disconnected the `bizarro` console without logging it off. The tests ran in RDP session 13 as a disposable, unelevated local user.

| Check | Result | Evidence |
| --- | --- | --- |
| Build, sign, and verify both MSIX versions | PASS (0) | SignTool verified both packages with the same throwaway identity. |
| Standard-user App Installer install and upgrade | PASS (0) | `Add-AppxPackage -AppInstallerFile` installed `1.0.0.65535`, then upgraded the same package family to `1.0.1.65535` from the same HTTP feed URI. This does not test the automatic on-launch update check. |
| Standard-user PowerShell bootstrap | PASS (0) | PowerShell 7 ran the release bootstrap using a locally trusted HTTPS fixture. The signed v1 CLI and daemon were installed at `%USERPROFILE%\.local\bin`. |
| Live user-service upgrade and rollback | PASS (0) | The real Task Scheduler service reported ready at v1.0.0 (PID 9076), v1.0.1 after `metiq update` (PID 13156), and v1.0.0 after `metiq update rollback` (PID 1544). Each readiness receipt matched the running PID and both stable helper versions. Rollback preserved the config and bootstrap hashes and left the desktop MSIX at v2. |
| Native Windows service regressions | PASS | The Windows Scheduler registration/lifecycle tests and the two new named-pipe availability/cancellation tests passed. The broader standalone test binary exited `1`: `TestLegacyServiceRequiresConsent` could not locate a source-relative systemd fixture, and `TestServiceAutostart/systemd` failed with a rename access error on Windows. The requested qualification steps ran independently and passed. |

App Installer needed `HEAD` and HTTP `206` byte-range responses from the fixture server. The initial service run exposed a separate product bug: go-winio reserves the stop-pipe name before it accepts a connection, so worker readiness could be followed by `ERROR_PIPE_BUSY`. The fix waits for a connectable pipe without weakening the existing owner, image, or token checks. The full daemon smoke used a private Nostr fixture that responds to startup subscriptions with EOSE.

Cleanup removed the registered package, user task, test account and profile, fixture certificates, firewall rule, and Windows/Linux scratch. The RDP policy and service state matched the pre-test snapshot; `query user` showed `bizarro`, session 1, still `Disc`. The cleanup wrapper inherited exit `1` from the final `query user` despite its resource and RDP restoration checks reporting `rdp_cleanup=0`. Local receipts: `/tmp/swarmstr-beads/w85-authorized-final-build.log` and `/tmp/swarmstr-beads/w85-authorized-range-interactive.log`.
