# SPDX-License-Identifier: GPL-3.0-or-later
"""Display RFVF frames with Blender's color management or a POST_VIEW quad."""

from array import array
from pathlib import Path
import struct
import tempfile

import bpy

from . import rfvf

_EXR = b"\x76\x2f\x31\x01"
_ZSTD = b"\x28\xb5\x2f\xfd"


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
    def __init__(self, area, mode):
        self.area = area
        self.mode = mode
        self.image = self.editor = self.previous = None
        self.handle = self.texture = self.shader = self.batch = None
        self.folder = None
        self.upload = None
        self.fallback = ""

    def open(self):
        if self.mode == "POST_VIEW_OVERLAY":
            try:
                self.handle = bpy.types.SpaceView3D.draw_handler_add(
                    self._draw, (), "WINDOW", "POST_VIEW")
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
        if self.handle is not None:
            bpy.types.SpaceView3D.draw_handler_remove(self.handle, "WINDOW")
            self.handle = None
            if bpy.context.screen and self.area in list(bpy.context.screen.areas):
                self.area.tag_redraw()
        self.shader = self.texture = self.batch = self.upload = None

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
