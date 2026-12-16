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
import re
import sys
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
              "  protocol.")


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
        ],
        "external_packages": [], "entrypoints": [], "evidence": [],
        "test_definitions": [], "runners": [],
    }


def generate() -> str:
    return r2c.generate_c4(rig_dict(), None, {"src/shape.zig": (PADDED_DOC, [])})


def declared_idents(text: str) -> set[str]:
    return {m.group(1) for m in DECL.finditer(text)}


def main() -> int:
    failures: list[str] = []

    # 1. unique_ident must never return a reserved grammar word.
    reserved = getattr(r2c, "C4_RESERVED", frozenset())
    if not reserved:
        failures.append("C4_RESERVED is missing/empty — the guard cannot fire")
    for word in sorted(reserved):
        ident = r2c.unique_ident(word, set())
        if ident in r2c.C4_RESERVED:
            failures.append(f"unique_ident({word!r}) returned the reserved word {ident!r}")


    # 2. A component named `shape` generates `shapeElement`; the bare
    #    grammar word is gone from the declared idents.
    text = generate()
    idents = declared_idents(text)
    if "shapeElement" not in idents:
        failures.append(f"component 'shape' did not generate 'shapeElement'; idents={sorted(idents)}")
    collisions = {d for d in idents if d in reserved}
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
        padded = [i for i, line in enumerate(text.splitlines(), 1) if line != line.rstrip()]
        if padded:
            failures.append(f"trailing whitespace on generated lines {padded[:8]}")

    # 4. Exactly one final newline (`end-of-file-fixer` stability).
    if not text.endswith("\n"):
        failures.append("generated model does not end with a newline")
    if text.endswith("\n\n"):
        failures.append("generated model ends with more than one newline")

    for f in failures:
        print(f"FAIL: {f}")
    if failures:
        return 1
    print(f"OK: {len(reserved)} reserved words guarded, "
          "shapeElement emitted, no padded lines, exactly one final newline")
    return 0


if __name__ == "__main__":
    sys.exit(main())
