import json
import os
import pathlib
import subprocess
import tempfile
import unittest

from metadata import ROOT


class NotaryInvocationTests(unittest.TestCase):
    def test_bundle_zipped_for_submit_then_stapled_in_place(self):
        with tempfile.TemporaryDirectory() as raw:
            directory = pathlib.Path(raw)
            app = directory / "Metiq.app"
            app.mkdir()
            (directory / "ditto").write_text(
                '#!/bin/bash\nset -euo pipefail\n'
                'test "$1 $2 $3" = "-c -k --keepParent"\n'
                'test "$4" = "$FIXTURE_APP"\n'
                'touch "$5"\n'
            )
            (directory / "xcrun").write_text(
                '#!/bin/bash\nset -euo pipefail\n'
                'case "$1" in\n'
                'notarytool)\n'
                '  test "$2" = submit; test -f "$3"; [[ "$3" == */app.zip ]]\n'
                '  test "$4 $5" = "--wait --key"; test "$(cat "$6")" = fixture-key\n'
                '  test "${*:7}" = "--key-id fixture-id --issuer fixture-issuer --output-format json"\n'
                '  printf "submit\\n" >> "$FIXTURE_LOG"\n'
                '  printf \'{"status":"Accepted"}\\n\';;\n'
                'stapler)\n'
                '  test "$3" = "$FIXTURE_APP"\n'
                '  printf "%s\\n" "$2" >> "$FIXTURE_LOG";;\n'
                '*) exit 2;;\n'
                'esac\n'
            )
            for tool in ("ditto", "xcrun"):
                (directory / tool).chmod(0o700)
            log = directory / "invocation"
            env = dict(os.environ, PATH=f"{directory}:{os.environ['PATH']}", FIXTURE_APP=str(app),
                       FIXTURE_LOG=str(log), METIQ_MAC_NOTARY_CREDENTIALS=json.dumps({
                           "api_key_pem": "fixture-key", "key_id": "fixture-id", "issuer_id": "fixture-issuer",
                       }))
            subprocess.run(["bash", ROOT / "scripts/release/hooks/macos-notarize.sh", app],
                           env=env, check=True)
            self.assertEqual(log.read_text().splitlines(), ["submit", "staple", "validate"])
