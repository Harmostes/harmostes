#!/usr/bin/env python3
"""rig-to-c4's LikeC4 grammar safety: no reserved word may survive as an
element identifier, and the emitted text must be hook-stable.

Carried from llm-wiki-core #43/#44 (commits 7cf3c71, 41cebd0): a component
named `shape` produced an element ident that IS a LikeC4 grammar word, the
parser failed AT the declaration — "Line 7: Expecting token of type '}'
but found 'shape'", cascading to "✗ Invalid (1 files, 28 errors)" where
the fixed generator yields `✓ Valid (1 files)`. And an artifact whose
bytes an instance's `trailing-whitespace`/`end-of-file-fixer` pre-commit
hooks rewrite on the first human commit means the arch workflow and a
reviewer never agree on the same rig.db's model.c4.

Run: python3 plugins/rig-emit/test_rig_to_c4.py  (stdlib only; exit ≠ 0 fails)
CI:  wired next to test_validator.py / test_brief.py (make test-rig-emit).
"""
import importlib.util
import json
import re
import subprocess
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).parent
sys.path.insert(0, str(HERE))

spec = importlib.util.spec_from_file_location("rig_to_c4", HERE / "rig-to-c4.py")
r2c = importlib.util.module_from_spec(spec)
spec.loader.exec_module(r2c)

DECL = re.compile(r"^\s*([A-Za-z_][\w]*)\s*=\s*\w+", re.M)

# Multi-line AND padded: a single-line fixture is vacuous here — truncate()
# strips the whole text, so only INTERIOR lines of a multi-line description
# can carry trailing spaces into the emitted model (the exact hole the
# upstream per-entry rstrip fix initially passed through).
PADDED_DOC = ("A shape seam:  \n"
              "  generic over a Shape, reads dimensions ONLY through a  \n"
              "  protocol.\n"
              "A form\x0cfeed stays on one physical line.")


def rig_dict() -> dict:
    return {
        "schema_version": "rig-1.0",
        "repository": {"name": "collide", "language": "zig", "build_system": "none"},
        "components": [
            {"id": "c-shape", "name": "shape", "type": "package_library",
             "programming_language": "zig",
             "depends_on_ids": [], "external_packages_ids": [], "evidence_ids": [],
             "source_files": ["src/shape.zig"]},
            {"id": "c-view", "name": "view", "type": "executable",
             "programming_language": "zig",
             "depends_on_ids": [], "external_packages_ids": [], "evidence_ids": [],
             "source_files": []},
            {"id": "c-summary", "name": "summary", "type": "executable",
             "programming_language": "zig",
             "depends_on_ids": [], "external_packages_ids": [], "evidence_ids": [],
             "source_files": []},
            {"id": "c-views", "name": "views", "type": "executable",
             "programming_language": "zig",
             "depends_on_ids": [], "external_packages_ids": [], "evidence_ids": [],
             "source_files": []},
            {"id": "c-metadata", "name": "metadata", "type": "executable",
             "programming_language": "zig",
             "depends_on_ids": [], "external_packages_ids": [], "evidence_ids": [],
             "source_files": []},
            {"id": "c-technology", "name": "technology", "type": "executable",
             "programming_language": "zig",
             "depends_on_ids": [], "external_packages_ids": [], "evidence_ids": [],
             "source_files": []},
        ],
        "external_packages": [], "entrypoints": [], "evidence": [],
        "test_definitions": [], "runners": [],
    }


def generate() -> str:
    return r2c.generate_c4(rig_dict(), None, {"src/shape.zig": (PADDED_DOC, [])})


def declared_idents(text: str) -> set[str]:
    return {m.group(1) for m in DECL.finditer(text)}


# Pinned snapshot of the element identifiers likec4 1.59.2 rejects. The generator
# test cannot invoke likec4 in every environment, so this list prevents the guard
# silently shrinking below the measured grammar; re-measure when likec4 moves.
MEASURED_RESERVED = frozenset({
    "and", "border", "color", "description", "dynamic", "exclude", "extend",
    "extends", "false", "from", "global", "head", "icon", "icons", "import",
    "include", "is", "it", "kind", "likec4lib", "line", "link", "metadata",
    "multiple", "not", "notation", "notes", "of", "opacity", "or", "padding",
    "predicate", "rank", "rgb", "rgba", "self", "shape", "size",
    "specification", "style", "summary", "super", "tag", "tail", "technology",
    "this", "title", "true", "variant", "view", "views", "where", "with",
})


def main() -> int:
    failures: list[str] = []

    # 1. The guard must cover the pinned measured grammar snapshot, and
    #    unique_ident must never return a reserved grammar word.
    reserved = getattr(r2c, "C4_RESERVED", frozenset())
    if not reserved:
        failures.append("C4_RESERVED is missing/empty — the guard cannot fire")
    missing = MEASURED_RESERVED - reserved
    if missing:
        failures.append(f"C4_RESERVED lost measured grammar words: {sorted(missing)}")
    for word in sorted(reserved):
        ident = r2c.unique_ident(word, set())
        if ident in r2c.C4_RESERVED:
            failures.append(f"unique_ident({word!r}) returned the reserved word {ident!r}")


    # 2. Reserved component names generate safe camelCase idents; no bare
    #    grammar word survives among the declared idents.
    text = generate()
    idents = declared_idents(text)
    for word in ("shape", "summary", "views", "metadata", "technology"):
        expected = f"{word}Element"
        if expected not in idents:
            failures.append(f"component {word!r} did not generate {expected!r}; idents={sorted(idents)}")
    collisions = {d for d in idents if d in MEASURED_RESERVED}
    if collisions:
        failures.append(f"reserved idents declared in model: {sorted(collisions)}")
    if "_" in "".join(d for d in idents if not d.startswith("_")):
        failures.append(f"declared ident carries an underscore (LikeC4: [a-zA-Z][a-zA-Z0-9]*): {sorted(idents)}")

    # 3. No generated line has trailing whitespace — with a guard that the
    #    padded description text really was emitted, else this proves
    #    nothing (a fixture with no doc produces no description lines).
    if "A shape seam:" not in text:
        failures.append("fixture produced no description text — padding check is vacuous")
    else:
        padded = [i for i, line in enumerate(text.split("\n"), 1) if line != line.rstrip()]
        if padded:
            failures.append(f"trailing whitespace on generated lines {padded[:8]}")
    # A form feed is not a physical newline: splitting on splitlines() would
    # turn the tail into C4 source (and rewrite the artifact).
    if "form\x0cfeed" not in text:
        failures.append("form-feed fixture was split or lost — newline handling used splitlines()")

    # 4. Exactly one final newline (`end-of-file-fixer` stability).
    if not text.endswith("\n"):
        failures.append("generated model does not end with a newline")
    if text.endswith("\n\n"):
        failures.append("generated model ends with more than one newline")

    # 5. The stdout entry point must emit the same single-final-newline text
    #    as -o (print(c4_text) would add a second newline).
    with tempfile.TemporaryDirectory(prefix="rig-to-c4-test-") as td:
        rig_file = Path(td) / "rig.json"
        rig_file.write_text(json.dumps(rig_dict()))
        proc = subprocess.run(
            [sys.executable, str(HERE / "rig-to-c4.py"), str(rig_file)],
            capture_output=True, text=True,
        )
        if proc.returncode != 0:
            failures.append(f"stdout entry point failed rc={proc.returncode}: {proc.stderr[:200]}")
        elif not proc.stdout.endswith("\n") or proc.stdout.endswith("\n\n"):
            failures.append("stdout entry point is not single-final-newline stable (print added a newline)")

    for f in failures:
        print(f"FAIL: {f}")
    if failures:
        return 1
    print(f"OK: {len(reserved)} reserved words guarded, "
          "reserved fixtures renamed, no padded lines, form feed preserved, "
          "stdout and file outputs single-final-newline stable")
    return 0


if __name__ == "__main__":
    sys.exit(main())
