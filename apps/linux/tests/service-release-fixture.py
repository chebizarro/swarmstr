"""Sign a synthetic pair using the release producer's archive/manifest format."""
import json
import os
import platform
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / 'scripts' / 'release'))
from metadata import archive, manifest

# Match the installer's 0700 directories and 0600 metadata regardless of
# the runner's umask (for example, 0002 on a user-group installation).
os.umask(0o077)
root = Path(sys.argv[1])
tag = 'v1.2.3'
arch = {'x86_64': 'amd64', 'aarch64': 'arm64'}[platform.machine()]
asset = f'metiq-{tag}-linux-{arch}.tar.gz'
layout = root / '.metiq-install'
generation = layout / 'gen-1'
bin_dir = root / 'bin'
generation.mkdir(parents=True)
bin_dir.mkdir()
for name in ('metiq', 'metiqd'):
    shutil.copy2(root / name, generation / name)
    (bin_dir / name).symlink_to(f'../.metiq-install/active/{name}')
(layout / 'active').symlink_to('gen-1')
with tempfile.TemporaryDirectory(dir=root) as temporary:
    key = Path(temporary) / 'key.pem'
    archive(generation, generation / asset, 0)
    # The manifest producer accepts only release assets, not installed executables.
    shutil.move(generation / asset, Path(temporary) / asset)
    doc = manifest(tag, '1' * 40, Path(temporary))
    shutil.move(Path(temporary) / asset, generation / asset)
    signed = generation / 'manifest.json'
    signed.write_text(json.dumps(doc) + '\n', encoding='utf-8')
    subprocess.run(['openssl', 'genpkey', '-algorithm', 'RSA', '-pkeyopt', 'rsa_keygen_bits:2048',
                    '-out', str(key)], check=True, capture_output=True)
    public = subprocess.check_output(['openssl', 'pkey', '-in', str(key), '-pubout'], text=True)
    subprocess.run(['openssl', 'dgst', '-sha256', '-sign', str(key), '-out',
                    str(generation / 'manifest.json.sig'), str(signed)], check=True)
print(json.dumps({'rsa_public_keys': [public]}))
