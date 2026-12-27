"""Run the real bootstraps and updater against an isolated HTTPS release."""
import contextlib
import ctypes
import http.server
import json
import os
from pathlib import Path
import platform
import plistlib
import select
import selectors
import shutil
import signal
import stat
import ssl
import subprocess
import sys
import tarfile
import zipfile
import tempfile
import threading
import time
import uuid

from metadata import ROOT


def run(*args, env=None, stdin=None, fail=False, expected=None, timeout=900):
    result = subprocess.run(
        list(map(str, args)), cwd=ROOT, env=env, input=stdin,
        stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, timeout=timeout,
        start_new_session=os.name != "nt",
    )
    print(result.stdout, end="", flush=True)
    if (result.returncode != 0) != fail or expected and expected not in result.stdout:
        raise RuntimeError(f"{args[0]} exited {result.returncode}; expected "
                           f"{'failure' if fail else 'success'}{f' with {expected!r}' if expected else ''}")
    return result.stdout


@contextlib.contextmanager
def serve(work):
    cert, key = work / "ca.pem", work / "tls-key.pem"
    run("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
        "-subj", "/CN=Metiq installer fixture", "-addext", "subjectAltName=IP:127.0.0.1",
        "-keyout", key, "-out", cert)
    handler = lambda *a, **kw: http.server.SimpleHTTPRequestHandler(*a, directory=work / "served", **kw)
    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler)
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain(cert, key)
    server.socket = tls.wrap_socket(server.socket, server_side=True)
    thread = threading.Thread(target=server.serve_forever)
    thread.start()
    try:
        yield f"https://127.0.0.1:{server.server_port}", cert
    finally:
        server.shutdown()
        thread.join()
        server.server_close()


def kill_during_staging(work, cli, env, release_url, tag, stage, architecture, os_name):
    """Hold the staged pair's version probe, before the active pointer moves."""
    candidate = work / "staging-candidate"
    shutil.copytree(stage, candidate)
    ready, hold = work / "staging-ready", work / "staging-hold"
    os.mkfifo(ready, 0o600)
    os.mkfifo(hold, 0o600)
    probe = candidate / "metiq"
    probe.unlink()
    probe.write_text('#!/bin/sh\nprintf ready > "$METIQ_TEST_STAGE_READY"\nexec /bin/cat "$METIQ_TEST_STAGE_HOLD"\n')
    probe.chmod(0o755)
    folder = work / "served" / "interrupted"
    folder.mkdir()
    asset = folder / f"metiq-{tag}-{os_name}-{architecture}.tar.gz"
    run(sys.executable, "-B", ROOT / "scripts/release/metadata.py", "archive", candidate, asset, "0")
    run(sys.executable, "-B", ROOT / "scripts/release/fixture.py", work, tag, folder)
    gated_env = dict(env, METIQ_TEST_STAGE_READY=str(ready), METIQ_TEST_STAGE_HOLD=str(hold))
    with tempfile.TemporaryFile() as output, selectors.DefaultSelector() as selector:
        # Open both ends so the readiness read cannot see premature EOF.
        fd = os.open(ready, os.O_RDWR | os.O_NONBLOCK)
        try:
            selector.register(fd, selectors.EVENT_READ)
            with subprocess.Popen([cli, "update", "--tag", tag, "--base-url", release_url], cwd=ROOT,
                                  env=gated_env, stdout=output, stderr=output, start_new_session=True) as proc:
                try:
                    assert selector.select(timeout=90) and os.read(fd, 5) == b"ready", "staging probe did not run"
                finally:
                    with contextlib.suppress(ProcessLookupError):
                        os.killpg(proc.pid, signal.SIGKILL)
                assert proc.wait(timeout=10) == -signal.SIGKILL, "updater was not killed in staging"
        finally:
            os.close(fd)
    print("Interrupted staged version probe: SIGKILL (-9)", flush=True)


def quit_gtk(env, work):
    app = os.environ.get("METIQ_INSTALL_GTK_APP")
    if not app:
        return
    # Use a private display, session bus and runtime dir. The app is not
    # paired: only its real Quit action and service independence are under test.
    runtime = work / "gtk-runtime"
    runtime.mkdir(mode=0o700)
    gtk_env = dict(env, XDG_RUNTIME_DIR=str(runtime), XDG_CONFIG_HOME=str(runtime))
    run("timeout", "45s", "dbus-run-session", "--", "xvfb-run", "-a", "sh", "-eu", "-c", """
        "$1" &
        app=$!
        trap 'kill "$app" 2>/dev/null || true' EXIT
        gdbus wait --session --timeout 30 org.metiq.Desktop
        gapplication action org.metiq.Desktop quit
        wait "$app"
        trap - EXIT
        """, "sh", app, env=gtk_env)


def mac_executable(pid):
    buf = ctypes.create_string_buffer(4096)
    proc_pidpath = ctypes.CDLL("/usr/lib/libproc.dylib").proc_pidpath
    if proc_pidpath(pid, buf, len(buf)) <= 0:
        raise ProcessLookupError(pid)
    return Path(os.fsdecode(buf.value))


@contextlib.contextmanager
def mac_exit_watch(pid):
    with contextlib.closing(select.kqueue()) as watch:
        event = select.kevent(pid, filter=select.KQ_FILTER_PROC,
                              flags=select.KQ_EV_ADD | select.KQ_EV_ONESHOT,
                              fflags=select.KQ_NOTE_EXIT)
        watch.control([event], 0)
        yield watch


def quit_macos(work, home):
    # Launch a disposable, unpaired copy only. Foundation and Launch Services
    # both get the synthetic home even when they ignore POSIX HOME.
    bundle = work / "Metiq.app"
    run("ditto", os.environ["METIQ_INSTALL_MAC_APP"], bundle)
    info = bundle / "Contents/Info.plist"
    plist = plistlib.loads(info.read_bytes())
    assert plist["CFBundleIdentifier"] == "org.metiq.desktop", "expected a Metiq developer bundle"
    bundle_id = f"org.metiq.quit-qa.{uuid.uuid4().hex}"
    plist["CFBundleIdentifier"] = bundle_id
    plist["LSEnvironment"] = {"CFFIXED_USER_HOME": str(home), "HOME": str(home)}
    plist.pop("SUFeedURL", None)
    info.write_bytes(plistlib.dumps(plist))
    run("codesign", "--force", "--sign", "-", bundle)
    launcher = work / "open-app.swift"
    launcher.write_text(r'''import AppKit
Task { @MainActor in
    do {
        let config = NSWorkspace.OpenConfiguration()
        config.activates = false
        config.addsToRecentItems = false
        config.promptsUserIfNeeded = false
        config.environment = ["CFFIXED_USER_HOME": CommandLine.arguments[2], "HOME": CommandLine.arguments[2]]
        let app = try await NSWorkspace.shared.openApplication(
            at: URL(fileURLWithPath: CommandLine.arguments[1]), configuration: config)
        print("METIQ_APP_PID=" + String(app.processIdentifier))
        exit(0)
    } catch { print(error); exit(1) }
}
RunLoop.main.run()
''')
    exe = bundle / "Contents" / "MacOS" / plist["CFBundleExecutable"]
    register = "/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"
    pid = None
    try:
        result = run("swift", launcher, bundle, home, timeout=60)
        pid = int(next(line.removeprefix("METIQ_APP_PID=") for line in result.splitlines()
                       if line.startswith("METIQ_APP_PID=")))
        assert mac_executable(pid).samefile(exe), "Launch Services returned a different app"
        with mac_exit_watch(pid) as watch:
            run("osascript", "-e", "with timeout of 15 seconds", "-e",
                f'tell application id "{bundle_id}" to quit', "-e", "end timeout", timeout=20)
            assert watch.control(None, 1, 30), "app did not exit after Quit"
        pid = None
    finally:
        try:
            if pid is not None:
                with contextlib.suppress(ProcessLookupError):
                    if mac_executable(pid).samefile(exe):
                        with mac_exit_watch(pid) as watch:
                            os.kill(pid, signal.SIGTERM)
                            if not watch.control(None, 1, 5):
                                os.kill(pid, signal.SIGKILL)
                                assert watch.control(None, 1, 5), "fixture app did not exit during cleanup"
        finally:
            run(register, "-u", bundle)


@contextlib.contextmanager
def running_service(env, home, cli, daemon, fixture, launchd_label):
    if not fixture:
        yield lambda: None
        return
    if not launchd_label and os.path.lexists(Path.home() / ".metiq/.env"):
        raise RuntimeError("refusing a shared systemd qualification with an operator environment file")
    actual_xdg = os.environ.get("XDG_CONFIG_HOME") or str(Path.home() / ".config")
    state = home / ".metiq"
    for name in ("bootstrap.json", "config.json"):
        with (state / name).open("xb") as f:
            f.write((Path(fixture) / name).read_bytes())
        (state / name).chmod(stat.S_IRUSR | stat.S_IWUSR)
    original = env["XDG_CONFIG_HOME"]
    if launchd_label:
        target = f"gui/{os.geteuid()}/{launchd_label}"
        unit = home / "Library" / "LaunchAgents" / (launchd_label + ".plist")
        run("/bin/launchctl", "print", target, env=env, fail=True, expected="Could not find service")
    else:
        # Do not take over an existing registration on a shared VM.
        env["XDG_CONFIG_HOME"] = actual_xdg
        state_output = run("systemctl", "--user", "show", "-p", "LoadState", "-p", "FragmentPath",
                           "-p", "DropInPaths", "metiqd.service", env=env)
        if set(state_output.splitlines()) != {"LoadState=not-found", "FragmentPath=", "DropInPaths="}:
            raise RuntimeError("user manager already has a metiqd unit; refusing to change it")
        unit = Path(actual_xdg) / "systemd/user/metiqd.service"
    installed = False
    try:
        if os.path.lexists(unit):
            raise RuntimeError("existing Metiq user descriptor; refusing to change it")
        run(cli, "daemon", "--service", "install", "--bin", daemon, env=env)
        installed = True
        if launchd_label:
            # launchctl can return while xpcproxy is still starting. Watch the
            # daemon's readiness publication, not elapsed time or PID polling.
            fd = os.open(state, os.O_RDONLY)
            try:
                with contextlib.closing(select.kqueue()) as watch:
                    event = select.kevent(fd, filter=select.KQ_FILTER_VNODE,
                                          flags=select.KQ_EV_ADD | select.KQ_EV_CLEAR,
                                          fflags=select.KQ_NOTE_WRITE)
                    watch.control([event], 0)
                    run(cli, "daemon", "--service", "start", env=env)
                    deadline = time.monotonic() + 75
                    while not (state / "service-ready").is_dir():
                        remaining = deadline - time.monotonic()
                        if remaining <= 0 or not watch.control(None, 1, remaining):
                            raise RuntimeError("launchd daemon did not publish readiness")
            finally:
                os.close(fd)
        else:
            run(cli, "daemon", "--service", "start", env=env, expected="running")

        def assert_running():
            result = run(cli, "daemon", "--service", "--json", "status", env=env)
            service = json.loads(result)["status"]
            assert service["state"] == "running", service["state"]
            if launchd_label:
                running = mac_executable(service["pid"])
            else:
                running = Path(f"/proc/{service['pid']}/exe").resolve(strict=True)
            assert running.samefile(daemon), f"unexpected running service generation: {running}"
            return service["pid"]

        yield assert_running
    finally:
        if installed:
            run(cli, "daemon", "--service", "uninstall", env=env)
            assert not os.path.lexists(unit)
            if launchd_label:
                run("/bin/launchctl", "print", target, env=env, fail=True, expected="Could not find service")
        env["XDG_CONFIG_HOME"] = original


def main(work):
    os_name = {"Darwin": "darwin", "Linux": "linux", "Windows": "windows"}[platform.system()]
    architecture = {"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[platform.machine().lower()]
    win = os_name == "windows"
    ext = ".exe" if win else ""
    suffix = ".zip" if win else ".tar.gz"
    first, next_tag = "v0.0.1-alpha.2", "v0.0.1"
    env = os.environ.copy()
    home, prefix = work / "home", work / "prefix with spaces"
    home.mkdir()
    runtime = work / "runtime"
    runtime.mkdir()
    for k in ("HOME", "USERPROFILE"):
        env[k] = str(home)
    # Shell/tool caches and scratch belong to the fixture but are not
    # installer state. Keeping them outside HOME preserves the dry-run check.
    for k in ("XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "TMPDIR", "TMP", "TEMP"):
        env[k] = str(runtime)
    if win:
        for k in ("APPDATA", "LOCALAPPDATA"):
            path = runtime / k.lower()
            path.mkdir()
            env[k] = str(path)
    for k in ("METIQ_ADMIN_ADDR", "METIQ_ADMIN_TOKEN", "METIQ_GITHUB_REPO", "METIQ_VERSION",
              "METIQ_RELEASE_BASE_URL", "METIQ_NO_ONBOARD", "METIQ_NO_SERVICE", "DRY_RUN"):
        env.pop(k, None)
    env["NO_COLOR"] = "1"
    env["CGO_ENABLED"] = "0"
    # Keep tooling's compiler/module cache separate from the synthetic operator.
    build_env = os.environ.copy()
    build_env.update(CGO_ENABLED="0", GOOS=os_name, GOARCH=architecture, GOTOOLCHAIN="local")
    fixture = ROOT / "scripts/release/fixture.py"
    run(sys.executable, "-B", fixture, work)
    openssl = "openssl"
    pub = run(openssl, "pkey", "-in", work / "test-private.pem", "-pubout")
    identity = ROOT / "internal/releasetrust/release-identity.json"
    pinned = work / "identity.json"
    pinned.write_text(json.dumps(dict(json.loads(identity.read_text()), rsa_public_keys=[pub])))
    overlay = work / "overlay.json"
    replacements = {str(identity): str(pinned)}
    native_fixture = os.environ.get("METIQ_INSTALL_NATIVE_CONFIG")
    launchd_label = None
    if native_fixture and os_name == "darwin":
        launchd_label = f"org.metiq.install-qa.{uuid.uuid4().hex}"
        source = ROOT / "internal/daemonservice/launchd.go"
        original = 'const agentLabel = "com.metiq.metiqd"'
        content = source.read_text()
        assert content.count(original) == 1, "refusing to build launchd fixture without a unique label"
        unique = work / "launchd.go"
        unique.write_text(content.replace(original, f'const agentLabel = "{launchd_label}"'))
        replacements[str(source)] = str(unique)
    overlay.write_text(json.dumps({"Replace": replacements}))
    for tag in (first, next_tag):
        stage, folder = work / ("stage-" + tag), work / "served" / tag
        stage.mkdir()
        folder.mkdir(parents=True)
        run("go", "build", f"-overlay={overlay}", "-trimpath", "-ldflags", f"-X main.version={tag}",
            "-o", str(stage) + os.sep, "./cmd/metiq", "./cmd/metiqd", env=build_env)
        asset = folder / f"metiq-{tag}-{os_name}-{architecture}{suffix}"
        run(sys.executable, "-B", ROOT / "scripts/release/metadata.py", "archive", stage, asset, "0")
        run(sys.executable, "-B", fixture, work, tag, folder)
    cli, daemon = (prefix / "bin" / (n + ext) for n in ("metiq", "metiqd"))
    script = "install.ps1" if win else "install.sh"

    def install(tag, server, dry=False, fail=False, expected=None, installed_prefix=prefix, rendered=True):
        installer_path = work / script if rendered else ROOT / "scripts" / script
        common = [tag, str(installed_prefix), server]
        if win:
            options = ["-Tag", common[0], "-Prefix", common[1], "-BaseUrl", common[2], "-NoOnboard"]
            if dry:
                options.append("-DryRun")
            run("pwsh", "-NoProfile", "-File", installer_path, *options, env=env, fail=fail, expected=expected)
        else:
            options = ["--tag", common[0], "--prefix", common[1], "--base-url", common[2], "--no-desktop"]
            if dry:
                options.append("--dry-run")
            run("bash", "-s", "--", *options, stdin=installer_path.read_text(), env=env, fail=fail, expected=expected)

    with serve(work) as (base, cert):
        env["CURL_CA_BUNDLE"] = str(cert)
        install(first, f"{base}/{first}", dry=True, expected="dry run")
        assert not prefix.exists(), "dry run created the install prefix"
        assert not list(home.iterdir()), f"dry run wrote to HOME: {sorted(p.name for p in home.iterdir())}"
        install(first, f"{base}/{first}", rendered=False, fail=True, expected="pinned production RSA")
        assert not prefix.exists()
        install(first, f"{base}/{first}", expected="CLI installed" if win else "No interactive terminal")
        run(cli, "version", env=env, expected=first)
        run(daemon, "--version", env=env, expected=first)
        install(first, f"{base}/{first}", expected="CLI installed")

        bad = work / "served" / "bad"
        shutil.copytree(work / "served" / next_tag, bad)
        a = next(bad.glob("metiq-*"))
        with a.open("r+b") as f:
            f.write(b"corrupt")
        install(next_tag, f"{base}/bad", fail=True, expected="checksum mismatch")
        a.unlink()
        install(next_tag, f"{base}/bad", fail=True, expected="download failed")
        # Sign the malformed archive: a checksum failure would not exercise
        # the bootstrap's pre-execution archive check.
        if win:
            with zipfile.ZipFile(a, "w") as z:
                z.writestr("../escape.exe", "unsafe")
        else:
            with tarfile.open(a, "w:gz") as tar:
                tar.add(work / ("stage-" + next_tag) / "metiq", arcname="../escape")
        run(sys.executable, "-B", fixture, work, next_tag, bad)
        install(next_tag, f"{base}/bad", fail=True, expected="unsafe path" if not win else "Unsafe path")
        assert not (work / ("escape" + ext)).exists()
        run(cli, "version", env=env, expected=first)
        with running_service(env, home, cli, daemon, native_fixture, launchd_label) as assert_running:
            pid = assert_running()
            if os.environ.get("METIQ_INSTALL_MAC_APP"):
                assert launchd_label and pid, "macOS Quit check requires a running test-unique launchd job"
                quit_macos(work, home)
                assert assert_running() == pid, "macOS Quit stopped or restarted the daemon"
                print(f"macOS Apple Event Quit exited; launchd daemon PID {pid} unchanged", flush=True)
            if os.environ.get("METIQ_INSTALL_GTK_APP"):
                assert pid, "GTK Quit check requires a running managed service"
                quit_gtk(env, work)
                assert assert_running() == pid, "GTK Quit stopped or restarted the daemon"
                print(f"GTK Quit exited normally; systemd daemon PID {pid} unchanged", flush=True)
            state = home / ".metiq"
            retained = {p: p.read_bytes() for p in (state / ".env", state / "config.json", state / "bootstrap.json")
                        if p.exists()}
            assert retained
            install(first, f"{base}/{first}", expected="CLI installed")
            assert assert_running() == pid, "same-version reinstall restarted the service"
            if not win:
                active = cli.resolve(strict=True)
                kill_during_staging(work, cli, env, f"{base}/interrupted", next_tag,
                                    work / ("stage-" + next_tag), architecture, os_name)
                assert cli.resolve(strict=True) == active, "staging changed the active generation"
                assert assert_running() == pid, "staging stopped or restarted the existing service"
                run(cli, "version", env=env, expected=first)
                run(daemon, "--version", env=env, expected=first)
            run(cli, "update", "--tag", next_tag, "--base-url", f"{base}/{next_tag}", env=env)
            run(cli, "version", env=env, expected=next_tag)
            run(daemon, "--version", env=env, expected=next_tag)
            assert_running()
            install(first, f"{base}/{first}", fail=True, expected="downgrade")
            hold = state / "update.hold"
            hold.write_text("true\n", newline="\n")
            run(cli, "update", "--tag", next_tag, "--base-url", f"{base}/{next_tag}", env=env, fail=True, expected="held")
            hold.unlink()
            run(cli, "update", "rollback", env=env)
            run(cli, "version", env=env, expected=first)
            run(daemon, "--version", env=env, expected=first)
            assert_running()
            for path, content in retained.items():
                assert path.read_bytes() == content, f"update or rollback modified {path.name}"
            print("Verified local rollback and retained user data", flush=True)
        if win:
            run(cli, "uninstall", env=env, fail=True, expected="external copy")
            run(cli, "version", env=env, expected=first)
            run(work / ("stage-" + next_tag) / ("metiq" + ext), "uninstall", "--prefix", prefix, env=env)
        else:
            run(cli, "uninstall", env=env)
        assert not cli.exists() and not daemon.exists() and (home / ".metiq" / ".env").is_file()
    print(f"installer-e2e {os_name}-{architecture} HTTPS fixture passed")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="metiq-installer-e2e-") as scratch:
        main(Path(scratch).resolve())
