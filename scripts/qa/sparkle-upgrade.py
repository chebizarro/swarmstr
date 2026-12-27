#!/usr/bin/env python3
"""Exercise the pinned Sparkle engine against two disposable bundles."""
import base64
from contextlib import closing
import functools
import http.server
from pathlib import Path
import os
import plistlib
import pwd
import queue
import select
import shutil
import signal
import subprocess
import sys
import threading
import time
import uuid
from xml.etree import ElementTree as ET
from urllib.parse import unquote, urlsplit

app, work, openssl = (Path(arg).resolve() for arg in sys.argv[1:])
account_home = Path(pwd.getpwuid(os.getuid()).pw_dir).resolve()
if any(work.is_relative_to(account_home / folder) for folder in ("Desktop", "Documents", "Downloads")):
    raise SystemExit("Use unprotected scratch (for example ~/Library/Caches) for the update target")
work.mkdir()
home = work / "home"
home.mkdir()
env = dict(os.environ, HOME=str(home), CFFIXED_USER_HOME=str(home),
           XDG_CONFIG_HOME=str(home / "config"), XDG_DATA_HOME=str(home / "data"))
key = work / "test-ed25519.pem"
subprocess.run([openssl, "genpkey", "-algorithm", "ED25519", "-out", key], check=True, env=env)
public = subprocess.check_output([openssl, "pkey", "-in", key, "-pubout", "-outform", "DER"], env=env)
prefix = bytes.fromhex("302a300506032b6570032100")
if not public.startswith(prefix) or len(public) != len(prefix) + 32:
    raise RuntimeError("Unexpected Ed25519 public key encoding")
pub = base64.b64encode(public[len(prefix):]).decode()
ident = "org.metiq.desktop.qa." + uuid.uuid4().hex
share = work / "feed"
share.mkdir()
events = queue.Queue()
nonce = uuid.uuid4().hex


class Handler(http.server.SimpleHTTPRequestHandler):
    def do_GET(self):
        fields = self.path.split("/")
        if len(fields) == 5 and fields[1] == nonce and fields[4].isdigit():
            bundle = urlsplit(self.headers.get("X-Metiq-QA-Bundle", ""))
            if bundle.scheme != "file" or bundle.netloc not in ("", "localhost"):
                self.send_error(400)
                return
            events.put((fields[2], fields[3], int(fields[4]), Path(unquote(bundle.path)).resolve()))
            self.send_response(204)
            self.end_headers()
            return
        super().do_GET()


with http.server.ThreadingHTTPServer(("127.0.0.1", 0), functools.partial(Handler, directory=share)) as server:
    url = f"http://localhost:{server.server_port}"
    bundles = [work / version / "Metiq.app" for version in ("installed", "upgrade")]
    frameworks = app / "Contents" / "Frameworks"
    probe = work / "sparkle-probe"
    subprocess.run(["xcrun", "clang", "-fobjc-arc", "-F", frameworks,
                    "-framework", "AppKit", "-framework", "Sparkle",
                    "-Wl,-rpath,@executable_path/../Frameworks",
                    Path(__file__).with_name("sparkle-probe.m"), "-o", probe], check=True)
    for i, bundle in enumerate(bundles, start=1):
        bundle.parent.mkdir()
        subprocess.run(["ditto", app, bundle], check=True, env=env)
        plist = bundle / "Contents" / "Info.plist"
        info = plistlib.loads(plist.read_bytes())
        info.update(CFBundleExecutable=probe.name, CFBundleIdentifier=ident, CFBundleVersion=f"1.0.{i}",
                    CFBundleShortVersionString=f"1.0.{i}", SUFeedURL=f"{url}/appcast.xml",
                    SUPublicEDKey=pub, SUVerifyUpdateBeforeExtraction=True,
                    MetiqQAEventBase=f"{url}/{nonce}", MetiqQAHome=str(home),
                    NSAppTransportSecurity={"NSAllowsLocalNetworking": True})
        plist.write_bytes(plistlib.dumps(info))
        shutil.copy2(probe, bundle / "Contents" / "MacOS" / probe.name)
        # Keep the actual product bundle and framework, but only launch the
        # fixture executable; neither version opens Metiq profiles or Keychain.
        subprocess.run(["codesign", "--force", "--sign", "-", bundle], check=True, env=env)
        subprocess.run(["codesign", "--verify", "--deep", "--strict", bundle], check=True, env=env)
    archive = share / "Metiq.dmg"
    subprocess.run(["hdiutil", "create", "-quiet", "-format", "UDZO", "-fs", "HFS+",
                    "-volname", "Metiq QA", "-srcfolder", bundles[1].parent, archive], check=True, env=env)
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
    expected = {"1.0.1", "1.0.2"}
    try:
        subprocess.run(["open", "-n", "-g", bundles[0]], check=True, env=env)
        pids = {}
        finish = time.monotonic() + 120
        while expected - pids.keys():
            try:
                event, version, pid, bundle = events.get(timeout=max(0, finish - time.monotonic()))
            except queue.Empty:
                raise RuntimeError(f"Missing launch reports: {sorted(expected - pids.keys())}") from None
            if bundle != bundles[0] or version not in expected or pid <= 0:
                raise RuntimeError(f"Unexpected Sparkle probe: {bundle}, {version}, pid={pid}")
            print(f"{event} {version} pid={pid}", flush=True)
            if event == "error":
                raise RuntimeError("Sparkle rejected the update; see unified log")
            if event == "launched":
                pids[version] = pid
        if pids["1.0.1"] == pids["1.0.2"]:
            raise RuntimeError(f"v2 was not relaunched: {pids}")
        old = subprocess.run(["ps", "-p", str(pids["1.0.1"]), "-o", "command="],
                             text=True, capture_output=True)
        if probe.name in old.stdout:
            raise RuntimeError("v1 is still running")
        updated = plistlib.loads((bundles[0] / "Contents" / "Info.plist").read_bytes())
        if updated["CFBundleVersion"] != "1.0.2":
            raise RuntimeError(f"Expected installed v2, found {updated['CFBundleVersion']}")
        subprocess.run(["codesign", "--verify", "--deep", "--strict", bundles[0]], check=True, env=env)
        print("Sparkle v1 -> v2: verified replacement and relaunch")
    finally:
        server.shutdown()
        thread.join()
        # Sparkle's launchd children have their own process groups and use
        # Darwin's real per-user cache directory, even with an isolated HOME.
        # Only act on the tools with this run's unique bundle or home argument.
        framework = bundles[0] / "Contents" / "Frameworks" / "Sparkle.framework"
        executable = bundles[0] / "Contents" / "MacOS" / probe.name
        library = account_home / "Library"
        cache = library / "Caches" / ident
        pending = set()
        with closing(select.kqueue()) as activity:
            for row in subprocess.check_output(["ps", "-axo", "pid=,command="], text=True).splitlines():
                pid, command = row.split(maxsplit=1)
                if not (command == str(executable) or command.startswith(f"{executable} ") or
                        command.startswith(f"{cache}/") or
                        (command.startswith(f"{framework}/") and (ident in command or str(bundles[0]) in command))):
                    continue
                pid = int(pid)
                try:
                    activity.control([select.kevent(pid, filter=select.KQ_FILTER_PROC,
                                     flags=select.KQ_EV_ADD | select.KQ_EV_ONESHOT,
                                     fflags=select.KQ_NOTE_EXIT)], 0)
                    pending.add(pid)
                    os.kill(pid, signal.SIGTERM)
                except ProcessLookupError:
                    pending.discard(pid)
            timeout = time.monotonic() + 10
            while pending:
                completed = activity.control(None, len(pending), max(0, timeout - time.monotonic()))
                if not completed:
                    raise RuntimeError(f"Sparkle fixture processes still active: {sorted(pending)}")
                pending.difference_update(event.ident for event in completed)
        if cache.is_dir() and not cache.is_symlink():
            shutil.rmtree(cache)
        # Clear the live preferences domain as well as the plist. Otherwise
        # cfprefsd can flush the probe's cached preferences after unlink.
        subprocess.run(["defaults", "delete", ident], capture_output=True)
        (library / "Preferences" / f"{ident}.plist").unlink(missing_ok=True)
