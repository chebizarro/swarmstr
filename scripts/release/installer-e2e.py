"""Run the real bootstraps and updater against an isolated HTTPS release."""
import contextlib
import http.server
import json
import os
from pathlib import Path
import platform
import shutil
import stat
import ssl
import subprocess
import sys
import tarfile
import zipfile
import tempfile
import threading

from metadata import ROOT


def run(*args, env=None, stdin=None, fail=False, expected=None):
    result = subprocess.run(
        list(map(str, args)), cwd=ROOT, env=env, input=stdin,
        stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, timeout=900,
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


@contextlib.contextmanager
def running_service(env, home, cli, daemon):
    systemd_fixture = os.environ.get("METIQ_INSTALL_SYSTEMD_CONFIG")
    if not systemd_fixture:
        yield
        return
    if os.path.lexists(Path.home() / ".metiq/.env"):
        raise RuntimeError("refusing a shared systemd qualification with an operator environment file")
    actual_xdg = os.environ.get("XDG_CONFIG_HOME") or str(Path.home() / ".config")
    state = home / ".metiq"
    for name in ("bootstrap.json", "config.json"):
        with (state / name).open("xb") as f:
            f.write((Path(systemd_fixture) / name).read_bytes())
        (state / name).chmod(stat.S_IRUSR | stat.S_IWUSR)
    original = env["XDG_CONFIG_HOME"]
    env["XDG_CONFIG_HOME"] = actual_xdg
    # Do not take over an existing registration on a shared VM.
    installed = False
    try:
        state_output = run("systemctl", "--user", "show", "-p", "LoadState", "-p", "FragmentPath",
                           "-p", "DropInPaths", "metiqd.service", env=env)
        if set(state_output.splitlines()) != {"LoadState=not-found", "FragmentPath=", "DropInPaths="}:
            raise RuntimeError("user manager already has a metiqd unit; refusing to change it")
        unit = Path(actual_xdg) / "systemd/user/metiqd.service"
        if os.path.lexists(unit):
            raise RuntimeError("existing Metiq user descriptor; refusing to change it")
        run(cli, "daemon", "--service", "install", "--bin", daemon, env=env)
        installed = True
        run(cli, "daemon", "--service", "start", env=env, expected="running")
        yield
        result = run(cli, "daemon", "--service", "--json", "status", env=env)
        service = json.loads(result)["status"]
        assert service["state"] == "running"
        running = Path(f"/proc/{service['pid']}/exe").resolve(strict=True)
        assert running.samefile(daemon), f"service did not switch generation: {running}"
        print("Real systemd user service switched to the upgraded generation", flush=True)
    finally:
        if installed:
            run(cli, "daemon", "--service", "uninstall", env=env)
            assert not os.path.lexists(Path(actual_xdg) / "systemd/user/metiqd.service")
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
    for k in ("HOME", "USERPROFILE", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "TMPDIR"):
        env[k] = str(home)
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
    overlay.write_text(json.dumps({"Replace": {str(identity): str(pinned)}}))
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
        assert not prefix.exists() and not list(home.iterdir())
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
        with running_service(env, home, cli, daemon):
            run(cli, "update", "--tag", next_tag, "--base-url", f"{base}/{next_tag}", env=env)
            run(cli, "version", env=env, expected=next_tag)
            run(daemon, "--version", env=env, expected=next_tag)
        install(first, f"{base}/{first}", fail=True, expected="downgrade")
        (home / ".metiq" / "update.hold").write_text("true\n", newline="\n")
        run(cli, "update", "--tag", next_tag, "--base-url", f"{base}/{next_tag}", env=env, fail=True, expected="held")
        if win:
            run(cli, "uninstall", env=env, fail=True, expected="external copy")
            run(cli, "version", env=env, expected=next_tag)
            run(work / ("stage-" + next_tag) / ("metiq" + ext), "uninstall", "--prefix", prefix, env=env)
        else:
            run(cli, "uninstall", env=env)
        assert not cli.exists() and not daemon.exists() and (home / ".metiq" / ".env").is_file()
    print(f"installer-e2e {os_name}-{architecture} HTTPS fixture passed")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="metiq-installer-e2e-") as scratch:
        main(Path(scratch))
