"""Embedded by render-installers.py. Trust comes from the bootstrap, not the download."""
import hashlib
import json
from pathlib import Path
import re
import subprocess
import sys
import tempfile

PINNED_RSA_KEYS = []  # Rendered from the release identity.
TAG = r'v(0|[1-9][0-9]{0,3})\.(0|[1-9][0-9]?)\.(0|[1-9][0-9]?)(?:-(alpha|beta|rc)\.(0|[1-9][0-9]*))?'


def require(condition, message):
    if not condition:
        raise ValueError(message)


def pairs(items):
    result = dict(items)
    require(len(result) == len(items), 'duplicate manifest JSON field')
    return result


def order(tag):
    m = re.fullmatch(TAG, tag)
    require(m, 'unknown installed or release version')
    major, minor, patch, stage, serial = m.groups()
    serial = serial or '0'
    return (int(major), int(minor), int(patch),
            {'alpha': 0, 'beta': 1, 'rc': 2, None: 3}[stage], len(serial), serial)


def manifest(directory, expected_tag, installed):
    path = directory / 'manifest.json'
    sig = directory / 'manifest.json.sig'
    # Keep the pins in private scratch files; never load a public key from the mirror.
    with tempfile.TemporaryDirectory(dir=directory) as scratch:
        pub = Path(scratch) / 'pubkey.pem'
        for key in PINNED_RSA_KEYS:
            pub.write_text(key, encoding='ascii')
            if subprocess.run(['openssl', 'dgst', '-sha256', '-verify', str(pub),
                               '-signature', str(sig), str(path)],
                              stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0:
                break
        else:
            raise ValueError('bad release manifest signature')
    data = json.loads(path.read_bytes(), object_pairs_hook=pairs)
    require(type(data) is dict and data.keys() == {'schema_version', 'tag', 'commit', 'artifacts'},
            'unexpected manifest fields')
    require(type(data['schema_version']) is int and data['schema_version'] == 1 and
            data['tag'] == expected_tag and re.fullmatch(r'[0-9a-f]{40}', data['commit']),
            'unexpected manifest schema, tag or commit')
    candidate = order(data['tag'])
    if installed:
        require(candidate >= order(installed), 'release would downgrade the installed version')
    require(type(data['artifacts']) is list and data['artifacts'], 'missing manifest artifacts')
    names = set()
    for a in data['artifacts']:
        require(type(a) is dict and a.keys() == {'name', 'os', 'arch', 'component', 'size', 'sha256'},
                'unexpected artifact fields')
        name = a['name']
        require(re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9._-]{0,254}', name) and '..' not in name
                and not name.endswith('.') and not re.match(r'(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])(\.|$)', name)
                and name.lower() not in names, f'unsafe or duplicate artifact: {name}')
        names.add(name.lower())
        require(a['os'] in ('linux', 'darwin', 'windows') and a['arch'] in ('amd64', 'arm64')
                and a['component'] in ('cli-daemon', 'desktop')
                and type(a['size']) is int and 0 < a['size'] < 2**63
                and re.fullmatch(r'[0-9a-f]{64}', a['sha256']), f'invalid artifact: {name}')
    return data['artifacts']


def main(action, *args):
    require(PINNED_RSA_KEYS, 'no pinned production RSA release keys; use the rendered installer')
    if action == 'check':
        return
    directory, tag, installed, *asset = args
    directory = Path(directory)
    entries = manifest(directory, tag, installed)
    if action == 'manifest':
        return
    name, os_name, arch, component = asset
    for a in entries:
        if a['name'] != name:
            continue
        require((a['os'], a['arch'], a['component']) == (os_name, arch, component),
                f'unexpected target for {name}')
        if action == 'entry':
            return
        path = directory / name
        require(not path.is_symlink() and path.is_file() and path.stat().st_size == a['size'],
                f'file type or size mismatch for {name}')
        digest = hashlib.sha256()
        with path.open('rb') as payload:
            for chunk in iter(lambda: payload.read(1024 * 1024), b''):
                digest.update(chunk)
        require(digest.hexdigest() == a['sha256'], f'checksum mismatch for {name}')
        return
    raise ValueError(f'missing artifact: {name}')


if __name__ == '__main__':
    try:
        main(*sys.argv[1:])
    except (ValueError, OSError, TypeError, KeyError) as error:
        sys.exit(str(error))
