---
summary: "metiq installation methods overview"
read_when:
  - Installing metiq for the first time
  - Choosing the right installation method
title: "Install"
---

# Install

metiq distributes as a single statically-linked Go binary — no runtime dependencies,
no npm, no node_modules.

## Installation methods

### Install script (recommended)

```bash
curl -fsSLo install.sh https://github.com/chebizarro/swarmstr/releases/latest/download/install.sh && bash install.sh
```

The script:

1. detects your platform (Linux `amd64`/`arm64`, macOS; Rosetta shells get the native arm64 build);
2. resolves the latest stable GitHub release, or the newest prerelease while there is no stable one, or the tag you pass with `--version vX.Y.Z`;
3. on a graphical Linux session (Wayland or X11) on Ubuntu/Debian or Fedora, downloads `metiq` and `metiq-desktop` `.deb`/`.rpm` packages, verifies them against the [signed release manifest](signed-releases.md) and installs both with `sudo apt-get` or `sudo dnf`. The CLI then lives in `/usr/bin`. Any earlier `~/.local/bin` copies become symlinks to it;
4. otherwise, or if the package install fails, downloads `metiq-<tag>-<os>-<arch>.tar.gz`, verifies its signed hash and size, rejects archives with anything other than flat regular files, and installs `metiq` and `metiqd` into `~/.local/bin` (`--prefix DIR` changes this; this path never uses `sudo`);
5. runs `metiq onboard` on your terminal (it reads `/dev/tty`, so piping into `bash` works). Onboarding creates or imports your agent's Nostr identity, sets relays, workspace, model provider and an optional FIPS capability advert, verifies them live, activates the configuration and offers to install `metiqd` as a user service (systemd or launchd).

If a `metiqd` service is already installed, the script upgrades the binaries and restarts the service instead of onboarding again.

Pass options with `bash install.sh <options>`. Useful options are:

- `--no-desktop` (or `METIQ_NO_DESKTOP=1`): CLI only, no `sudo`;
- `--no-onboard`: install only;
- `--no-service`: onboard without the service step;
- `--base-url URL --version vX.Y.Z`: install from a mirror of the official signed release assets;
- `--dry-run`: print the plan only.

Without a terminal (CI, provisioning), the script installs and prints the `metiq onboard` command to run later.

Interrupted onboarding can be resumed with `metiq onboard --setup-token <token>`; the token is printed when onboarding stops early.

Use the rendered bootstrap from the official release, not the source template.
The stable bootstrap URL does not work until the first stable signed release.
For signed prereleases, download the bootstrap from the tagged release.
On Windows, download `install.ps1` and run it with PowerShell 7.4 or newer.

### From source

Requirements: Go 1.22+

```bash
git clone https://github.com/chebizarro/swarmstr.git metiq
cd metiq
go build -o dist/metiqd ./cmd/metiqd/
go build -o dist/metiq ./cmd/metiq/
sudo cp dist/metiqd /usr/local/bin/metiqd
```

### Docker

```bash
docker run -d \
  --name metiqd \
  -e NOSTR_PRIVATE_KEY="nsec1..." \
  -e ANTHROPIC_API_KEY="sk-ant-..." \
  -v ~/.metiq:/data/.metiq \
  ghcr.io/your-org/metiq:latest
```

See [Docker](/install/docker) for full setup.

## Platform-specific guides

- [Linux](/platforms/linux) — systemd service, package managers
- [Raspberry Pi](/platforms/raspberry-pi) — ARM64, low-power tips
- [Docker](/install/docker) — Container deployment
- [VPS (DigitalOcean, Hetzner, Oracle)](/platforms/digitalocean) — Cloud deployment

## After installing

Run `metiq onboard` (the install script does this for you). It drives `metiqd`'s loopback-only first-run setup: identity, relays, workspace, provider, an optional capability advert, live verification, then activation, and optionally `metiq daemon install`. Hand-written `bootstrap.json` and `config.json` files still work. See [Setup](/start/setup) and [Configuration](/gateway/configuration).

## Verify installation

```bash
metiq version
metiqd --version
metiq health
```

## CLI vs daemon

- **`metiqd`** — the daemon binary (long-running server process).
- **`metiq`** — the CLI client binary (communicates with running daemon).

Both are built from the same source. The CLI is used for management and automation.
