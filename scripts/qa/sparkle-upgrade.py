#!/usr/bin/env python3
"""Exercise the pinned Sparkle engine against two disposable bundles."""
import base64
import functools
import http.server
from pathlib import Path
import os
import plistlib
import pwd
import shutil
import signal
import subprocess
import sys
import threading
import uuid
from xml.etree import ElementTree as ET

app, tool, work, openssl = map(Path, sys.argv[1:])
work.mkdir()
home = work / "home"
home.mkdir()
env = dict(os.environ, HOME=str(home), CFFIXED_USER_HOME=str(home),
           XDG_CONFIG_HOME=str(home / "config"), XDG_DATA_HOME=str(home / "data"))
key = work / "test-ed25519.pem"
subprocess.run([openssl, "genpkey", "-algorithm", "ED25519", "-out", key], check=True, env=env)
public = subprocess.check_output([openssl, "pkey", "-in", key, "-pubout", "-outform", "DER"], env=env)
prefix = bytes.fromhex("302a300506032b6570032100")
assert public.startswith(prefix) and len(public) == len(prefix) + 32
pub = base64.b64encode(public[len(prefix):]).decode()
ident = "org.metiq.desktop.qa." + uuid.uuid4().hex
share = work / "feed"
share.mkdir()
with http.server.ThreadingHTTPServer(("127.0.0.1", 0), functools.partial(http.server.SimpleHTTPRequestHandler, directory=share)) as server:
    url = f"http://localhost:{server.server_port}"
    bundles = [work / version / "Metiq.app" for version in ("installed", "upgrade")]
    for i, bundle in enumerate(bundles, start=1):
        bundle.parent.mkdir()
        subprocess.run(["ditto", app, bundle], check=True, env=env)
        plist = bundle / "Contents" / "Info.plist"
        info = plistlib.loads(plist.read_bytes())
        info.update(CFBundleIdentifier=ident, CFBundleVersion=f"1.0.{i}",
                    CFBundleShortVersionString=f"1.0.{i}", SUFeedURL=f"{url}/appcast.xml",
                    SUPublicEDKey=pub, SUVerifyUpdateBeforeExtraction=True,
                    NSAppTransportSecurity={"NSAllowsLocalNetworking": True})
        plist.write_bytes(plistlib.dumps(info))
        subprocess.run(["codesign", "--force", "--sign", "-", bundle], check=True, env=env)
        subprocess.run(["codesign", "--verify", "--deep", "--strict", bundle], check=True, env=env)
    archive = share / "Metiq.zip"
    subprocess.run(["ditto", "-c", "-k", "--keepParent", bundles[1], archive], check=True, env=env)
    sign = subprocess.check_output([openssl, "pkeyutl", "-sign", "-rawin", "-inkey", key, "-in", archive], env=env)
    ns = "http://www.andymatuschak.org/xml-namespaces/sparkle"
    ET.register_namespace("sparkle", ns)
    feed = ET.Element("rss", version="2.0")
    channel = ET.SubElement(feed, "channel")
    ET.SubElement(channel, "title").text = "Metiq fixture"
    item = ET.SubElement(channel, "item")
    ET.SubElement(item, "title").text = "Metiq fixture update"
    ET.SubElement(item, f"{{{ns}}}version").text = "1.0.2"
    ET.SubElement(item, "enclosure", {"url": f"{url}/{archive.name}", "type": "application/octet-stream",
                                      "length": str(archive.stat().st_size),
                                      f"{{{ns}}}edSignature": base64.b64encode(sign).decode()})
    ET.ElementTree(feed).write(share / "appcast.xml", encoding="UTF-8", xml_declaration=True)
    thread = threading.Thread(target=server.serve_forever)
    thread.start()
    try:
        subprocess.run([tool, bundles[0], "--check-immediately", "--verbose",
                        "--user-agent-name", "Metiq QA"], check=True, env=env, timeout=180)
        updated = plistlib.loads((bundles[0] / "Contents" / "Info.plist").read_bytes())
        assert updated["CFBundleVersion"] == "1.0.2", updated["CFBundleVersion"]
        subprocess.run(["codesign", "--verify", "--deep", "--strict", bundles[0]], check=True, env=env)
        print("Sparkle v1 -> v2: verified installed bundle and release enclosure")
    finally:
        server.shutdown()
        thread.join()
        # Sparkle's launchd children have their own process groups and use
        # Darwin's real per-user cache directory, even with an isolated HOME.
        # Only act on the tools with this run's unique bundle or home argument.
        framework = tool.parent.parent / "Frameworks" / "Sparkle.framework"
        for row in subprocess.check_output(["ps", "-axo", "pid=,command="], text=True).splitlines():
            pid, command = row.split(maxsplit=1)
            if command.startswith(f"{framework}/") and (ident in command or str(bundles[0]) in command):
                try:
                    os.kill(int(pid), signal.SIGTERM)
                except ProcessLookupError:
                    pass
        library = Path(pwd.getpwuid(os.getuid()).pw_dir) / "Library"
        cache = library / "Caches" / ident
        if cache.is_dir() and not cache.is_symlink():
            shutil.rmtree(cache)
        (library / "Preferences" / f"{ident}.plist").unlink(missing_ok=True)
