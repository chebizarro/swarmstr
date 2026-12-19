"""Embed the canonical schema, without a runtime source-tree dependency."""
import json
import pathlib
import sys

schema = json.loads(pathlib.Path(sys.argv[1]).read_text())
text = json.dumps(schema, separators=(",", ":"))
pathlib.Path(sys.argv[2]).write_text(
    ",\n".join(",".join(map(str, text[i:i+32].encode("ascii")))
               for i in range(0, len(text), 32)) + ",0\n"
)
