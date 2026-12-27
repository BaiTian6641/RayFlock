# SPDX-License-Identifier: GPL-3.0-or-later
"""Read back a live result and encode the frozen 36-byte RFVF v1 frame."""

import importlib.util
import struct
import sys

import bpy
import numpy as np

from adapters import compat
from runtime import common

HEADER = struct.Struct(">4sBBBBIQIIHHI")
TILE_HEADER = struct.Struct(">4sBBBBIQIIHHIHHHHHHBBBB")
CODECS = {"WEBP_SDR8": 1, "RGBA8_RAW": 2, "RGBA16F_ZSTD": 3, "PNG_SDR8": 4}
MAX_PAYLOAD = 64 * 1024 * 1024


def has_openimageio():
    return importlib.util.find_spec("OpenImageIO") is not None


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


def configure_tile_border(scene, tile):
    """Configure Blender's render border (with optional EEVEE overscan guard band).

    tile['x'], tile['y'] use top-left pixel coordinates; Blender's border_min_y
    is bottom-up. Returns (crop_x, crop_y, tile_w, tile_h) in top-down space.
    """
    r = scene.render
    W, H = tile["canvas_w"], tile["canvas_h"]
    x, y, w, h = tile["x"], tile["y"], tile["width"], tile["height"]
    ov = tile.get("overscan_px", 0)
    ox0 = max(0, x - ov)
    ox1 = min(W, x + w + ov)
    oy0 = max(0, y - ov)
    oy1 = min(H, y + h + ov)

    r.resolution_x = W
    r.resolution_y = H
    r.resolution_percentage = 100
    r.use_border = True
    r.use_crop_to_border = True
    r.border_min_x = ox0 / W
    r.border_max_x = ox1 / W
    r.border_min_y = (H - oy1) / H
    r.border_max_y = (H - oy0) / H
    # Disable per-tile compositor passes on EEVEE so full-frame effects (e.g. Glare) never create seams.
    if r.engine != "CYCLES":
        r.use_compositing = False
    return x - ox0, y - oy0, w, h


def _crop_pixels(pixels, crop_x, crop_y, target_w, target_h):
    """Crop overscan guard band cleanly from a top-down (H, W, C) array."""
    rh, rw = pixels.shape[:2]
    cx = min(max(0, crop_x), max(0, rw - target_w))
    cy = min(max(0, crop_y), max(0, rh - target_h))
    cropped = pixels[cy:cy + target_h, cx:cx + target_w]
    if cropped.shape[0] == target_h and cropped.shape[1] == target_w:
        return np.ascontiguousarray(cropped)
    # Handle ±1px border-fraction rounding by edge-padding cleanly.
    out = np.zeros((target_h, target_w, pixels.shape[2]), dtype=pixels.dtype)
    ch = min(target_h, cropped.shape[0])
    cw = min(target_w, cropped.shape[1])
    out[:ch, :cw] = cropped[:ch, :cw]
    if cw < target_w and cw > 0:
        out[:ch, cw:] = out[:ch, cw - 1:cw]
    if ch < target_h and ch > 0:
        out[ch:, :] = out[ch - 1:ch, :]
    return out


def _readback_tile(scene, codec, crop_box, folder):
    crop_x, crop_y, target_w, target_h = crop_box
    r = scene.render
    settings = r.image_settings
    image = bpy.data.images["Render Result"]

    # Fast path: zero overscan + encoded SDR output -> save_render directly.
    if crop_x == 0 and crop_y == 0 and codec in (1, 4):
        fmt = "WEBP" if codec == 1 else "PNG"
        compat.set_image_format(settings, fmt, 8, quality=82)
        settings.color_mode = "RGBA"
        path = folder / ("tile." + fmt.lower())
        image.save_render(str(path), scene=scene)
        # Verify exact dimensions when using OIIO (handles ±1px border rounding).
        try:
            import OpenImageIO as oiio
            inp = oiio.ImageInput.open(str(path))
            if inp:
                spec = inp.spec()
                exact = (spec.width == target_w and spec.height == target_h)
                if exact:
                    inp.close()
                    return path.read_bytes(), "save_render_tile"
                raw = inp.read_image(oiio.UINT8)
                inp.close()
                if raw is not None:
                    cropped = _crop_pixels(raw, 0, 0, target_w, target_h)
                    return _encode_oiio_u8(cropped, codec, folder), "oiio_tile_crop"
        except ImportError:
            return path.read_bytes(), "save_render_tile"

    import OpenImageIO as oiio

    if codec in (1, 4):
        compat.set_image_format(settings, "PNG", 8)
        settings.color_mode = "RGBA"
        path = folder / "tile_raw.png"
        image.save_render(str(path), scene=scene)
        inp = oiio.ImageInput.open(str(path))
        if not inp:
            raise OSError(oiio.geterror())
        try:
            pixels = inp.read_image(oiio.UINT8)
        finally:
            inp.close()
        if pixels is None:
            raise RuntimeError("failed to read rendered tile PNG")
        if pixels.shape[2] == 3:
            alpha = np.full(pixels.shape[:2] + (1,), 255, dtype=np.uint8)
            pixels = np.concatenate([pixels, alpha], axis=2)
        cropped = _crop_pixels(pixels, crop_x, crop_y, target_w, target_h)
        return _encode_oiio_u8(cropped, codec, folder), "oiio_tile_crop"

    # Linear float32 path for RGBA8_RAW (codec 2) and RGBA16F_ZSTD (codec 3)
    compat.set_image_format(settings, "OPEN_EXR", 16 if codec == 3 else 32, "NONE")
    settings.color_mode = "RGBA"
    path = folder / "tile_linear.exr"
    image.save_render(str(path), scene=scene)
    inp = oiio.ImageInput.open(str(path))
    if not inp:
        raise OSError(oiio.geterror())
    try:
        pixels = inp.read_image(oiio.FLOAT)
    finally:
        inp.close()
    if pixels is None:
        raise RuntimeError("failed to read rendered tile EXR")
    if pixels.shape[2] == 3:
        alpha = np.ones(pixels.shape[:2] + (1,), dtype=np.float32)
        pixels = np.concatenate([pixels, alpha], axis=2)
    cropped = _crop_pixels(pixels, crop_x, crop_y, target_w, target_h)
    if codec == 2:
        return np.rint(np.clip(cropped, 0.0, 1.0) * 255.0).astype(np.uint8).tobytes(), "oiio_tile_raw"
    return zstd(cropped.astype("<f2").tobytes()), "oiio_tile_exr"


def _encode_oiio_u8(pixels, codec, folder):
    import OpenImageIO as oiio

    h, w, ch = pixels.shape
    ext = "webp" if codec == 1 else "png"
    out_path = folder / f"tile_out.{ext}"
    spec = oiio.ImageSpec(w, h, ch, oiio.UINT8)
    if codec == 1:
        spec.attribute("Compression", "webp:82")
    out = oiio.ImageOutput.create(str(out_path))
    if not out:
        raise OSError(oiio.geterror())
    try:
        if not out.open(str(out_path), spec):
            raise OSError(out.geterror())
        if not out.write_image(pixels):
            raise OSError(out.geterror())
    finally:
        out.close()
    return out_path.read_bytes()


def progressive_chunks(target):
    """Split target samples into exponential streaming waves (e.g. 16 -> [1, 1, 2, 4, 8])."""
    target = max(1, int(target))
    if target <= 1:
        return [1]
    chunks = []
    done = 0
    while done < target:
        step = min(target - done, max(1, min(done, 32)))
        chunks.append(step)
        done += step
    return chunks


def read_linear_crop(scene, crop_box, folder):
    """Read the latest Render Result as top-down linear float32 RGBA, cropping overscan."""
    import OpenImageIO as oiio

    settings = scene.render.image_settings
    compat.set_image_format(settings, "OPEN_EXR", 32, "NONE")
    settings.color_mode = "RGBA"
    path = folder / "prog_chunk.exr"
    bpy.data.images["Render Result"].save_render(str(path), scene=scene)
    inp = oiio.ImageInput.open(str(path))
    if not inp:
        raise OSError(oiio.geterror())
    try:
        pixels = inp.read_image(oiio.FLOAT)
    finally:
        inp.close()
    if pixels is None:
        raise RuntimeError("failed to read progressive EXR chunk")
    if pixels.shape[2] == 3:
        alpha = np.ones(pixels.shape[:2] + (1,), dtype=np.float32)
        pixels = np.concatenate([pixels, alpha], axis=2)
    if crop_box is not None:
        crop_x, crop_y, target_w, target_h = crop_box
        return _crop_pixels(pixels, crop_x, crop_y, target_w, target_h)
    return np.ascontiguousarray(pixels)


def encode_linear_progressive(scene, avg_linear, codec, revision, samples_done, samples_target,
                              is_final, tile, folder, start):
    """Color-manage accumulated linear float32 pixels and pack as RFVT or RFVF."""
    h, w = avg_linear.shape[:2]
    if codec in (1, 4):
        fmt = "WEBP" if codec == 1 else "PNG"
        settings = scene.render.image_settings
        compat.set_image_format(settings, fmt, 8, quality=82)
        settings.color_mode = "RGBA"
        img = bpy.data.images.new("_RayFlockProgTmp", w, h, alpha=True, float_buffer=True)
        try:
            img.pixels.foreach_set(np.ascontiguousarray(avg_linear[::-1]).reshape(-1))
            out_path = folder / ("prog_out." + fmt.lower())
            img.save_render(str(out_path), scene=scene)
            payload = out_path.read_bytes()
        finally:
            bpy.data.images.remove(img)
    elif codec == 2:
        # Linear RGBA8 quantization, matching ordinary RFVF and RFVT paths.
        payload = np.rint(np.clip(avg_linear, 0.0, 1.0) * 255.0).astype(np.uint8).tobytes()
    else:
        payload = zstd(avg_linear.astype("<f2").tobytes())

    if not payload or len(payload) > MAX_PAYLOAD:
        raise ValueError("invalid progressive frame payload size")
    flags = (1 if is_final else 0) | 4  # optional final, RGBA
    if codec in (1, 4):
        flags |= 8  # display-referred
    elapsed = common.elapsed_ms(start)
    if tile is not None:
        header = TILE_HEADER.pack(
            b"RFVT", 1, codec, flags, 0,
            *revision, samples_done, samples_target,
            tile["width"], tile["height"], elapsed,
            tile["tile_id"], tile["total_tiles"],
            tile["x"], tile["y"],
            tile["canvas_w"], tile["canvas_h"],
            tile.get("worker_slot", 0), 0, 0, 0,
        )
    else:
        header = HEADER.pack(
            b"RFVF", 1, codec, flags, 0,
            *revision, samples_done, samples_target,
            w, h, elapsed,
        )
    return header + payload, "progressive_subset"


def encode_tile(scene, codec, revision, tile, crop_box, folder, start,
                *, samples_done=None, samples_target=None, is_final=True):
    """Encode a rendered tile as a 52-byte RFVT binary frame."""
    r = scene.render
    cycles = r.engine == "CYCLES"
    default_samples = scene.cycles.samples if cycles else scene.eevee.taa_render_samples
    sd = default_samples if samples_done is None else samples_done
    st = default_samples if samples_target is None else samples_target
    payload, source = _readback_tile(scene, codec, crop_box, folder)
    if not payload or len(payload) > MAX_PAYLOAD:
        raise ValueError("invalid RFVT payload size")
    flags = (1 if is_final else 0) | 4  # final, RGBA
    if cycles and scene.cycles.use_denoising:
        flags |= 2
    if codec in (1, 4):
        flags |= 8  # display-referred
    header = TILE_HEADER.pack(
        b"RFVT", 1, codec, flags, 0,
        *revision, sd, st,
        tile["width"], tile["height"], common.elapsed_ms(start),
        tile["tile_id"], tile["total_tiles"],
        tile["x"], tile["y"],
        tile["canvas_w"], tile["canvas_h"],
        tile.get("worker_slot", 0), 0, 0, 0,
    )
    return header + payload, source


def encode(scene, codec, revision, folder, start,
           *, samples_done=None, samples_target=None, is_final=True):
    r = scene.render
    cycles = r.engine == "CYCLES"
    default_samples = scene.cycles.samples if cycles else scene.eevee.taa_render_samples
    sd = default_samples if samples_done is None else samples_done
    st = default_samples if samples_target is None else samples_target
    payload, source = readback(scene, codec, folder)
    if not payload or len(payload) > MAX_PAYLOAD:
        raise ValueError("invalid RFVF payload size")
    flags = (1 if is_final else 0) | 4  # final, RGBA
    if cycles and scene.cycles.use_denoising:
        flags |= 2
    if codec in (1, 4):
        flags |= 8  # display-referred
    header = HEADER.pack(b"RFVF", 1, codec, flags, 0, *revision, sd, st,
                         r.resolution_x, r.resolution_y, common.elapsed_ms(start))
    return header + payload, source
