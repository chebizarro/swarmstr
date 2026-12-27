import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

from metadata import ROOT, manifest, matrix

SCRIPTS = ROOT / 'scripts/release'


class SignedReleaseTest(unittest.TestCase):
    def test_signed_manifest_requires_full_matrix_even_for_prerelease(self):
        tag = 'v1.2.3-rc.9'
        with tempfile.TemporaryDirectory() as tmp:
            stage = Path(tmp)
            for name in matrix(tag):
                if 'darwin-arm64' not in name:
                    (stage / name).write_bytes(b'fixture')
            with self.assertRaisesRegex(ValueError, 'incomplete asset set'):
                manifest(tag, '1' * 40, stage, complete=True, signed=True)
            for name in matrix(tag):
                if not (stage / name).exists():
                    (stage / name).write_bytes(b'fixture')
            with self.assertRaisesRegex(ValueError, 'incomplete asset set: .*msix'):
                manifest(tag, '1' * 40, stage, complete=True, signed=True)
            for arch in ('amd64', 'arm64'):
                (stage / f'Metiq-{tag}-windows-{arch}.msix').write_bytes(b'package fixture')
                (stage / f'Metiq-windows-{arch}.appinstaller').write_bytes(b'feed fixture')
            result = manifest(tag, '1' * 40, stage, complete=True, signed=True)
            self.assertEqual(set(result), {'schema_version', 'tag', 'commit', 'artifacts'})
            self.assertEqual(len(result['artifacts']), 20)

    def test_signer_has_no_default_and_signs_exact_bytes(self):
        with tempfile.TemporaryDirectory() as tmp:
            stage = Path(tmp)
            payload = stage / 'manifest.json'
            payload.write_bytes(b'{"fixture": true}\n')
            env = os.environ.copy()
            env.pop('METIQ_RELEASE_RSA_PRIVATE_KEY', None)
            command = ['bash', SCRIPTS / 'sign-manifest.sh', stage]
            self.assertNotEqual(subprocess.run(command, env=env, capture_output=True).returncode, 0)
            self.assertFalse((stage / 'manifest.json.sig').exists())
            key = subprocess.check_output(['openssl', 'genpkey', '-algorithm', 'RSA',
                                           '-pkeyopt', 'rsa_keygen_bits:2048'], stderr=subprocess.DEVNULL)
            pub = stage / 'pub.pem'
            pub.write_bytes(subprocess.check_output(['openssl', 'pkey', '-pubout'], input=key))
            env['METIQ_RELEASE_RSA_PRIVATE_KEY'] = key.decode()
            subprocess.run(command, env=env, check=True)
            verify = ['openssl', 'dgst', '-sha256', '-verify', pub,
                      '-signature', stage / 'manifest.json.sig', payload]
            subprocess.run(verify, check=True, capture_output=True)
            payload.write_bytes(payload.read_bytes() + b'\n')
            self.assertNotEqual(subprocess.run(verify, capture_output=True).returncode, 0)

    def test_publication_requires_exact_uploaded_receipts(self):
        # gh is replaced with a local fixture; no requests or workflows run.
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            candidate = root / 'candidate'
            candidate.mkdir()
            payload = b'verified bytes'
            (candidate / 'payload.zip').write_bytes(payload)
            gh = root / 'gh'
            gh.write_text('''#!/bin/bash
set -eu
case "$1 $2" in
  'release create') [[ " $* " == *" --draft "* ]] ;;
  'release view') printf '{"databaseId":42,"isDraft":true,"tagName":"%s"}\\n' "$TAG" ;;
  'api --paginate') cat "$RECEIPT" ;;
  'api --method') printf '%s\\n' "$*" > "$PROMOTION" ;;
  *) exit 99 ;;
esac
''')
            gh.chmod(0o755)
            receipt = root / 'receipt.json'
            promotion = root / 'promoted'
            repo = json.loads((ROOT / 'internal/releasetrust/release-identity.json').read_text())['repository']
            env = dict(os.environ, PATH=f'{root}:{os.environ["PATH"]}', GH_REPO=repo,
                       RECEIPT=str(receipt), PROMOTION=str(promotion))
            digest = 'sha256:' + hashlib.sha256(payload).hexdigest()
            exact = dict(name='payload.zip', size=len(payload), state='uploaded', digest=digest)
            for tag, assets, expected in [
                ('v1.2.3', [], None),
                ('v1.2.3', [dict(exact, digest='sha256:bad')], None),
                ('v1.2.3', [exact, exact], None),
                ('v1.2.3', [exact], 'make_latest=true'),
                ('v1.2.3-rc.0', [exact], 'make_latest=false'),
            ]:
                with self.subTest(tag=tag, assets=assets):
                    promotion.unlink(missing_ok=True)
                    receipt.write_text(json.dumps([assets]))
                    result = subprocess.run(['bash', SCRIPTS / 'publish.sh', tag, candidate],
                                            env=dict(env, TAG=tag), capture_output=True)
                    if expected is None:
                        self.assertNotEqual(result.returncode, 0)
                        self.assertFalse(promotion.exists())
                    else:
                        self.assertEqual(result.returncode, 0, result.stderr)
                        self.assertIn(expected, promotion.read_text())
