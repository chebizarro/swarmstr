#!/usr/bin/env python3
"""Check the exact signed kind-3063 events frozen in a release allocation."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
from urllib.parse import urlsplit
from urllib.request import urlopen

from nostr_release import DMG, blossom_digest, hex_id, installable


def nak(*args, event=None):
    return subprocess.run(['nak', *args], input=event or '', capture_output=True,
                          check=True, text=True, timeout=90).stdout


def verify(raw, events, publisher, app, version, commit):
    expected = installable(version)
    seen = set()
    for e in events:
        def one(key):
            values = [t[1] for t in e['tags'] if len(t) >= 2 and t[0] == key]
            if len(values) != 1:
                raise ValueError(f'missing or ambiguous {key} on {e["id"]}')
            return values[0]

        name = one('filename')
        if (e['kind'] != 3063 or e['pubkey'] != publisher or one('i') != app
                or one('version') != version or one('commit') != commit
                or expected.get(name) != (one('f'), one('m')) or name in seen):
            raise ValueError(f'unexpected or duplicate asset: {name}')
        digest, size, url = one('x'), int(one('size')), one('url')
        if size <= 0 or digest != blossom_digest(url):
            raise ValueError(f'invalid size or Blossom reference: {name}')
        if one('m') == DMG:
            # DMG bytes are checked against the publication, not rebuilt.
            with urlopen(url, timeout=60) as data:
                hasher = hashlib.sha256()
                count = 0
                while chunk := data.read(1024 * 1024):
                    count += len(chunk)
                    if count > size:
                        raise ValueError(f'oversized DMG: {name}')
                    hasher.update(chunk)
                actual = hasher.hexdigest()
        else:
            with (raw / name).open('rb') as data:
                count = os.fstat(data.fileno()).st_size
                actual = hashlib.file_digest(data, 'sha256').hexdigest()
        if (count, actual) != (size, digest):
            raise ValueError(f'size or SHA-256 mismatch: {name}')
        seen.add(name)
        print(f'{name}: {"Blossom" if one("m") == DMG else "rebuilt"} SHA-256 verified')
    if seen != set(expected):
        raise ValueError(f'missing assets: {sorted(set(expected) - seen)}')


def main():
    ids = json.loads(os.environ['NGIT_CI_RELEASE_ASSETS'])
    kind, publisher, app = os.environ['NGIT_CI_RELEASE_APPLICATION'].split(':', 2)
    version = os.environ['NGIT_CI_RELEASE_VERSION']
    expected = installable(version)
    if (kind != '32267' or not hex_id(publisher) or not isinstance(ids, list)
            or len(ids) != len(expected) or not all(hex_id(id_) for id_ in ids)
            or len(set(ids)) != len(ids)):
        raise ValueError('invalid frozen release context or wrong asset count')
    # No outbox discovery or implicit/default relays. The repository naddr is
    # supplied by the allocation. nak uses an exact REQ and closes at EOSE.
    relays = json.loads(nak('decode', os.environ['NGIT_CI_REPOSITORY'])).get('relays', [])
    if not relays or any(urlsplit(r).scheme not in ('ws', 'wss') or not urlsplit(r).hostname for r in relays):
        raise ValueError('missing or invalid signed repository relay hints')
    lines = nak('req', '-k', '3063', '-a', publisher, *[arg for id_ in ids for arg in ('-i', id_)], *relays)
    events = {}
    for line in lines.splitlines():
        event = json.loads(line)
        if event['id'] not in ids:
            raise ValueError('relay returned an event outside the allocation')
        nak('verify', event=line + '\n')
        events[event['id']] = event
    if events.keys() != set(ids):
        raise ValueError('missing exact asset event(s) at EOSE')
    verify(Path(sys.argv[1]), events.values(), publisher, app, version, os.environ['NGIT_CI_COMMIT_SHA'])


if __name__ == '__main__':
    try:
        main()
    except (ValueError, KeyError, OSError, subprocess.SubprocessError) as exc:
        sys.exit(f'release verification failed: {exc}')
