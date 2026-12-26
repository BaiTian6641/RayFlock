# SPDX-License-Identifier: GPL-3.0-or-later
"""Display RFVF frames with Blender's color management or a POST_VIEW quad."""

from array import array
import base64
from pathlib import Path
import struct
import tempfile
import time

import bpy
import numpy as np

from . import rfvf

_EXR = b"\x76\x2f\x31\x01"
_ZSTD = b"\x28\xb5\x2f\xfd"
_FLASH_DURATION = 0.45


def _hex_rgba(color_hex, alpha=1.0):
    s = (color_hex or "#38bdf8").lstrip("#")
    if len(s) != 6:
        return (0.22, 0.74, 0.97, alpha)
    try:
        return (int(s[0:2], 16) / 255.0, int(s[2:4], 16) / 255.0, int(s[4:6], 16) / 255.0, alpha)
    except ValueError:
        return (0.22, 0.74, 0.97, alpha)


def _decode_tile_rgba(tile, folder):
    """Decode one completed tile payload into a bottom-up (h, w, 4) float32 numpy array."""
    w, h = int(tile["width"]), int(tile["height"])
    codec = int(tile["codec"])
    raw = base64.b64decode(tile["payload_base64"])
    if codec == rfvf.RGBA8:
        arr = np.frombuffer(raw, dtype=np.uint8).reshape((h, w, 4)).astype(np.float32) * (1.0 / 255.0)
        return arr[::-1]  # top-down -> bottom-up for Blender GPU textures
    if codec == rfvf.RGBA16F_ZSTD and not raw.startswith(_EXR):
        buf = _half_buffer(raw, w * h * 8)
        arr = np.frombuffer(buf, dtype="<f2").reshape((h, w, 4)).astype(np.float32)
        return arr[::-1]
    suffix = {rfvf.WEBP: ".webp", rfvf.PNG: ".png"}.get(codec, ".exr")
    path = Path(folder) / f"tile_{tile['tile_id']}{suffix}"
    path.write_bytes(raw)
    try:
        import OpenImageIO as oiio
        inp = oiio.ImageInput.open(str(path))
        if inp is not None:
            try:
                spec = inp.spec()
                if (spec.width, spec.height) != (w, h):
                    raise ValueError(f"Tile header {(w, h)} disagrees with encoded {(spec.width, spec.height)}")
            finally:
                inp.close()
    except ImportError:
        pass
    img = bpy.data.images.load(str(path), check_existing=False)
    try:
        iw, ih = img.size
        if (iw, ih) != (w, h):
            raise ValueError(f"Tile header {(w, h)} disagrees with decoded {(iw, ih)}")
        buf = np.empty(iw * ih * 4, dtype=np.float32)
        img.pixels.foreach_get(buf)
        return buf.reshape((ih, iw, 4))
    finally:
        bpy.data.images.remove(img)


def _half_buffer(data, size):
    if data.startswith(_ZSTD):
        # Older warm workers without a Zstd module emit single-segment stored
        # blocks. Decode those directly, without requiring a wheel.
        if data[4:5] == b"\xa0" and int.from_bytes(data[5:9], "little") == size:
            output = bytearray()
            offset = 9
            while offset + 3 <= len(data):
                header = int.from_bytes(data[offset:offset+3], "little")
                offset += 3
                count = header >> 3
                if header & 6 or count > 131072 or len(output) + count > size:
                    break
                output.extend(data[offset:offset+count])
                offset += count
                if header & 1:
                    if offset == len(data) and len(output) == size:
                        return output
                    break
        try:
            # Only use the codec shipped by Blender itself, never install wheels.
            import zstandard
        except ImportError:
            raise ValueError("This Blender build needs stored Zstd blocks or PNG/WebP") from None
        declared = zstandard.frame_content_size(data)
        if declared not in (-1, size):
            raise ValueError("Unexpected Zstd frame size")
        data = zstandard.ZstdDecompressor().decompress(data, max_output_size=size)
    if len(data) != size:
        raise ValueError("Invalid half-float frame length")
    return data


def _raw_pixels(frame):
    """RFVF raw buffers are top-down. Blender's Image.pixels starts at the bottom."""
    width, height = frame.width, frame.height
    data = frame.payload
    pixels = array("f")
    if frame.codec == rfvf.RGBA16F_ZSTD:
        data = _half_buffer(data, width * height * 8)
        row = struct.Struct(f"<{width * 4}e")
        for y in reversed(range(height)):
            pixels.extend(row.unpack_from(data, y * row.size))
    else:
        table = [i / 255 for i in range(256)]
        for y in reversed(range(height)):
            pixels.extend(map(table.__getitem__, data[y*width*4:(y+1)*width*4]))
    return pixels


class LiveView:
    def __init__(self, area, mode, show_tile_overlay=True):
        self.area = area
        self.mode = mode
        self.show_tile_overlay = show_tile_overlay
        self.image = self.editor = self.previous = None
        self.handle = self.tile_handle = self.texture = self.shader = self.batch = None
        self.color_shader = None
        self.folder = None
        self.upload = None
        self.fallback = ""
        # Multi-node tiled canvas + Cinebench overlay state.
        self.canvas_w = self.canvas_h = 0
        self.canvas_buf = None
        self.active_tiles = []
        self.recent_tiles = {}  # tile_id -> (expire_monotonic, tile_meta)
        self.workers = []
        self.completed_tiles = 0
        self.total_tiles = 0

    def open(self):
        if self.mode == "POST_VIEW_OVERLAY":
            try:
                self.handle = bpy.types.SpaceView3D.draw_handler_add(
                    self._draw, (), "WINDOW", "POST_VIEW")
                self.tile_handle = bpy.types.SpaceView3D.draw_handler_add(
                    self._draw_tiles, (), "WINDOW", "POST_PIXEL")
                return
            except Exception as error:
                self.fallback = str(error)
        if not bpy.app.background:
            self._dock()

    def _dock(self):
        self.mode = "IMAGE_EDITOR"
        screen = bpy.context.screen
        editor = next((a for a in screen.areas if a.type == "IMAGE_EDITOR"
                       and a.spaces.active.mode == "VIEW" and not a.spaces.active.use_image_pin), None)
        if editor is None:
            before = {a.as_pointer() for a in screen.areas}
            region = next(r for r in self.area.regions if r.type == "WINDOW")
            with bpy.context.temp_override(area=self.area, region=region):
                bpy.ops.screen.area_split(direction="VERTICAL", factor=0.62)
            editor = next((a for a in screen.areas if a.as_pointer() not in before), None)
            if not editor:
                raise RuntimeError("Open an unpinned Image Editor for RayFlock Live")
            editor.type = "IMAGE_EDITOR"
            editor.spaces.active.mode = "VIEW"
        self.editor = editor
        self.previous = editor.spaces.active.image

    def check_overlay(self):
        # Screen and handler changes must happen on the timer, outside draw().
        if self.fallback and self.handle is not None:
            self._remove_overlay()
            self._dock()
            if self.image:
                self.editor.spaces.active.image = self.image
                self.editor.tag_redraw()

    def _load_encoded(self, frame, suffix):
        # Use Blender's native decoding and color space selection. A single
        # private path stays valid even if Blender evicts the image buffer.
        if not self.folder:
            self.folder = tempfile.TemporaryDirectory(prefix="rayflock-view-")
        path = Path(self.folder.name) / ("preview" + suffix)
        path.write_bytes(frame.payload)
        if self.image and self.image.filepath == str(path):
            self.image.reload()
        else:
            self._remove_image()
            self.image = bpy.data.images.load(str(path), check_existing=False)
            self.image.name = "RayFlock Live"
        if tuple(self.image.size) != (frame.width, frame.height) or self.image.channels != 4:
            raise ValueError("RFVF header and image dimensions disagree")
        if suffix == ".exr":
            self.image.alpha_mode = "PREMUL"
        if self.handle is not None:
            pixels = array("f", [0]) * (frame.width * frame.height * 4)
            self.image.pixels.foreach_get(pixels)
            return pixels

    def _load_raw(self, frame):
        pixels = _raw_pixels(frame)
        size = frame.width, frame.height
        if self.image and self.image.source != "GENERATED":
            self._remove_image()
        if self.image is None:
            self.image = bpy.data.images.new("RayFlock Live", *size, alpha=True, float_buffer=True)
            self.image.alpha_mode = "PREMUL"
            self.image.use_view_as_render = True
        elif tuple(self.image.size) != size:
            self.image.scale(*size)
        self.image.pixels.foreach_set(pixels)
        self.image.update()
        return pixels

    def display(self, frame):
        if frame.width * frame.height > rfvf.MAX_PAYLOAD // 4:
            raise ValueError("Live frame exceeds the display pixel limit")
        suffix = {rfvf.WEBP: ".webp", rfvf.PNG: ".png"}.get(frame.codec)
        if frame.codec == rfvf.RGBA16F_ZSTD and frame.payload.startswith(_EXR):
            suffix = ".exr"
        pixels = self._load_encoded(frame, suffix) if suffix else self._load_raw(frame)
        if hasattr(self.image, "is_runtime_data"):
            self.image.is_runtime_data = True
        # A second AgX/ACES transform would distort already display-referred previews.
        self.image.use_view_as_render = not bool(frame.flags & rfvf.DISPLAY)
        if self.handle is not None:
            self.upload = ((frame.width, frame.height), pixels)
            self.area.tag_redraw()
        elif self.editor and self.editor.type == "IMAGE_EDITOR":
            if self.editor.spaces.active.image != self.image:
                self.editor.spaces.active.image = self.image
            self.editor.tag_redraw()

    def apply_tile_batch(self, batch):
        """Patch arriving RFVT tiles into the live canvas and update Cinebench overlay brackets."""
        cw = int(batch.get("canvas_w") or 0)
        ch = int(batch.get("canvas_h") or 0)
        self.workers = batch.get("workers") or self.workers
        self.active_tiles = batch.get("active_tiles") or []
        self.completed_tiles = int(batch.get("completed_tiles") or 0)
        self.total_tiles = int(batch.get("total_tiles") or 0)

        if cw >= 4 and ch >= 4 and (cw != self.canvas_w or ch != self.canvas_h or self.canvas_buf is None):
            if self.canvas_buf is not None and self.canvas_w > 0 and self.canvas_h > 0:
                # Preserve previous blurry orbit frame while sharp progressive tiles paint over it.
                ys = np.clip(np.linspace(0, self.canvas_h - 1, ch).astype(np.int32), 0, self.canvas_h - 1)
                xs = np.clip(np.linspace(0, self.canvas_w - 1, cw).astype(np.int32), 0, self.canvas_w - 1)
                self.canvas_buf = np.ascontiguousarray(self.canvas_buf[np.ix_(ys, xs)])
            else:
                self.canvas_buf = np.zeros((ch, cw, 4), dtype=np.float32)
            self.canvas_w, self.canvas_h = cw, ch

        tiles = batch.get("tiles") or []
        if tiles and self.canvas_buf is not None:
            if not self.folder:
                self.folder = tempfile.TemporaryDirectory(prefix="rayflock-tiles-")
            now = time.monotonic()
            H, W = self.canvas_h, self.canvas_w
            for tile in tiles:
                tx, ty = int(tile["x"]), int(tile["y"])
                tw, th = int(tile["width"]), int(tile["height"])
                if tx < 0 or ty < 0 or tx + tw > W or ty + th > H:
                    continue
                patch = _decode_tile_rgba(tile, self.folder.name)
                by0 = H - (ty + th)
                by1 = H - ty
                self.canvas_buf[by0:by1, tx:tx + tw, :] = patch
                flags = int(tile.get("flags") or 0)
                sd = int(tile.get("samples_done") or 0)
                st = int(tile.get("samples_target") or 0)
                if (flags & rfvf.FINAL) or (st > 0 and sd >= st):
                    self.recent_tiles[int(tile["tile_id"])] = (now + _FLASH_DURATION, {
                        "x": tx, "y": ty, "width": tw, "height": th,
                        "color_hex": tile.get("color_hex", "#38bdf8"),
                    })

            flat = np.ascontiguousarray(self.canvas_buf).reshape(-1)
            if self.image is None or self.image.source != "GENERATED":
                self._remove_image()
                self.image = bpy.data.images.new("RayFlock Live", W, H, alpha=True, float_buffer=True)
                self.image.alpha_mode = "STRAIGHT"
                if hasattr(self.image, "is_runtime_data"):
                    self.image.is_runtime_data = True
            elif tuple(self.image.size) != (W, H):
                self.image.scale(W, H)
            self.image.use_view_as_render = False
            if self.handle is not None:
                self.upload = ((W, H), flat)
            else:
                self.image.pixels.foreach_set(flat)
                self.image.update()
                if self.editor and self.editor.type == "IMAGE_EDITOR":
                    if self.editor.spaces.active.image != self.image:
                        self.editor.spaces.active.image = self.image
                    self.editor.tag_redraw()

        if self.area and bpy.context.screen and self.area in list(bpy.context.screen.areas):
            self.area.tag_redraw()

    def _draw_tiles(self):
        if not self.show_tile_overlay or self.fallback or bpy.context.area != self.area:
            return
        if self.canvas_w <= 0 or self.canvas_h <= 0:
            return
        now = time.monotonic()
        expired = [tid for tid, (ts, _) in self.recent_tiles.items() if ts <= now]
        for tid in expired:
            del self.recent_tiles[tid]
        if not self.active_tiles and not self.recent_tiles:
            return
        try:
            import blf
            import gpu
            from gpu_extras.batch import batch_for_shader

            region = bpy.context.region
            if not region or region.width <= 0 or region.height <= 0:
                return
            sx = region.width / float(self.canvas_w)
            sy = region.height / float(self.canvas_h)
            if self.color_shader is None:
                self.color_shader = gpu.shader.from_builtin("UNIFORM_COLOR")

            blend = gpu.state.blend_get()
            line_w = gpu.state.line_width_get()
            gpu.state.blend_set("ALPHA")
            try:
                # 1. Completed tile fade-out flash.
                for expire_ts, meta in self.recent_tiles.values():
                    alpha = max(0.0, min(1.0, (expire_ts - now) / _FLASH_DURATION)) * 0.65
                    x0 = meta["x"] * sx
                    x1 = (meta["x"] + meta["width"]) * sx
                    y1 = region.height - meta["y"] * sy
                    y0 = region.height - (meta["y"] + meta["height"]) * sy
                    pts = [(x0, y0), (x1, y0), (x1, y0), (x1, y1), (x1, y1), (x0, y1), (x0, y1), (x0, y0)]
                    gpu.state.line_width_set(1.5)
                    self.color_shader.bind()
                    self.color_shader.uniform_float("color", _hex_rgba(meta.get("color_hex"), alpha))
                    batch_for_shader(self.color_shader, "LINES", {"pos": pts}).draw(self.color_shader)

                # 2. Active tiles: Cinebench-style translucent tint + thin frame + bold L corner brackets + node badge.
                for t in self.active_tiles:
                    x0 = t["x"] * sx
                    x1 = (t["x"] + t["width"]) * sx
                    y1 = region.height - t["y"] * sy
                    y0 = region.height - (t["y"] + t["height"]) * sy
                    col_hex = t.get("color_hex", "#38bdf8")

                    # Subtle tint fill
                    self.color_shader.bind()
                    self.color_shader.uniform_float("color", _hex_rgba(col_hex, 0.09))
                    tris = [(x0, y0), (x1, y0), (x1, y1), (x0, y0), (x1, y1), (x0, y1)]
                    batch_for_shader(self.color_shader, "TRIS", {"pos": tris}).draw(self.color_shader)

                    # Thin full perimeter border
                    gpu.state.line_width_set(1.0)
                    self.color_shader.uniform_float("color", _hex_rgba(col_hex, 0.48))
                    border = [(x0, y0), (x1, y0), (x1, y0), (x1, y1), (x1, y1), (x0, y1), (x0, y1), (x0, y0)]
                    batch_for_shader(self.color_shader, "LINES", {"pos": border}).draw(self.color_shader)

                    # Bold Cinebench L-shaped corner brackets
                    arm = min(18.0, (x1 - x0) * 0.26, (y1 - y0) * 0.26)
                    brackets = [
                        (x0, y0), (x0 + arm, y0), (x0, y0), (x0, y0 + arm),
                        (x1, y0), (x1 - arm, y0), (x1, y0), (x1, y0 + arm),
                        (x0, y1), (x0 + arm, y1), (x0, y1), (x0, y1 - arm),
                        (x1, y1), (x1 - arm, y1), (x1, y1), (x1, y1 - arm),
                    ]
                    gpu.state.line_width_set(2.8)
                    self.color_shader.uniform_float("color", _hex_rgba(col_hex, 0.98))
                    batch_for_shader(self.color_shader, "LINES", {"pos": brackets}).draw(self.color_shader)

                    # Node label + progressive sample readout inside top-left corner
                    wid = t.get("worker_id") or ""
                    label = t.get("label") or next(
                        (w.get("label") for w in self.workers if w.get("worker_id") == wid and w.get("label")),
                        wid,
                    )
                    sd = int(t.get("samples_done") or 0)
                    st = int(t.get("samples_target") or 0)
                    badge = f"{label} · {sd}/{st}" if st > 1 else label
                    if badge and (x1 - x0) >= 68 and (y1 - y0) >= 26:
                        font_id = 0
                        blf.size(font_id, 11.0)
                        blf.position(font_id, x0 + 7.0, y1 - 17.0, 0)
                        blf.color(font_id, 0.0, 0.0, 0.0, 0.85)
                        blf.draw(font_id, badge)
                        blf.position(font_id, x0 + 6.0, y1 - 16.0, 0)
                        r, g, b, _ = _hex_rgba(col_hex, 1.0)
                        blf.color(font_id, r, g, b, 1.0)
                        blf.draw(font_id, badge)

                    # Thin progressive sample bar along bottom edge of active tile
                    if st > 1 and (x1 - x0) >= 32:
                        frac = max(0.0, min(1.0, sd / float(st)))
                        bar_x1 = x0 + 4.0 + (x1 - x0 - 8.0) * frac
                        gpu.state.line_width_set(2.5)
                        self.color_shader.bind()
                        self.color_shader.uniform_float("color", _hex_rgba(col_hex, 0.92))
                        batch_for_shader(self.color_shader, "LINES", {
                            "pos": [(x0 + 4.0, y0 + 4.0), (bar_x1, y0 + 4.0)]
                        }).draw(self.color_shader)

                # 3. Compact cluster node color legend (bottom-left of viewport while tiles active)
                if self.workers and self.active_tiles:
                    font_id = 0
                    blf.size(font_id, 11.0)
                    lx = 14.0
                    ly = 16.0
                    for w in self.workers:
                        col_hex = w.get("color_hex", "#38bdf8")
                        lbl = w.get("label") or w.get("worker_id") or ""
                        # Color swatch square
                        sq = [(lx, ly), (lx + 9, ly), (lx + 9, ly + 9), (lx, ly), (lx + 9, ly + 9), (lx, ly + 9)]
                        self.color_shader.bind()
                        self.color_shader.uniform_float("color", _hex_rgba(col_hex, 0.95))
                        batch_for_shader(self.color_shader, "TRIS", {"pos": sq}).draw(self.color_shader)
                        blf.position(font_id, lx + 14.0, ly + 1.0, 0)
                        blf.color(font_id, 0.94, 0.96, 1.0, 0.92)
                        blf.draw(font_id, lbl)
                        tw_px, _ = blf.dimensions(font_id, lbl)
                        lx += tw_px + 28.0
            finally:
                gpu.state.line_width_set(line_w)
                gpu.state.blend_set(blend)
        except Exception:
            pass

    def _draw(self):
        if self.fallback or bpy.context.area != self.area or not self.image:
            return
        try:
            import gpu
            from gpu_extras.batch import batch_for_shader
            from mathutils import Matrix

            if self.shader is None:
                self.shader = gpu.shader.from_builtin("IMAGE")
                self.batch = batch_for_shader(self.shader, "TRI_STRIP", {
                    "pos": [(-1, -1, 0), (1, -1, 0), (-1, 1, 0), (1, 1, 0)],
                    "texCoord": [(0, 0), (1, 0), (0, 1), (1, 1)],
                })
            if self.upload:
                size, pixels = self.upload
                buffer = gpu.types.Buffer("FLOAT", len(pixels), pixels)
                self.texture = gpu.types.GPUTexture(size, format="RGBA16F", data=buffer)
                self.upload = None
            depth = gpu.state.depth_test_get()
            mask = gpu.state.depth_mask_get()
            blend = gpu.state.blend_get()
            try:
                gpu.state.depth_test_set("NONE")
                gpu.state.depth_mask_set(False)
                gpu.state.blend_set("ALPHA_PREMULT" if self.image.alpha_mode == "PREMUL" else "ALPHA")
                with gpu.matrix.push_pop(), gpu.matrix.push_pop_projection():
                    gpu.matrix.load_identity()
                    gpu.matrix.load_projection_matrix(Matrix.Identity(4))
                    self.shader.bind()
                    self.shader.uniform_sampler("image", self.texture)
                    self.batch.draw(self.shader)
            finally:
                gpu.state.blend_set(blend)
                gpu.state.depth_mask_set(mask)
                gpu.state.depth_test_set(depth)
        except Exception as error:
            self.fallback = str(error) or "GPU overlay unavailable"

    def _remove_overlay(self):
        if self.tile_handle is not None:
            bpy.types.SpaceView3D.draw_handler_remove(self.tile_handle, "WINDOW")
            self.tile_handle = None
        if self.handle is not None:
            bpy.types.SpaceView3D.draw_handler_remove(self.handle, "WINDOW")
            self.handle = None
            if bpy.context.screen and self.area in list(bpy.context.screen.areas):
                self.area.tag_redraw()
        self.shader = self.color_shader = self.texture = self.batch = self.upload = None

    def _remove_image(self):
        if self.image:
            bpy.data.images.remove(self.image)
            self.image = None

    def close(self):
        self._remove_overlay()
        if (bpy.context.screen and self.editor in list(bpy.context.screen.areas)
                and self.editor.type == "IMAGE_EDITOR"):
            space = self.editor.spaces.active
            if space.image == self.image:
                try:
                    space.image = self.previous
                except ReferenceError:
                    space.image = None
        self._remove_image()
        if self.folder:
            self.folder.cleanup()
            self.folder = None
