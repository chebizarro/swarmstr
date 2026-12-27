import tempfile
import unittest
import xml.etree.ElementTree as ET
import zipfile
from pathlib import Path

from appinstaller import APPX, FEED, appinstaller


class AppInstallerTests(unittest.TestCase):
    def test_feed_tracks_package_identity_and_never_forces_downgrade(self):
        with tempfile.TemporaryDirectory() as directory:
            package = Path(directory) / "Metiq.msix"
            root = ET.Element(f"{APPX}Package")
            publisher = "CN=Metiq & Release"
            ET.SubElement(root, f"{APPX}Identity", Name="Metiq.Desktop", Publisher=publisher,
                          Version="1.2.3.65535", ProcessorArchitecture="arm64")
            with zipfile.ZipFile(package, "w") as archive:
                archive.writestr("AppxManifest.xml", ET.tostring(root))
            feed_url = "https://example.test/latest/Metiq.appinstaller"
            package_url = "https://example.test/v1.2.3/Metiq.msix"
            result = ET.fromstring(appinstaller(package, "arm64", feed_url, package_url))
            ns = f"{{{FEED}}}"
            self.assertEqual(result.attrib, {"Uri": feed_url, "Version": "1.2.3.65535"})
            self.assertEqual(result.find(f"{ns}MainPackage").attrib,
                             dict(Name="Metiq.Desktop", Publisher=publisher, Version="1.2.3.65535",
                                  ProcessorArchitecture="arm64", Uri=package_url))
            self.assertIsNotNone(result.find(f"{ns}UpdateSettings/{ns}OnLaunch"))
            self.assertIsNone(result.find(f".//{ns}ForceUpdateFromAnyVersion"))
            with self.assertRaisesRegex(ValueError, "unexpected MSIX identity"):
                appinstaller(package, "x64", feed_url, package_url)
