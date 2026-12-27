# W8.5 Windows ARM64 release qualification — 2026-12-27

The fixture was built from local `feature/desktop-app` at `4c1eb7eb` on Windows 11 ARM64. These are local qualification results, not production-signed release or hosted CI evidence.

| Check | Result | Evidence |
| --- | --- | --- |
| Build, sign, and verify MSIX v1 and v2 | PASS (0) | Both `1.0.0.65535` and `1.0.1.65535` verified with SignTool using the same throwaway identity. Each MSIX contained its bootstrap and signed helper archive, and its App Installer descriptor matched the MSIX identity and version. |
| Standard-user App Installer fresh install and v1→v2 upgrade | NOT RUN | The locked session preflight never reached RDP setup. |
| Standard-user PowerShell bootstrap | NOT RUN | The standard-user test task did not start. |
| Live user-service upgrade and `metiq update rollback` | NOT RUN | No user service was registered or started in this run. Earlier isolated helper rollback did not exercise a running service. |

The first build stopped before signing when Windows certificate enrollment returned `NTE_PERM`. The completed build used a throwaway PFX generated off-VM, without changing Windows policy.

The session runner held `lockf /tmp/swarmstr-beads/winvm.lock` without `-t` throughout preflight. The active `bizarro` console session (ID 1) remained present through all 30 checks, spaced at least 60 seconds apart. The preflight exited `1` at the 30-minute deadline. It did not disconnect or log off the console, enable RDP, register a task, or install either package. A free interactive session remains necessary for runtime qualification.

The Windows build directory and both test trust-store entries were verified absent after the run. Local fixture scratch, signed test packages, and private keys were removed. Local receipts: `/tmp/swarmstr-beads/w85-final-win-pfx-build.log` and `/tmp/swarmstr-beads/w85-final-win-session.log`.
