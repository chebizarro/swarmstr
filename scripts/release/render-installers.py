"""Render self-contained bootstraps; never fetch trust roots at install time."""
import argparse
import json
from pathlib import Path
import re

from metadata import ROOT


def render(identity, destination):
    keys = identity['rsa_public_keys']
    repository = identity['repository']
    if not keys or not re.fullmatch(r'[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+', repository):
        raise ValueError('missing RSA pins or invalid release repository')
    for key in keys:
        if not re.fullmatch(r'-----BEGIN PUBLIC KEY-----\n[A-Za-z0-9+/=\n]+-----END PUBLIC KEY-----\n?', key):
            raise ValueError('expected an RSA SPKI public key PEM')

    verifier = (ROOT / 'scripts/release/verify-unix.py').read_text()
    verifier = verifier.replace('PINNED_RSA_KEYS = []', f'PINNED_RSA_KEYS = {keys!r}', 1)
    script = (ROOT / 'scripts/install.sh').read_text().replace('chebizarro/swarmstr', repository)
    start = script.index('# BEGIN GENERATED UNIX TRUST')
    end = script.index('# END GENERATED UNIX TRUST', start)
    script = script[:start] + "release_trust() {\n  python3 - \"$@\" <<'METIQ_TRUST_PY'\n" + verifier + 'METIQ_TRUST_PY\n}\n' + script[end:]
    (destination / 'install.sh').write_text(script)

    verifier = (ROOT / 'apps/windows/Metiq.Core/Release/ReleaseManifest.cs').read_text()
    script = (ROOT / 'scripts/install.ps1').read_text().replace('chebizarro/swarmstr', repository)
    start = script.index('# BEGIN GENERATED WINDOWS TRUST')
    end = script.index('# END GENERATED WINDOWS TRUST', start)
    pins = ', '.join("'" + key + "'" for key in keys)
    script = script[:start] + f"[string[]]$ReleasePins = @({pins})\n$ReleaseVerifier = @'\n" + verifier + "'@\n" + script[end:]
    (destination / 'install.ps1').write_text(script)


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('destination', type=Path)
    args = parser.parse_args()
    render(json.loads((ROOT / 'internal/releasetrust/release-identity.json').read_text()), args.destination)
