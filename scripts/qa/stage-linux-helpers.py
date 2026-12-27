#!/usr/bin/env python3
"""Stage a signed TEST helper generation without installing or starting anything.

Run on the Linux test machine with its native QA metiq/metiqd binaries. Save
stdout as release-identity.json *only in a disposable app source/build copy*.
The private key is deleted by the signing fixture. The binaries must already
be built to use a disposable state home and a unique service name before any
supervisor operation. This script does not set either or change the trust
configuration of the checkout or installed app.
"""

import argparse
import os
from pathlib import Path
import platform
import shutil
import subprocess
import sys


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--prefix", required=True, type=Path, help="new absolute staging directory")
    parser.add_argument("--cli", required=True, type=Path)
    parser.add_argument("--daemon", required=True, type=Path)
    args = parser.parse_args()
    if sys.platform != "linux" or platform.machine() not in ("aarch64", "x86_64"):
        parser.error("requires native Linux arm64 or amd64")
    prefix = args.prefix
    if not prefix.is_absolute() or prefix.resolve() != prefix or not prefix.parent.is_dir():
        parser.error("prefix must be a canonical absolute path with an existing parent")
    if any(not source.is_file() or not os.access(source, os.X_OK) for source in (args.cli, args.daemon)):
        parser.error("cli and daemon must be executable files")
    fixture = Path(__file__).resolve().parents[2] / "apps/linux/tests/service-release-fixture.py"
    os.umask(0o077)
    try:
        prefix.mkdir(mode=0o700)
    except FileExistsError:
        parser.error("prefix already exists; refusing to change it")
    try:
        for source, name in ((args.cli, "metiq"), (args.daemon, "metiqd")):
            shutil.copyfile(source, prefix / name)
            (prefix / name).chmod(0o700)
        identity = subprocess.check_output([sys.executable, "-B", str(fixture), str(prefix)], text=True)
        for name in ("metiq", "metiqd"):
            (prefix / name).unlink()
    except BaseException:
        shutil.rmtree(prefix)
        raise
    print(identity, end="")


if __name__ == "__main__":
    main()
