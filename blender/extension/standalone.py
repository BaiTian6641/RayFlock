# SPDX-License-Identifier: GPL-3.0-or-later
"""Standalone snapshots for packed data and simple project-relative assets."""

from array import array
import json
import os
from pathlib import Path
import sys

import bpy


_MAIN = "rayflock_snapshot.blend"


def dirty_images():
    return [im for im in bpy.data.images if im.source != "VIEWER" and im.is_dirty
            and not getattr(im, "is_runtime_data", False)]


def _save(path):
    result = bpy.ops.wm.save_as_mainfile(filepath=str(path), copy=True,
                                         relative_remap=False, compress=False)
    if "FINISHED" not in result or not path.is_file():
        raise RuntimeError("Could not export a RayFlock snapshot")


def _extract(image, path):
    # Saving the original can clear is_dirty, replace packed data or use a lossy
    # source format. Copy just the pixels and their interpretation to a new ID.
    if not image.has_data or not all(image.size) or image.source not in {"FILE", "GENERATED"}:
        raise ValueError(f"Cannot safely extract this modified image · {image.name}")
    pixels = array("f", [0]) * len(image.pixels)
    image.pixels.foreach_get(pixels)
    copy = bpy.data.images.new("RayFlock Export", *image.size, alpha=True, float_buffer=image.is_float)
    try:
        copy.colorspace_settings.name = image.colorspace_settings.name
        copy.alpha_mode = image.alpha_mode
        copy.pixels.foreach_set(pixels)
        if image.is_float:
            # Image.save can encode generated float pixels as sRGB even in an
            # EXR. Use a disposable scene for lossless scene-linear output.
            scene = bpy.data.scenes.new("RayFlock EXR")
            try:
                settings = scene.render.image_settings
                settings.file_format = "OPEN_EXR"
                settings.color_mode = "RGBA"
                settings.color_depth = "32"
                settings.exr_codec = "ZIP"
                copy.save_render(str(path), scene=scene)
            finally:
                bpy.data.scenes.remove(scene)
        else:
            copy.filepath_raw = str(path)
            copy.file_format = "PNG"
            copy.save()
    finally:
        bpy.data.images.remove(copy)
    if not path.is_file() or not path.stat().st_size:
        raise RuntimeError(f"Failed to save modified image · {image.name}")


def _rewrite(folder):
    """Run only in the disposable Blender child, never in the artist's session."""
    dirty = json.loads((folder / "dirty.json").read_text(encoding="utf-8"))
    result = bpy.ops.wm.open_mainfile(filepath=str(folder / "source.blend"), use_scripts=False, load_ui=False)
    if "FINISHED" not in result:
        raise RuntimeError("Could not open the disposable RayFlock snapshot")
    for name, virtual in dirty.items():
        image = bpy.data.images.get(name)
        if image is None:  # Blender omits zero-user images when saving.
            continue
        colorspace, alpha = image.colorspace_settings.name, image.alpha_mode
        if image.packed_file or image.packed_files:
            image.unpack(method="REMOVE")
        image.source = "FILE"
        image.filepath = "//" + virtual
        image.colorspace_settings.name = colorspace
        image.alpha_mode = alpha
    _save(folder / _MAIN)
    # Enumerate after rewriting so an obsolete dirty source path can disappear
    # without hiding any other datablock still referencing that same path.
    paths = bpy.utils.blend_paths(packed=False)
    (folder / "paths.json").write_text(json.dumps(paths), encoding="utf-8")


def _snapshot(folder, dirty, run_child):
    if not dirty:
        _save(folder / _MAIN)
        return bpy.utils.blend_paths(packed=False)
    _save(folder / "source.blend")
    (folder / "dirty.json").write_text(json.dumps(dirty), encoding="utf-8")
    command = [bpy.app.binary_path, "--background", "--factory-startup", "--disable-autoexec",
               "--python-exit-code", "1", "--python", str(Path(__file__).resolve()), "--", str(folder)]
    yield from run_child(command, {k: v for k, v in os.environ.items() if not k.startswith("PYTHON")})
    return json.loads((folder / "paths.json").read_text(encoding="utf-8"))


def upload_request(folder, notes, version, run_child):
    # blend_paths cannot prove transitive library, sequence or cache closure.
    for lib in bpy.data.libraries:
        if lib.is_missing or not Path(bpy.path.abspath(lib.filepath, library=lib.library)).is_file():
            raise ValueError(f"Resolve missing linked library · {lib.filepath}")
    for image in bpy.data.images:
        if (image.source == "FILE" and not image.is_dirty and not image.packed_file
                and not getattr(image, "is_runtime_data", False) and not image.filepath):
            raise ValueError(f"Resolve missing image path · {image.name}")
    bundled = bpy.utils.system_resource("DATAFILES")
    ocio = os.environ.get("OCIO")
    custom_ocio = ocio and Path(ocio).resolve() != (Path(bundled) / "colormanagement/config.ocio").resolve()
    if (bpy.data.libraries or bpy.data.cache_files or custom_ocio
            or any(im.source in {"TILED", "SEQUENCE"} for im in bpy.data.images)
            or any(clip.source == "SEQUENCE" for clip in bpy.data.movieclips)
            or any(volume.is_sequence for volume in bpy.data.volumes)):
        raise ValueError("Configure RayFlock Scripts to trace libraries, sequences, caches or custom OCIO")

    files = {_MAIN: {"virtual_path": _MAIN, "local_path": str(folder / _MAIN), "category": "blend"}}
    dirty = {}
    for index, image in enumerate(dirty_images()):
        virtual = f"cas/dirty/{index}" + (".exr" if image.is_float else ".png")
        path = folder / virtual
        path.parent.mkdir(parents=True, exist_ok=True)
        _extract(image, path)
        dirty[image.name] = virtual
        files[virtual] = {"virtual_path": virtual, "local_path": str(path), "category": "image"}

    project = Path(bpy.data.filepath).resolve().parent if bpy.data.filepath else None
    runtime = {im.filepath for im in bpy.data.images if getattr(im, "is_runtime_data", False)}
    staged = {"//" + virtual for virtual in dirty.values()}
    if staged.intersection(bpy.utils.blend_paths(packed=False)):
        raise ValueError("Project asset collides with a modified image path")
    paths = yield from _snapshot(folder, dirty, run_child)
    for path in sorted(set(paths)):
        if not path or path in runtime or path in staged:
            continue
        if bundled and Path(path).is_relative_to(bundled) and Path(path).is_file():
            continue
        if not path.startswith("//"):
            raise ValueError(f"Pack the asset or make it project-relative · {path}")
        local = Path(bpy.path.abspath(path, start=str(project))).resolve() if project else None
        if not local or not local.is_relative_to(project) or not local.is_file():
            raise ValueError(f"Pack or resolve the external asset · {path}")
        virtual = path[2:].replace("\\", "/")
        if virtual == _MAIN or ".." in virtual.split("/"):
            raise ValueError(f"Unsafe snapshot path · {path}")
        files[virtual] = {"virtual_path": virtual, "local_path": str(local), "category": ""}
    return {"main_blend_path": _MAIN, "blender_version": version,
            "files": list(files.values()), "preflight_notes": notes}


if __name__ == "__main__":
    _rewrite(Path(sys.argv[sys.argv.index("--") + 1]))
