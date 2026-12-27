"""Version identity, deterministic archives, and the unsigned 8.3 manifest schema."""
import argparse
import gzip
import hashlib
import json
from os import environ
from pathlib import Path
import re
import shutil
import subprocess
import tarfile
import zipfile

ROOT = Path(__file__).resolve().parents[2]
DRY_RUN_TAGS = {'--dry-run': 'v0.0.0', '--dry-run-prerelease': 'v0.0.0-alpha.0'}


def git(*args):
    return subprocess.check_output(['git', '-C', ROOT, *args], text=True).strip()


def version(tag):
    # Apple's bundle versions use only the numeric core.
    match = re.fullmatch(
        r'v((?:0|[1-9][0-9]{0,3})\.(?:0|[1-9][0-9]?)\.(?:0|[1-9][0-9]?))'
        r'(?:-(?:alpha|beta|rc)\.(?:0|[1-9][0-9]*))?', tag)
    if not match:
        raise ValueError('expected vMAJOR.MINOR.PATCH (4/2/2 digits maximum), optionally with -alpha.N, -beta.N or -rc.N')
    # Reserve room for the longest asset basename (the arm64 desktop RPM).
    if len(f'metiq-desktop-{tag[1:]}-1.aarch64.rpm') > 255:
        raise ValueError('release tag is too long for package filenames')
    return match[1]


def identity(ref):
    commit = git('rev-parse', 'HEAD')
    tag = DRY_RUN_TAGS.get(ref, ref)
    number = version(tag)
    if ref not in DRY_RUN_TAGS:
        if git('rev-parse', '--verify', f'refs/tags/{tag}^{{commit}}') != commit:
            raise ValueError('tag must point to the checked-out HEAD')
        if git('status', '--porcelain', '--untracked-files=normal'):
            raise ValueError('tag builds require a clean working tree')
    return tag, number, commit, int(git('show', '-s', '--format=%ct', commit))


def matrix(tag):
    version(tag)
    tagver = tag[1:]
    names = {}
    for arch, rpm_arch in [('amd64', 'x86_64'), ('arm64', 'aarch64')]:
        for os, ext in [('linux', 'tar.gz'), ('darwin', 'tar.gz'), ('windows', 'zip')]:
            names[f'metiq-{tag}-{os}-{arch}.{ext}'] = (os, arch, 'cli-daemon')
        names[f'Metiq-{tag}-darwin-{arch}.dmg'] = ('darwin', arch, 'desktop')
        for pkg, component in [('metiq', 'cli-daemon'), ('metiq-desktop', 'desktop')]:
            names[f'{pkg}_{tagver}_{arch}.deb'] = ('linux', arch, component)
            names[f'{pkg}-{tagver}-1.{rpm_arch}.rpm'] = ('linux', arch, component)
    return names


def grasp_matrix(tag):
    names = {
        name: fields for name, fields in matrix(tag).items()
        if not (fields[0] == 'linux' and name.endswith(('.deb', '.rpm'))
                and (fields[1] == 'arm64' or fields[2] == 'desktop'))
    }
    for arch in ('amd64', 'arm64'):
        for os in ('linux', 'darwin', 'windows'):
            for binary in ('metiq', 'metiqd'):
                ext = '.exe' if os == 'windows' else ''
                names[f'{binary}-{tag}-{os}-{arch}{ext}'] = (os, arch, 'cli-daemon')
        for variant in ('default', 'slim'):
            names[f'metiq-{tag}-image-{variant}-linux-{arch}.tar.gz'] = ('linux', arch, 'image')
    return names


def omitted_os(signed=False):
    # The release producer sets RELEASE_OMIT_OS=darwin while hosted macOS
    # runners are outside the release gate. The unsigned Linux prerelease lane
    # also omits windows (its desktop package needs Authenticode). Linux is never
    # omitted, and a signed manifest may only omit darwin.
    value = {os_name.strip() for os_name in environ.get('RELEASE_OMIT_OS', '').split(',') if os_name.strip()}
    allowed = {'darwin'} if signed else {'darwin', 'windows'}
    if not value <= allowed:
        raise ValueError(f'RELEASE_OMIT_OS may only name {", ".join(sorted(allowed))}, not {sorted(value - allowed)}')
    return value


def manifest(tag, commit, directory, complete=False, *, grasp=False, signed=False):
    expected = grasp_matrix(tag) if grasp else matrix(tag)
    omit = omitted_os(signed)
    if signed:
        for arch in ('amd64', 'arm64'):
            expected[f'Metiq-{tag}-windows-{arch}.msix'] = ('windows', arch, 'desktop')
            expected[f'Metiq-windows-{arch}.appinstaller'] = ('windows', arch, 'desktop')
    if omit:
        expected = {name: fields for name, fields in expected.items() if fields[0] not in omit}
    entries = []
    for path in sorted(directory.iterdir()):
        if not signed and path.name in {'SHA256SUMS', 'manifest.unsigned.json'}:
            continue
        if path.name not in expected or path.is_symlink() or not path.is_file() or not path.stat().st_size:
            raise ValueError(f'unexpected or empty release asset: {path.name}')
        os, arch, component = expected[path.name]
        with path.open('rb') as data:
            digest = hashlib.file_digest(data, 'sha256').hexdigest()
        entries.append(dict(name=path.name, os=os, arch=arch, component=component,
                            size=path.stat().st_size, sha256=digest))
    missing = expected.keys() - {entry['name'] for entry in entries}
    result = dict(schema_version=1, tag=tag, commit=commit, artifacts=entries)
    required_missing = missing
    if complete and not grasp and not signed and '-' in tag:
        # A missing build omits both the CLI archive and desktop disk image.
        absent_darwin = {fields[:2] for fields in expected.values() if fields[0] == 'darwin'}
        absent_darwin.difference_update((entry['os'], entry['arch']) for entry in entries)
        required_missing = {name for name in missing if expected[name][:2] not in absent_darwin}
        result['missing_targets'] = sorted('-'.join(target) for target in absent_darwin)
    if not entries or (complete and required_missing):
        raise ValueError(f'incomplete asset set: {", ".join(sorted(required_missing))}')
    return result


def archive(source, dest, epoch):
    # The CLI bundle only contains flat regular files. No path, UID, host mtime,
    # ZIP local timezone, or gzip output filename is taken from the build host.
    files = sorted(source.iterdir())
    if any(not p.is_file() or p.is_symlink() for p in files):
        raise ValueError('archive input must contain only regular files')
    if dest.suffix == '.zip':
        with zipfile.ZipFile(dest, 'x', compression=zipfile.ZIP_DEFLATED) as out:
            for path in files:
                # ZIP has no timestamps earlier than 1980. Use a fixed DOS date.
                info = zipfile.ZipInfo(path.name)
                info.create_system = 3
                info.external_attr = 0o100755 << 16
                info.compress_type = zipfile.ZIP_DEFLATED
                with path.open('rb') as src, out.open(info, 'w') as dst:
                    shutil.copyfileobj(src, dst)
    else:
        with dest.open('xb') as raw, gzip.GzipFile(filename='', mode='wb', fileobj=raw, mtime=epoch) as gz:
            with tarfile.open(fileobj=gz, mode='w|', format=tarfile.USTAR_FORMAT) as out:
                for path in files:
                    info = tarfile.TarInfo(path.name)
                    info.size, info.mode, info.mtime = path.stat().st_size, 0o755, epoch
                    with path.open('rb') as src:
                        out.addfile(info, src)


def main():
    parser = argparse.ArgumentParser()
    sub = parser.add_subparsers(dest='command', required=True)
    for command in ('identity', 'manifest'):
        p = sub.add_parser(command)
        p.add_argument('ref')
        if command == 'manifest':
            p.add_argument('directory', type=Path)
            p.add_argument('--complete', action='store_true')
            p.add_argument('--grasp', action='store_true')
            p.add_argument('--signed', action='store_true', help='require the full GitHub matrix and write manifest.json only')
    p = sub.add_parser('archive')
    p.add_argument('source', type=Path)
    p.add_argument('dest', type=Path)
    p.add_argument('epoch', type=int)
    args = parser.parse_args()
    try:
        if args.command == 'archive':
            archive(args.source, args.dest, args.epoch)
            return
        tag, number, commit, epoch = identity(args.ref)
        if args.command == 'identity':
            print(tag, number, commit, epoch)
        else:
            if args.signed and (args.grasp or args.ref in DRY_RUN_TAGS):
                raise ValueError('signed manifests require a checked-out release tag')
            result = manifest(tag, commit, args.directory, args.complete or args.signed, grasp=args.grasp, signed=args.signed)
            if args.signed:
                with (args.directory / 'manifest.json').open('x', encoding='utf-8') as out:
                    out.write(json.dumps(result, indent=2) + '\n')
                return
            manifest_name = 'manifest.unsigned.json'
            manifest_text = json.dumps(result, **({'separators': (',', ':')} if args.grasp else {'indent': 2})) + '\n'
            sums = ''.join(f"{a['sha256']}  {a['name']}\n" for a in result['artifacts'])
            # For GitHub prereleases cover every published file except SHA256SUMS itself.
            if 'missing_targets' in result:
                sums += f'{hashlib.sha256(manifest_text.encode()).hexdigest()}  {manifest_name}\n'
            for name, contents in {manifest_name: manifest_text, 'SHA256SUMS': sums}.items():
                with (args.directory / name).open('x', encoding='utf-8') as out:
                    out.write(contents)
    except (ValueError, OSError, subprocess.CalledProcessError) as exc:
        parser.exit(1, f'{exc}\n')


if __name__ == '__main__':
    main()
