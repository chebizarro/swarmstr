import hashlib
import io
import json
from pathlib import Path
import subprocess
import tarfile
import tempfile
import unittest
from unittest.mock import patch
import zipfile

import metadata

TAG = 'v1.2.3'
COMMIT = 'a' * 40


class ReleaseTests(unittest.TestCase):
    def test_identity_uses_checked_out_tag_commit_and_commit_time(self):
        with patch.object(metadata, 'git', side_effect=[COMMIT, COMMIT, '', '1700000000']) as git:
            self.assertEqual(metadata.identity(TAG), (TAG, '1.2.3', COMMIT, 1700000000))
        git.assert_any_call('rev-parse', '--verify', 'refs/tags/v1.2.3^{commit}')
        with patch.object(metadata, 'git', side_effect=[COMMIT, 'b' * 40]):
            with self.assertRaisesRegex(ValueError, 'checked-out HEAD'):
                metadata.identity(TAG)
        with patch.object(metadata, 'git', side_effect=[COMMIT, COMMIT, '?? untracked']):
            with self.assertRaisesRegex(ValueError, 'clean working tree'):
                metadata.identity(TAG)
        with patch.object(metadata, 'git', side_effect=[COMMIT, '1700000000']):
            self.assertEqual(metadata.identity('--dry-run'), ('v0.0.0', '0.0.0', COMMIT, 1700000000))
        for invalid in ['1.2.3', 'v01.2.3', 'v1.2.3-rc.1', 'v1.2.3\n', '../v1.2.3', 'v1.100.0']:
            with self.subTest(invalid=invalid), self.assertRaises(ValueError):
                metadata.version(invalid)

    def test_manifest_schema_and_hashes(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp)
            name = 'metiq-v1.2.3-windows-arm64.zip'
            (path / name).write_bytes(b'release bytes')
            result = metadata.manifest(TAG, COMMIT, path)
            self.assertEqual(result, {
                'schema_version': 1, 'tag': TAG, 'commit': COMMIT,
                'artifacts': [{'name': name, 'os': 'windows', 'arch': 'arm64',
                               'component': 'cli-daemon', 'size': 13,
                               'sha256': hashlib.sha256(b'release bytes').hexdigest()}],
            })
            # A signature can replace bytes without changing the artifact name.
            (path / name).write_bytes(b'final bytes')
            self.assertNotEqual(result, metadata.manifest(TAG, COMMIT, path))
            with self.assertRaisesRegex(ValueError, 'incomplete'):
                metadata.manifest(TAG, COMMIT, path, complete=True)
            (path / 'unexpected.zip').write_bytes(b'extras')
            with self.assertRaisesRegex(ValueError, 'unexpected'):
                metadata.manifest(TAG, COMMIT, path)

    def test_complete_matrix_and_cli_outputs(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp)
            expected = {
                *(f'metiq-v0.0.0-{os}-{arch}.{ext}' for arch in ('amd64', 'arm64')
                  for os, ext in [('linux', 'tar.gz'), ('darwin', 'tar.gz'), ('windows', 'zip')]),
                *(f'Metiq-v0.0.0-darwin-{arch}.dmg' for arch in ('amd64', 'arm64')),
                *(f'{pkg}_0.0.0_{arch}.deb' for arch in ('amd64', 'arm64') for pkg in ('metiq', 'metiq-desktop')),
                *(f'{pkg}-0.0.0-1.{arch}.rpm' for arch in ('x86_64', 'aarch64') for pkg in ('metiq', 'metiq-desktop')),
            }
            for name in expected:
                (path / name).write_bytes(name.encode())
            subprocess.run(['python3', '-B', metadata.__file__, 'manifest', '--complete',
                            '--', '--dry-run', path], check=True)
            entries = json.loads((path / 'manifest.unsigned.json').read_text())['artifacts']
            self.assertEqual([entry['name'] for entry in entries], sorted(expected))
            lines = (path / 'SHA256SUMS').read_text().splitlines()
            self.assertEqual(lines, [f"{e['sha256']}  {e['name']}" for e in entries])

    def test_archive_bytes_ignore_source_metadata(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for ext in ('tar.gz', 'zip'):
                results = []
                for run in ('a', 'b'):
                    tree = root / f'{run}-{ext}'
                    tree.mkdir()
                    binary = tree / 'metiq'
                    binary.write_bytes(b'executable')
                    binary.chmod(0o700 if run == 'a' else 0o755)
                    archive = root / f'{run}.{ext}'
                    metadata.archive(tree, archive, 1700000000)
                    results.append(archive.read_bytes())
                self.assertEqual(*results)
                if ext == 'zip':
                    with zipfile.ZipFile(io.BytesIO(results[0])) as bundle:
                        self.assertEqual(bundle.namelist(), ['metiq'])
                        self.assertEqual(bundle.read('metiq'), b'executable')
                else:
                    with tarfile.open(fileobj=io.BytesIO(results[0])) as bundle:
                        self.assertEqual(bundle.getnames(), ['metiq'])
                        member = bundle.getmember('metiq')
                        self.assertEqual((member.mode, member.uid, member.gid, member.mtime), (0o755, 0, 0, 1700000000))


if __name__ == '__main__':
    unittest.main()
