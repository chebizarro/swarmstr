import hashlib
import io
import json
from pathlib import Path
import platform
import shutil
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
        for invalid in ['1.2.3', 'v01.2.3', 'v1.2.3\n', '../v1.2.3', 'v1.100.0',
                        'v1.2.3-alpha', 'v1.2.3-beta.01', 'v1.2.3-preview.1',
                        'v1.2.3-rc.1+meta', 'v1.2.3-rc.1\n']:
            with self.subTest(invalid=invalid), self.assertRaises(ValueError):
                metadata.version(invalid)

    def test_prerelease_identity_preserves_tag_and_numeric_bundle_version(self):
        for suffix in ('alpha.1', 'beta.10', 'rc.2'):
            tag = f'v0.1.0-{suffix}'
            with self.subTest(tag=tag):
                with patch.object(metadata, 'git', side_effect=[COMMIT, COMMIT, '', '1700000000']) as git:
                    self.assertEqual(metadata.identity(tag), (tag, '0.1.0', COMMIT, 1700000000))
                git.assert_any_call('rev-parse', '--verify', f'refs/tags/{tag}^{{commit}}')

    def test_prerelease_tag_fits_native_package_filename(self):
        prefix = 'v0.1.0-alpha.'
        longest = prefix + '1' * (228 - len(prefix))
        self.assertEqual(max(map(len, metadata.matrix(longest))), 255)
        with self.assertRaisesRegex(ValueError, 'too long'):
            metadata.version(longest + '1')

    @unittest.skipUnless(platform.system() == 'Linux' and shutil.which('dpkg-deb')
                         and shutil.which('dpkg'), 'requires Debian packaging tools on Linux')
    def test_deb_versions_sort_prerelease_before_stable(self):
        arch = {'x86_64': 'amd64', 'aarch64': 'arm64'}.get(platform.machine())
        if arch is None:
            self.skipTest('not a supported release architecture')
        versions = {}
        script = Path(metadata.__file__).with_name('linux-packages.sh')
        for tagver, expected in [('0.1.0', '0.1.0'), ('0.1.0-alpha.1', '0.1.0~alpha.1')]:
            with tempfile.TemporaryDirectory() as tmp:
                out = Path(tmp)
                stage = out / 'stage' / 'bin'
                stage.mkdir(parents=True)
                (out / 'assets').mkdir()
                for bin_name in ('metiq', 'metiqd'):
                    (stage / bin_name).write_bytes(b'packaging fixture\n')
                subprocess.run(['bash', script, out, tagver, arch, 'deb', '--cli-only'], check=True)
                name = out / 'assets' / f'metiq_{tagver}_{arch}.deb'
                versions[tagver] = subprocess.check_output(
                    ['dpkg-deb', '-f', name, 'Version'], text=True).strip()
                self.assertEqual(versions[tagver], expected)
        subprocess.run(['dpkg', '--compare-versions', versions['0.1.0-alpha.1'],
                        'lt', versions['0.1.0']], check=True)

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
        for ref, tag, tagver in (('--dry-run', 'v0.0.0', '0.0.0'),
                                 ('v0.1.0-alpha.1', 'v0.1.0-alpha.1', '0.1.0-alpha.1')):
            with self.subTest(ref=ref), tempfile.TemporaryDirectory() as tmp:
                path = Path(tmp)
                expected = {
                    *(f'metiq-{tag}-{os}-{arch}.{ext}' for arch in ('amd64', 'arm64')
                      for os, ext in [('linux', 'tar.gz'), ('darwin', 'tar.gz'), ('windows', 'zip')]),
                    *(f'Metiq-{tag}-darwin-{arch}.dmg' for arch in ('amd64', 'arm64')),
                    *(f'{pkg}_{tagver}_{arch}.deb' for arch in ('amd64', 'arm64')
                      for pkg in ('metiq', 'metiq-desktop')),
                    *(f'{pkg}-{tagver}-1.{arch}.rpm' for arch in ('x86_64', 'aarch64')
                      for pkg in ('metiq', 'metiq-desktop')),
                }
                for name in expected:
                    (path / name).write_bytes(name.encode())
                args = ['manifest', '--complete', '--', ref, str(path)]
                if ref == '--dry-run':
                    subprocess.run(['python3', '-B', metadata.__file__, *args], check=True)
                else:
                    with patch('sys.argv', [metadata.__file__, *args]), patch.object(
                        metadata, 'git', side_effect=[COMMIT, COMMIT, '', '1700000000']
                    ):
                        metadata.main()
                result = json.loads((path / 'manifest.unsigned.json').read_text())
                self.assertEqual(result['tag'], tag)
                self.assertEqual([entry['name'] for entry in result['artifacts']], sorted(expected))
                sums = [f'{hashlib.sha256(name.encode()).hexdigest()}  {name}' for name in sorted(expected)]
                if '-' in tag:
                    self.assertEqual(result['missing_targets'], [])
                    digest = hashlib.sha256((path / 'manifest.unsigned.json').read_bytes()).hexdigest()
                    sums.append(f'{digest}  manifest.unsigned.json')
                self.assertEqual((path / 'SHA256SUMS').read_text().splitlines(), sums)

    def test_partial_darwin_prerelease_dry_run(self):
        tag = 'v0.0.0-alpha.0'
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp)
            expected = {name for name, fields in metadata.matrix(tag).items()
                        if fields[:2] != ('darwin', 'arm64')}
            for name in expected:
                (path / name).write_bytes(name.encode())
            subprocess.run(['python3', '-B', metadata.__file__, 'manifest', '--complete',
                            '--', '--dry-run-prerelease', tmp], check=True)
            manifest_path = path / 'manifest.unsigned.json'
            result = json.loads(manifest_path.read_text())
            self.assertEqual(result['tag'], tag)
            self.assertEqual(result['missing_targets'], ['darwin-arm64'])
            self.assertEqual({entry['name'] for entry in result['artifacts']}, expected)
            sums = (path / 'SHA256SUMS').read_text().splitlines()
            self.assertEqual(sums, [
                f'{hashlib.sha256((path / name).read_bytes()).hexdigest()}  {name}'
                for name in [*sorted(expected), manifest_path.name]
            ])

    def test_prerelease_rejects_missing_required_assets(self):
        tag = 'v1.2.3-rc.1'
        assets = metadata.matrix(tag)
        for missing in (f'metiq-{tag}-linux-arm64.tar.gz', 'metiq-desktop_1.2.3-rc.1_arm64.deb',
                        'metiq-1.2.3-rc.1-1.aarch64.rpm', f'metiq-{tag}-windows-arm64.zip',
                        f'Metiq-{tag}-darwin-arm64.dmg'):
            with self.subTest(missing=missing), tempfile.TemporaryDirectory() as tmp:
                path = Path(tmp)
                for name in assets.keys() - {missing}:
                    (path / name).write_bytes(b'asset')
                with self.assertRaisesRegex(ValueError, 'incomplete asset set') as exc:
                    metadata.manifest(tag, COMMIT, path, complete=True)
                self.assertIn(missing, str(exc.exception))

    def test_stable_rejects_missing_darwin_target(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp)
            for name, fields in metadata.matrix(TAG).items():
                if fields[:2] != ('darwin', 'arm64'):
                    (path / name).write_bytes(b'asset')
            with self.assertRaisesRegex(ValueError, 'incomplete asset set: .*darwin-arm64'):
                metadata.manifest(TAG, COMMIT, path, complete=True)

    def test_omitted_darwin_is_absent_from_every_manifest_mode(self):
        for tag, signed in (('v1.2.3', True), ('v1.2.3', False), ('v0.1.0-alpha.12', False)):
            with self.subTest(tag=tag, signed=signed), tempfile.TemporaryDirectory() as tmp, \
                    patch.dict('os.environ', {'RELEASE_OMIT_OS': 'darwin'}):
                path = Path(tmp)
                names = {name for name, fields in metadata.matrix(tag).items() if fields[0] != 'darwin'}
                if signed:
                    for arch in ('amd64', 'arm64'):
                        names |= {f'Metiq-{tag}-windows-{arch}.msix', f'Metiq-windows-{arch}.appinstaller'}
                for name in names:
                    (path / name).write_bytes(name.encode())
                result = metadata.manifest(tag, COMMIT, path, complete=True, signed=signed)
                self.assertEqual({entry['name'] for entry in result['artifacts']}, names)
                self.assertFalse(any(entry['os'] == 'darwin' for entry in result['artifacts']))
                self.assertFalse(result.get('missing_targets'))
                # A darwin asset left in the directory is rejected, not silently published.
                stray = path / f'Metiq-{tag}-darwin-arm64.dmg'
                stray.write_bytes(b'dmg')
                with self.assertRaisesRegex(ValueError, 'unexpected or empty release asset'):
                    metadata.manifest(tag, COMMIT, path, complete=True, signed=signed)

    def test_omit_os_never_omits_linux_and_signed_omits_only_darwin(self):
        for value, signed in (('linux', False), ('darwin,linux', False), ('windows', True), ('darwin,windows', True)):
            with self.subTest(value=value, signed=signed), patch.dict('os.environ', {'RELEASE_OMIT_OS': value}), \
                    tempfile.TemporaryDirectory() as tmp:
                with self.assertRaisesRegex(ValueError, 'RELEASE_OMIT_OS'):
                    metadata.manifest(TAG, COMMIT, Path(tmp), complete=True, signed=signed)

    def test_unsigned_linux_prerelease_lane_manifest(self):
        tag = 'v0.1.0-alpha.12'
        with tempfile.TemporaryDirectory() as tmp, patch.dict('os.environ', {'RELEASE_OMIT_OS': 'darwin,windows'}):
            path = Path(tmp)
            names = {name for name, fields in metadata.matrix(tag).items() if fields[0] == 'linux'}
            for name in names:
                (path / name).write_bytes(name.encode())
            result = metadata.manifest(tag, COMMIT, path, complete=True)
            self.assertEqual({entry['name'] for entry in result['artifacts']}, names)
            self.assertEqual(len(names), 10)
            for missing in sorted(names):
                with self.subTest(missing=missing):
                    held = path.parent / (path.name + '.held')
                    (path / missing).rename(held)
                    try:
                        with self.assertRaisesRegex(ValueError, 'incomplete asset set'):
                            metadata.manifest(tag, COMMIT, path, complete=True)
                    finally:
                        held.rename(path / missing)
            (path / f'metiq-{tag}-windows-amd64.zip').write_bytes(b'zip')
            with self.assertRaisesRegex(ValueError, 'unexpected or empty release asset'):
                metadata.manifest(tag, COMMIT, path, complete=True)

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
