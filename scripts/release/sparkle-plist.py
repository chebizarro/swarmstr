"""Insert Sparkle settings before platform signing."""
import json
import plistlib
from pathlib import Path
import sys

from metadata import ROOT

plist, tag, arch = sys.argv[1:]
path = Path(plist)
identity = json.loads((ROOT / 'internal/releasetrust/release-identity.json').read_text())
bundle = plistlib.loads(path.read_bytes())
release = f'download/{tag}' if '-' in tag else 'latest/download'
bundle['SUFeedURL'] = f'https://github.com/{identity["repository"]}/releases/{release}/appcast-{arch}.xml'
bundle['SUPublicEDKey'] = identity['sparkle_public_key']
bundle['SUVerifyUpdateBeforeExtraction'] = True
path.write_bytes(plistlib.dumps(bundle))
