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
curl -fsSL https://raw.githubusercontent.com/chebizarro/swarmstr/master/scripts/install.sh | bash
```

The script:

1. detects your platform (Linux or macOS, `amd64` or `arm64`; Rosetta shells get the native arm64 build);
2. resolves the latest GitHub release, or the tag you pass with `--version vX.Y.Z`;
3. downloads `metiq-<tag>-<os>-<arch>.tar.gz` and `SHA256SUMS`, verifies the checksum and rejects archives with anything other than flat regular files;
4. installs `metiq` and `metiqd` into `~/.local/bin` (`--prefix DIR` changes this; it never uses `sudo`);
5. runs `metiq onboard` on your terminal. Onboarding creates or imports your agent's Nostr identity, sets relays, workspace, model provider and capability advert, verifies them live, activates the configuration and offers to install `metiqd` as a user service (systemd or launchd).

If a `metiqd` service is already installed, the script upgrades the binaries and restarts the service instead of onboarding again.

Useful options: `--no-onboard` (install only), `--no-service` (onboard without the service step), `--base-url URL --version vX.Y.Z` (install from a mirror such as a Blossom/GRASP CI release directory) and `--dry-run`. Without a terminal (CI, provisioning), the script installs and prints the `metiq onboard` command to run later.

Interrupted onboarding can be resumed with `metiq onboard --setup-token <token>`; the token is printed when onboarding stops early.

Windows uses `scripts/install.ps1`.

### From source

Requirements: Go 1.22+

```bash
git clone https://github.com/your-org/metiq.git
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

Run `metiq onboard` (the install script does this for you). It drives `metiqd`'s loopback-only first-run setup: identity, relays, workspace, provider and capability advert, live verification, then activation, and optionally `metiq daemon install`. Hand-written `bootstrap.json` and `config.json` files still work. See [Setup](/start/setup) and [Configuration](/gateway/configuration).

## Verify installation

```bash
metiqd --version
metiq health
```

## CLI vs daemon

- **`metiqd`** — the daemon binary (long-running server process).
- **`metiq`** — the CLI client binary (communicates with running daemon).

Both are built from the same source. The CLI is used for management and automation.
