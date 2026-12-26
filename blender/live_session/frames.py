# SPDX-License-Identifier: GPL-3.0-or-later
"""Read back a live result and encode the frozen 36-byte RFVF v1 frame."""

import struct
import sys

import bpy
import numpy as np

from adapters import compat
from runtime import common

HEADER = struct.Struct(">4sBBBBIQIIHHI")
CODECS = {"WEBP_SDR8": 1, "RGBA8_RAW": 2, "RGBA16F_ZSTD": 3, "PNG_SDR8": 4}
MAX_PAYLOAD = 64 * 1024 * 1024


def attach_viewer(scene):
    # The live snapshot is disposable. Preview the camera without evaluating
    # artist File Output nodes or baking display transforms into linear data.
    scene.render.use_compositing = True
    if hasattr(scene, "compositing_node_group"):
        if hasattr(scene, "compositor_effects"):
            scene.compositor_effects.clear()
        tree = bpy.data.node_groups.new("RayFlock Live", "CompositorNodeTree")
        scene.compositing_node_group = tree
        tree.interface.new_socket(name="Image", in_out="OUTPUT", socket_type="NodeSocketColor")
        output = tree.nodes.new("NodeGroupOutput")
    else:
        scene.use_nodes = True
        tree = scene.node_tree
        tree.nodes.clear()
        output = tree.nodes.new("CompositorNodeComposite")
    source = tree.nodes.new("CompositorNodeRLayers")
    viewer = tree.nodes.new("CompositorNodeViewer")
    for node in (output, viewer):
        tree.links.new(source.outputs["Image"], node.inputs["Image"])


def viewer_buffer(width, height):
    viewer = bpy.data.images.get("Viewer Node")
    if viewer and tuple(viewer.size) == (width, height):
        pixels = np.empty((height, width, 4), dtype=np.float32)
        viewer.pixels.foreach_get(pixels.reshape(-1))
        if pixels.any():
            return viewer, pixels[::-1]  # Blender image pixels start at the bottom.
    return None, None


def zstd(data):
    if sys.version_info >= (3, 14):
        from compression import zstd
        return zstd.compress(data, level=1)
    try:
        import zstandard  # bundled with Blender 5.3
    except ImportError:
        # Older Python builds can still emit a valid single-segment Zstandard
        # stream using uncompressed blocks (RFC 8878, sections 3.1.1 and 3.1.2).
        frame = bytearray(struct.pack("<IBI", 0xFD2FB528, 0xA0, len(data)))
        for start in range(0, len(data), 131072):
            block = data[start:start+131072]
            last = start + len(block) == len(data)
            frame.extend(((len(block) << 3) | last).to_bytes(3, "little"))
            frame.extend(block)
        return bytes(frame)
    return zstandard.ZstdCompressor(level=1).compress(data)


def readback(scene, codec, folder):
    r = scene.render
    viewer, pixels = viewer_buffer(r.resolution_x, r.resolution_y)
    image = viewer or bpy.data.images["Render Result"]
    settings = r.image_settings
    if codec in (1, 4):
        fmt = "WEBP" if codec == 1 else "PNG"
        compat.set_image_format(settings, fmt, 8, quality=82)
        settings.color_mode = "RGBA"
        path = folder / ("preview." + fmt.lower())
        image.save_render(str(path), scene=scene)
        return path.read_bytes(), "viewer" if viewer else "save_render"
    if pixels is None:
        import OpenImageIO as oiio

        compat.set_image_format(settings, "OPEN_EXR", 16, "NONE")
        settings.color_mode = "RGBA"
        path = folder / "linear.exr"
        image.save_render(str(path), scene=scene)
        # Avoid ImageBuf's filename cache when reusing this path across revisions.
        source = oiio.ImageInput.open(str(path))
        if not source:
            raise OSError(oiio.geterror())
        try:
            pixels = source.read_image(oiio.FLOAT)
        finally:
            source.close()
    if pixels is None or pixels.shape != (r.resolution_y, r.resolution_x, 4):
        raise RuntimeError("unexpected linear readback dimensions")
    if codec == 2:
        data = np.rint(np.clip(pixels, 0, 1) * 255).astype(np.uint8).tobytes()
    else:
        data = zstd(pixels.astype("<f2").tobytes())
    return data, "viewer" if viewer else "save_render"


def encode(scene, codec, revision, folder, start):
    r = scene.render
    cycles = r.engine == "CYCLES"
    samples = scene.cycles.samples if cycles else scene.eevee.taa_render_samples
    payload, source = readback(scene, codec, folder)
    if not payload or len(payload) > MAX_PAYLOAD:
        raise ValueError("invalid RFVF payload size")
    flags = 1 | 4  # final, RGBA
    if cycles and scene.cycles.use_denoising:
        flags |= 2
    if codec in (1, 4):
        flags |= 8  # display-referred
    header = HEADER.pack(b"RFVF", 1, codec, flags, 0, *revision, samples, samples,
                         r.resolution_x, r.resolution_y, common.elapsed_ms(start))
    return header + payload, source
