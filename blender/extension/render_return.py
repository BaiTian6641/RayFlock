# SPDX-License-Identifier: GPL-3.0-or-later
"""Track active RayFlock cluster renders, stream outputs to disk, and display them in Blender."""

from pathlib import Path
import tempfile
import time

import bpy

_EXT_MAP = {
    "PNG": ".png",
    "WEBP": ".webp",
    "OPEN_EXR": ".exr",
    "OPEN_EXR_MULTILAYER": ".exr",
}

_RENDER_IMAGE_NAME = "RayFlock Render"
_TERMINAL_STATES = {"COMPLETED", "FAILED", "CANCELED"}
_OUTPUT_KINDS = {"FINAL_OUTPUT", "FRAME_OUTPUT"}
_OWNED_RENDER_IMAGE = None


def _fallback_dir(job_id):
    safe_id = "".join(ch for ch in str(job_id) if ch.isalnum() or ch in ("-", "_")) or "render"
    pictures = Path.home() / "Pictures"
    base = pictures / "RayFlock" if pictures.is_dir() else Path(tempfile.gettempdir()) / "rayflock_renders"
    return (base / safe_id).resolve()


def resolve_output_path(scene, frame_num, output_format, job_id):
    """Resolve the absolute local output file path matching Blender's scene output settings."""
    ext = _EXT_MAP.get(output_format, ".png")
    raw_setting = (scene.render.filepath or "").strip()
    if raw_setting and not (raw_setting.startswith("//") and not bpy.data.filepath):
        try:
            candidate = Path(bpy.path.abspath(scene.render.frame_path(frame=int(frame_num)))).expanduser()
            if candidate.is_absolute() and ".." not in candidate.parts:
                if candidate.suffix.lower() not in {".png", ".webp", ".exr"}:
                    candidate = candidate.with_name(candidate.name + ext)
                return candidate
        except Exception:
            pass
    return _fallback_dir(job_id) / f"frame_{int(frame_num):04d}{ext}"


def open_image_editor():
    """Find or open an unpinned Image Editor so the user sees results like native F12."""
    if bpy.app.background:
        return None
    wm = getattr(bpy.context, "window_manager", None)
    if not wm:
        return None
    for window in wm.windows:
        for area in window.screen.areas:
            if (area.type == "IMAGE_EDITOR" and area.spaces.active.mode == "VIEW"
                    and not area.spaces.active.use_image_pin):
                return area
    try:
        bpy.ops.render.view_show("INVOKE_DEFAULT")
    except Exception:
        return None
    for window in wm.windows:
        for area in window.screen.areas:
            if area.type == "IMAGE_EDITOR":
                return area
    return None


def show_image_in_editor(image_path, open_window=True):
    """Load or reload the downloaded render file into Blender's color-managed Image Editor."""
    global _OWNED_RENDER_IMAGE
    path = Path(image_path)
    if not path.is_file():
        return None
    img = None
    if _OWNED_RENDER_IMAGE is not None:
        try:
            if _OWNED_RENDER_IMAGE.name in bpy.data.images and bpy.data.images[_OWNED_RENDER_IMAGE.name] == _OWNED_RENDER_IMAGE:
                img = _OWNED_RENDER_IMAGE
        except ReferenceError:
            _OWNED_RENDER_IMAGE = None
    if img is not None:
        try:
            img.filepath = str(path)
            img.reload()
        except Exception:
            try:
                bpy.data.images.remove(img)
            except Exception:
                pass
            img = None
    if img is None:
        img = bpy.data.images.load(str(path), check_existing=False)
        img.name = _RENDER_IMAGE_NAME
    if hasattr(img, "is_runtime_data"):
        img.is_runtime_data = True
    _OWNED_RENDER_IMAGE = img
    if path.suffix.lower() == ".exr":
        img.alpha_mode = "PREMUL"
    if not open_window or bpy.app.background:
        return img
    area = open_image_editor()
    if area is not None and area.type == "IMAGE_EDITOR":
        area.spaces.active.image = img
        area.tag_redraw()
    return img


class RenderTracker:
    """Non-blocking generator tracking job progress and returning finished frames into Blender."""

    def __init__(self, client, scene, job_id, mode, output_format, frame_start,
                 total_frames, total_samples, open_window=True, on_update=None):
        self.client = client
        self.scene = scene
        self.job_id = job_id
        self.mode = mode
        self.is_animation = mode == "ANIMATION_POOL"
        self.output_format = output_format
        self.frame_start = int(frame_start)
        self.total_frames = max(1, int(total_frames))
        self.total_samples = max(1, int(total_samples))
        self.open_window = open_window
        self.on_update = on_update

        self.state = "QUEUED"
        self.progress_pct = 0.0
        self.completed_frames = 0
        self.completed_samples = 0
        self.active_workers = []
        self.downloaded_ids = set()
        self.downloaded_frames = set()
        self.downloaded_count = 0
        self.latest_path = ""
        self.output_dir = ""
        self.status_line = f"Queued {job_id}"
        self.canceling = False
        self._wm_progress_open = False

    def _notify(self):
        if self.on_update:
            self.on_update()

    def _begin_wm_progress(self):
        wm = getattr(bpy.context, "window_manager", None)
        if wm and not bpy.app.background and not self._wm_progress_open:
            try:
                wm.progress_begin(0, 100)
                self._wm_progress_open = True
            except Exception:
                pass

    def _update_wm_progress(self, pct):
        wm = getattr(bpy.context, "window_manager", None)
        if wm and self._wm_progress_open:
            try:
                wm.progress_update(max(0, min(100, int(round(pct)))))
            except Exception:
                pass

    def finish_wm_progress(self):
        wm = getattr(bpy.context, "window_manager", None)
        if wm and self._wm_progress_open:
            self._wm_progress_open = False
            try:
                wm.progress_end()
            except Exception:
                pass

    def _format_status(self):
        workers = f" · {len(self.active_workers)} node(s)" if self.active_workers else ""
        if self.is_animation:
            return (f"RayFlock {self.state.title()}: {self.completed_frames}/{self.total_frames} "
                    f"frames ({self.progress_pct:.0f}%){workers}")
        return (f"RayFlock {self.state.title()}: {self.completed_samples}/{self.total_samples} "
                f"samples ({self.progress_pct:.0f}%){workers}")

    def _download_artifact(self, artifact_id, frame_num, *, aux_name=""):
        dest = resolve_output_path(self.scene, frame_num, self.output_format, self.job_id)
        if aux_name:
            safe = Path(aux_name).name
            dest = dest.parent / f"{dest.stem}_aux_{safe}"
        res = yield from self.client.download_artifact(self.job_id, dest, artifact_id)
        saved = res.get("dest_path") or str(dest)
        self.downloaded_ids.add(artifact_id)
        if not aux_name:
            self.downloaded_frames.add(int(frame_num))
            self.downloaded_count = len(self.downloaded_frames)
            self.latest_path = saved
            self.output_dir = str(Path(saved).parent)
            show_image_in_editor(saved, open_window=self.open_window)
        return saved

    def run(self):
        self._begin_wm_progress()
        if self.open_window:
            open_image_editor()
        self._notify()
        try:
            next_poll = 0.0
            while True:
                if self.canceling:
                    self.status_line = f"Canceling {self.job_id}..."
                    self._notify()
                    try:
                        yield from self.client.cancel_job(self.job_id)
                    except Exception as error:
                        self.canceling = False
                        self.status_line = f"Cancel failed: {error}"
                        self._notify()
                        next_poll = time.monotonic() + 0.55
                        yield
                        continue
                    self.state = "CANCELED"
                    self.status_line = f"Canceled {self.job_id}"
                    self._notify()
                    return self.latest_path

                now = time.monotonic()
                if now < next_poll:
                    yield
                    continue
                next_poll = now + 0.55

                detail = yield from self.client.job_detail(self.job_id)
                job = detail.get("job") or {}
                tasks = detail.get("tasks") or []
                artifacts = detail.get("artifacts") or []

                self.state = job.get("state") or self.state
                self.progress_pct = float(job.get("progress_pct") or 0.0)
                self.completed_frames = int(job.get("completed_frames") or 0)
                self.total_frames = max(1, int(job.get("total_frames") or self.total_frames))
                self.completed_samples = int(job.get("completed_samples") or 0)
                self.total_samples = max(1, int(job.get("total_samples") or self.total_samples))
                self.active_workers = sorted({
                    t.get("assigned_worker_id") for t in tasks
                    if t.get("assigned_worker_id") and t.get("state") in {"DISPATCHED", "RUNNING", "ASSIGNED"}
                })
                self.status_line = self._format_status()
                self._update_wm_progress(self.progress_pct)
                self._notify()

                # Identify authoritative primary outputs so compositor File Output artifacts never overwrite them.
                final_id = job.get("final_artifact_id") or ""
                primary_shas = {
                    t.get("output_blob_sha256") for t in tasks
                    if t.get("state") == "COMPLETED" and t.get("output_blob_sha256")
                }
                completed_primary_by_frame = {
                    int(t.get("frame_num")): (t.get("output_blob_sha256") or "")
                    for t in tasks
                    if t.get("state") == "COMPLETED" and t.get("frame_num") is not None
                }
                for art in artifacts:
                    kind = art.get("kind") or ""
                    art_id = art.get("artifact_id") or art.get("name") or ""
                    if kind not in _OUTPUT_KINDS or not art_id or art_id in self.downloaded_ids:
                        continue
                    frame_num = art.get("frame_num")
                    if frame_num is None:
                        frame_num = self.frame_start
                    fnum = int(frame_num)
                    if not self.is_animation:
                        if kind != "FINAL_OUTPUT":
                            continue
                        if final_id and art_id != final_id:
                            continue
                        if not final_id and primary_shas and art.get("blob_sha256") and art.get("blob_sha256") not in primary_shas:
                            continue
                        yield from self._download_artifact(art_id, fnum)
                    else:
                        if self.state != "COMPLETED" and fnum not in completed_primary_by_frame:
                            continue
                        sha = art.get("blob_sha256") or ""
                        expected_sha = completed_primary_by_frame.get(fnum, "")
                        if expected_sha and sha:
                            is_aux = sha != expected_sha
                        else:
                            is_aux = fnum in self.downloaded_frames
                        if not is_aux and fnum in self.downloaded_frames:
                            is_aux = True
                        yield from self._download_artifact(
                            art_id, fnum, aux_name=(art.get("name") or art_id) if is_aux else ""
                        )
                    self._notify()

                if self.state in _TERMINAL_STATES:
                    if self.state == "COMPLETED":
                        if not self.is_animation and (not final_id or final_id not in self.downloaded_ids):
                            yield from self._download_artifact(final_id or "final", self.frame_start)
                        self.progress_pct = 100.0
                        self._update_wm_progress(100.0)
                        if self.is_animation:
                            self.status_line = (f"Rendered {self.downloaded_count}/{self.total_frames} "
                                                f"frames · {self.output_dir}")
                        else:
                            self.status_line = f"Render complete · {Path(self.latest_path).name}"
                    elif self.state == "FAILED":
                        raise RuntimeError(f"Cluster render {self.job_id} failed")
                    else:
                        self.status_line = f"Render {self.state.lower()} ({self.job_id})"
                    self._notify()
                    return self.latest_path
                yield
        finally:
            self.finish_wm_progress()
