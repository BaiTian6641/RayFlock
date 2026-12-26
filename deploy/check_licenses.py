# SPDX-License-Identifier: Apache-2.0
"""Check source license headers and the Blender Python import boundary."""

import ast
import os
from pathlib import Path
import re
import sys

SKIP = {".git", ".worktrees", ".venv", "node_modules", "__pycache__", ".pytest_cache"}
SOURCE = {".py", ".go", ".ts", ".tsx", ".js", ".mjs", ".css", ".sh", ".ps1", ".service", ".sql", ".plist"}
HEADER = re.compile(r"^\s*(?://|#|--|/\*|\*|<!--)?\s*SPDX-License-Identifier:\s*([\w.+-]+)", re.M)


def imports_bpy(tree):
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            modules = (alias.name for alias in node.names)
        elif isinstance(node, ast.ImportFrom):
            modules = [node.module or ""]
        else:
            continue
        if any(name.split(".")[0] == "bpy" for name in modules):
            yield node.lineno


def check():
    for root, dirs, files in os.walk("."):
        dirs[:] = [d for d in dirs if d not in SKIP and Path(root, d) not in
                   (Path("dist"), Path("bin"), Path("web/dist"))]
        for name in files:
            path = Path(root, name)
            deployment = path.parts[0] in {".github", "deploy"} and path.suffix in {".yaml", ".yml"}
            if not deployment and path.suffix not in SOURCE and name not in {
                "Makefile", "Dockerfile.worker-nvidia", "blender_manifest.toml"
            }:
                continue
            source = path.read_text(encoding="utf-8-sig")
            blender = path.parts[0] == "blender"
            expected = "GPL-3.0-or-later" if blender else "Apache-2.0"
            header = HEADER.search("\n".join(source.splitlines()[:5]))
            if not header or header[1] != expected:
                yield f"{path} requires an SPDX-License-Identifier header for {expected}"
            if path.suffix == ".py":
                tree = ast.parse(source, filename=str(path))
                for line in imports_bpy(tree):
                    if not blender:
                        yield f"{path}:{line} imports bpy outside blender/"


if __name__ == "__main__":
    errors = list(check())
    if errors:
        sys.exit("\n".join(errors))
    print("SPDX headers and bpy import boundary verified")
