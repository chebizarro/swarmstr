#!/usr/bin/env python3
"""Generate unsigned templates only; does not contact a signer, relay or server."""
import argparse
import json
import re
from pathlib import Path

from metadata import grasp_matrix
from nostr_release import blossom_digest, hex_id, installable


def make_templates(manifest, lists, app_id, publisher, repositories, asset_ids=None, notes=''):
    if not re.fullmatch(r'[a-zA-Z0-9][a-zA-Z0-9._-]*', app_id):
        raise ValueError('invalid application identifier')
    if not hex_id(publisher):
        raise ValueError('expected the release owner public key in lowercase hex')
    if not repositories or any(not re.fullmatch(r'30617:[0-9a-f]{64}:metiq', repo)
                               for repo in repositories):
        raise ValueError('expected kind-30617 metiq repository coordinate(s)')
    tag, commit = manifest['tag'], manifest['commit']
    if type(manifest['schema_version']) is not int or manifest['schema_version'] != 1 or not hex_id(commit, 40):
        raise ValueError('invalid unsigned manifest identity')
    matrix, supported = grasp_matrix(tag), installable(tag)
    entries = {}
    for entry in manifest['artifacts']:
        name = entry['name']
        if (name in entries or matrix.get(name) != (entry['os'], entry['arch'], entry['component'])
                or not hex_id(entry['sha256']) or type(entry['size']) is not int or entry['size'] <= 0):
            raise ValueError(f'invalid manifest asset: {name}')
        entries[name] = entry
    if set(entries) != set(matrix):
        raise ValueError('incomplete GRASP release matrix')

    urls = {}
    for listing in lists:
        if (set(listing) != {'version', 'files'} or type(listing['version']) is not int
                or listing['version'] != 1 or not listing['files']):
            raise ValueError('expected a NIP-C1 version-1 artifact manifest')
        for item in listing['files']:
            if not isinstance(item, list) or len(item) != 3 or not all(isinstance(v, str) for v in item):
                raise ValueError('invalid artifact manifest row')
            url, name, _ = item
            if name not in entries or name in urls or entries[name]['sha256'] != blossom_digest(url):
                raise ValueError(f'unexpected, duplicate or mismatching Blossom asset: {name}')
            urls[name] = url
    if set(urls) != set(entries):
        raise ValueError('missing Blossom URLs')

    platforms = sorted({platform for platform, _ in supported.values()})
    platform_tags = [['f', platform] for platform in platforms]
    assets = {}
    for name, (platform, mime) in sorted(supported.items()):
        entry = entries[name]
        assets[name] = dict(kind=3063, content='', tags=[
            ['i', app_id], ['version', tag], ['commit', commit], ['filename', name],
            ['m', mime], ['f', platform], ['url', urls[name]], ['x', entry['sha256']],
            ['size', str(entry['size'])],
        ])
    refs = []
    if asset_ids is not None:
        if (set(asset_ids) != set(assets) or not all(hex_id(value) for value in asset_ids.values())
                or len(set(asset_ids.values())) != len(assets)):
            raise ValueError('expected one distinct signed 3063 ID per template filename')
        refs = [['e', asset_ids[name], ''] for name in assets]
    return dict(
        application=dict(kind=32267, content='Metiq CLI, daemon and desktop application.', tags=[
            ['d', app_id], ['name', 'Metiq'], *platform_tags, *[['a', repo] for repo in repositories],
        ]),
        assets=assets,
        release=dict(kind=30063, content=notes, tags=[
            ['d', f'{app_id}@{tag}'], ['i', app_id], ['version', tag],
            ['a', f'32267:{publisher}:{app_id}'],
            ['commit', commit], ['c', 'stable'], *platform_tags, *refs,
        ]),
    )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('manifest', type=Path)
    parser.add_argument('artifact_manifests', type=Path, nargs='+')
    parser.add_argument('--app-id', required=True)
    parser.add_argument('--publisher', required=True, help='release owner public key in lowercase hex')
    parser.add_argument('--repo', required=True, action='append')
    parser.add_argument('--asset-ids', type=Path, help='map of filenames to externally signed asset IDs')
    parser.add_argument('--notes', type=Path, help='release notes, optionally linking the Blossom manifest')
    args = parser.parse_args()
    try:
        def read(path):
            return json.loads(path.read_text(encoding='utf-8'))
        result = make_templates(read(args.manifest), [read(p) for p in args.artifact_manifests],
                                args.app_id, args.publisher, args.repo, read(args.asset_ids) if args.asset_ids else None,
                                args.notes.read_text(encoding='utf-8') if args.notes else '')
        print(json.dumps(result, indent=2))
    except (ValueError, TypeError, KeyError, OSError) as exc:
        parser.exit(1, f'{exc}\n')


if __name__ == '__main__':
    main()
