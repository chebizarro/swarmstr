"""Shared NIP-82 executable/DMG inventory and Blossom digest checks."""
import re
from pathlib import PurePosixPath
from urllib.parse import urlsplit

from metadata import grasp_matrix

PLATFORMS = {
    ('linux', 'amd64'): 'linux-x86_64',
    ('linux', 'arm64'): 'linux-aarch64',
    ('darwin', 'amd64'): 'darwin-x86_64',
    ('darwin', 'arm64'): 'darwin-arm64',
    ('windows', 'amd64'): 'windows-x86_64',
    ('windows', 'arm64'): 'windows-aarch64',
}
EXECUTABLE = {
    'linux': 'application/x-executable',
    'darwin': 'application/x-mach-binary',
    'windows': 'application/vnd.microsoft.portable-executable',
}
DMG = 'application/x-apple-diskimage'


def hex_id(value, length=64):
    return isinstance(value, str) and re.fullmatch(f'[0-9a-f]{{{length}}}', value) is not None


def installable(tag):
    assets = {}
    for name, (os, arch, _) in grasp_matrix(tag).items():
        ext = '.exe' if os == 'windows' else ''
        if name in {f'{bin}-{tag}-{os}-{arch}{ext}' for bin in ('metiq', 'metiqd')}:
            assets[name] = (PLATFORMS[os, arch], EXECUTABLE[os])
        elif name.endswith('.dmg'):
            assets[name] = (PLATFORMS[os, arch], DMG)
    return assets


def blossom_digest(url):
    parsed = urlsplit(url)
    name = PurePosixPath(parsed.path).name
    digest = name.split('.', 1)[0]
    if (parsed.scheme not in ('https', 'http') or not parsed.hostname or parsed.username
            or parsed.password or parsed.fragment or not hex_id(digest)):
        raise ValueError(f'not a Blossom blob URL: {url}')
    return digest
