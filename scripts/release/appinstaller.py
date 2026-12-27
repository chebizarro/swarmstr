"""Generate a stable App Installer feed from the shipped MSIX identity."""
import argparse
import json
from pathlib import Path
import re
import xml.etree.ElementTree as ET
import zipfile

from metadata import ROOT, version

APPX = "{http://schemas.microsoft.com/appx/manifest/foundation/windows10}"
FEED = "http://schemas.microsoft.com/appx/appinstaller/2018"


def appinstaller(package, arch, feed_url, package_url):
    with zipfile.ZipFile(package) as archive:
        identity = ET.fromstring(archive.read("AppxManifest.xml")).find(f"{APPX}Identity")
    if identity is None or identity.get("Name") != "Metiq.Desktop" or identity.get("ProcessorArchitecture") != arch:
        raise ValueError("unexpected MSIX identity or processor architecture")
    publisher, build = identity.get("Publisher"), identity.get("Version")
    if not publisher or not build or not re.fullmatch(r"[0-9]+(?:\.[0-9]+){3}", build):
        raise ValueError("missing MSIX publisher or four-part version")
    root = ET.Element("AppInstaller", xmlns=FEED, Version=build, Uri=feed_url)
    ET.SubElement(root, "MainPackage", Name=identity.attrib["Name"],
                  Publisher=publisher, Version=build, ProcessorArchitecture=arch, Uri=package_url)
    settings = ET.SubElement(root, "UpdateSettings")
    ET.SubElement(settings, "OnLaunch", HoursBetweenUpdateChecks="0")
    return ET.tostring(root, encoding="utf-8", xml_declaration=True) + b"\n"


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("tag")
    parser.add_argument("arch", choices=("amd64", "arm64"))
    parser.add_argument("directory", type=Path)
    args = parser.parse_args()
    version(args.tag)
    identity = json.loads((ROOT / "internal/releasetrust/release-identity.json").read_bytes())
    releases = f'https://github.com/{identity["repository"]}/releases'
    location = f"{releases}/download/{args.tag}"
    feed_location = location if "-" in args.tag else f"{releases}/latest/download"
    package = f"Metiq-{args.tag}-windows-{args.arch}.msix"
    feed = f"Metiq-windows-{args.arch}.appinstaller"
    (args.directory / feed).write_bytes(appinstaller(
        args.directory / package, "x64" if args.arch == "amd64" else "arm64",
        f"{feed_location}/{feed}", f"{location}/{package}",
    ))


if __name__ == "__main__":
    main()
