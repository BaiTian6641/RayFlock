# SPDX-License-Identifier: Apache-2.0
"""Build both GPL runtime archives from the same explicit source list."""

from pathlib import Path
import tarfile
import zipfile

ROOTS = ("adapters", "runtime", "live_session", "finalizer", "asset_tracer")
EXCLUDE = {"__pycache__", "tests", "m0", "golden", "security_fixtures", ".pytest_cache"}


def runtime_files():
    yield Path("blender/LICENSE")
    for name in ROOTS:
        root = Path("blender", name)
        scripts = sorted(path for path in root.rglob("*.py")
                         if not EXCLUDE.intersection(path.parts)
                         and not path.name.startswith("test_") and not path.is_symlink())
        if not scripts:
            raise SystemExit(f"No runtime scripts in {root}")
        yield from scripts


if __name__ == "__main__":
    out = Path("dist")
    out.mkdir(exist_ok=True)
    with tarfile.open(out / "rayflock_blender_runtime.tar.gz", "w:gz") as tar, \
            zipfile.ZipFile(out / "rayflock_blender_runtime.zip", "w", zipfile.ZIP_DEFLATED) as archive:
        for path in runtime_files():
            tar.add(path, arcname=path.as_posix(), recursive=False)
            archive.write(path, arcname=path.as_posix())
