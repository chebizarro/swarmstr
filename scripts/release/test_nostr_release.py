import hashlib
from io import BytesIO
import json
from pathlib import Path
import runpy
import tempfile
import unittest
from unittest.mock import patch

from metadata import grasp_matrix, manifest, matrix

HERE = Path(__file__).resolve().parent
make_templates = runpy.run_path(str(HERE / 'nostr-release-templates.py'))['make_templates']
verify = runpy.run_path(str(HERE / 'verify-nostr-release.py'))['verify']
TAG = 'v1.2.3'
COMMIT = 'a' * 40
PUBLISHER = 'b' * 64
APP = 'org.metiq.desktop'
REPOS = ['30617:' + PUBLISHER + ':metiq']


class ReleaseTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.raw = Path(tmp.name)
        for name in grasp_matrix(TAG):
            (self.raw / name).write_bytes(name.encode())
        self.manifest = manifest(TAG, COMMIT, self.raw, True, grasp=True)
        self.blossom = [{'version': 1, 'files': [
            ['https://blossom.invalid/' + hashlib.sha256(name.encode()).hexdigest(),
             name, 'fixture'] for name in grasp_matrix(TAG)
        ]}]

    def templates(self, ids=None):
        return make_templates(self.manifest, self.blossom, APP, PUBLISHER, REPOS, ids)

    def test_templates_and_signed_asset_id_handoff(self):
        result = self.templates()
        self.assertEqual(16, len(matrix(TAG)))
        self.assertEqual(26, len(self.manifest['artifacts']))
        self.assertLess(len(json.dumps(self.manifest, separators=(',', ':')).encode()), 8192)
        self.assertEqual(32267, result['application']['kind'])
        self.assertIn(['a', REPOS[0]], result['application']['tags'])
        self.assertEqual(14, len(result['assets']))
        self.assertIn(['f', 'windows-aarch64'], result['assets'][f'metiqd-{TAG}-windows-arm64.exe']['tags'])
        self.assertIn(['m', 'application/x-executable'], result['assets'][f'metiq-{TAG}-linux-arm64']['tags'])
        self.assertIn(['c', 'stable'], result['release']['tags'])
        self.assertIn(['a', f'32267:{PUBLISHER}:{APP}'], result['release']['tags'])
        self.assertFalse(any(t[0] == 'e' for t in result['release']['tags']))
        ids = {name: f'{i:064x}' for i, name in enumerate(result['assets'], 1)}
        release = self.templates(ids)['release']
        self.assertEqual(set(ids.values()), {t[1] for t in release['tags'] if t[0] == 'e'})
        for event in [release, result['application'], *result['assets'].values()]:
            self.assertEqual({'kind', 'content', 'tags'}, set(event))

    def test_refuses_bad_blossom_and_incomplete_ids(self):
        with self.assertRaisesRegex(ValueError, 'signed 3063'):
            self.templates({})
        self.blossom[0]['files'][0][0] = 'https://blossom.invalid/' + '0' * 64
        with self.assertRaisesRegex(ValueError, 'mismatching Blossom'):
            self.templates()

    def test_verification_matches_raw_bytes_and_rejects_mismatch(self):
        events = [dict(event, pubkey=PUBLISHER, id=f'{i:064x}')
                  for i, event in enumerate(self.templates()['assets'].values(), 1)]
        dmg = {row[0]: row[1].encode() for row in self.blossom[0]['files'] if row[1].endswith('.dmg')}
        with patch.dict(verify.__globals__, urlopen=lambda url, **_: BytesIO(dmg[url]), print=lambda _: None):
            verify(self.raw, events, PUBLISHER, APP, TAG, COMMIT)
            (self.raw / f'metiq-{TAG}-linux-arm64').write_bytes(b'changed')
            with self.assertRaisesRegex(ValueError, 'SHA-256 mismatch'):
                verify(self.raw, events, PUBLISHER, APP, TAG, COMMIT)


if __name__ == '__main__':
    unittest.main()
