"""Test-only installer fixtures. Never use these keys for distributions."""
import argparse
import json
from pathlib import Path
import runpy
import subprocess

from metadata import manifest, ROOT

parser = argparse.ArgumentParser()
parser.add_argument('work', type=Path)
parser.add_argument('tag', nargs='?')
parser.add_argument('assets', type=Path, nargs='?')
args = parser.parse_args()
key = args.work / 'test-private.pem'
if not key.exists():
    subprocess.run(['openssl', 'genpkey', '-algorithm', 'RSA', '-pkeyopt', 'rsa_keygen_bits:2048',
                    '-out', str(key)], check=True, capture_output=True)
    pub = subprocess.check_output(['openssl', 'pkey', '-in', str(key), '-pubout'], text=True)
    identity = json.loads((ROOT / 'internal/releasetrust/release-identity.json').read_text())
    identity['rsa_public_keys'] = [pub]
    runpy.run_path(str(ROOT / 'scripts/release/render-installers.py'))['render'](identity, args.work)
if args.tag:
    target = args.assets / 'manifest.json'
    sig = args.assets / 'manifest.json.sig'
    target.unlink(missing_ok=True)
    sig.unlink(missing_ok=True)
    doc = manifest(args.tag, '1' * 40, args.assets)
    target.write_text(json.dumps(doc) + '\n')
    subprocess.run(['openssl', 'dgst', '-sha256', '-sign', str(key), '-out', str(sig), str(target)], check=True)
