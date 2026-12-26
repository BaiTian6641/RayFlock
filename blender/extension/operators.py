# SPDX-License-Identifier: GPL-3.0-or-later
"""RayFlock commands. All IPC is pumped by a single, short-lived Blender timer."""

import sys
import tempfile
import time
from urllib.parse import urlsplit
import uuid

import bpy
from bpy.app.handlers import persistent

from . import preflight
from .diff_capture import Capture
from .ipc_client import CompanionClient
from .live_view import LiveView
from .properties import preferences
from .render_return import RenderTracker
from .rfvf import FrameFence


def _redraw():
    wm = getattr(bpy.context, "window_manager", None)
    if wm:
        for window in wm.windows:
            for area in window.screen.areas:
                if area.type in {"VIEW_3D", "PROPERTIES", "IMAGE_EDITOR", "TOPBAR"}:
                    area.tag_redraw()
        return
    screen = bpy.context.screen
    if screen:
        for area in screen.areas:
            if area.type in {"VIEW_3D", "PROPERTIES", "IMAGE_EDITOR", "TOPBAR"}:
                area.tag_redraw()


def _client(context):
    prefs = preferences(context)
    token_file = bpy.path.abspath(prefs.token_file) if prefs.token_file else ""
    return CompanionClient.from_file(prefs.endpoint.strip(), token_file)


def _upload(client, reports):
    notes = list(dict.fromkeys(note for report in reports for note in report.notes))
    scripts_dir = preferences(bpy.context).rayflock_scripts_dir
    with tempfile.TemporaryDirectory(prefix="rayflock-submit-") as folder:
        request = yield from preflight.prepare_upload(folder, notes, scripts_dir)
        return (yield from client.upload_manifest(request))


def _refresh(client, *, silent=False):
    health = yield from client.health()
    runtime.manager_url = health["manager_url"]
    cluster = yield from client.cluster_status()
    total = len(cluster.get("nodes") or [])
    ready = cluster["ready_workers"]
    runtime.connected = True
    runtime.ready_workers = ready
    runtime.total_workers = total
    runtime.fleet = f"{ready} of {total} ready · {cluster['total_vram_mb'] / 1024:.1f} GiB VRAM"
    if not silent and not runtime.tracker:
        runtime.message = "Connected to Companion"


def _submit(client, jobs, reports, is_set, fallback, *, watch=False, scene=None, open_window=True):
    uploaded = yield from _upload(client, reports)
    for job in jobs:
        job["manifest_hash"] = uploaded["manifest_hash"]
        job["spec"].update(manifest=uploaded["manifest"], cas_hashes=uploaded["cas_hashes"])
    if is_set:
        # No /render-sets route in Companion v1. Never invent a render_set_id
        # (a Manager foreign key). Preserve each scene's own engine and flags.
        request = preflight.render_set_request(jobs)
        group = uuid.uuid4().hex
        for job, variant in zip(jobs, request["variants"]):
            job["spec"]["tags"] = {"render_set": request["name"], "group": group,
                                   "variant": variant["name"]}
    for i, job in enumerate(jobs):
        runtime.message = f"Submitting {i+1} of {len(jobs)}"
        _redraw()
        try:
            result = yield from client.submit_job(job)
        except Exception as error:
            raise RuntimeError(f"{i} of {len(jobs)} submitted · {error}") from error
    if is_set:
        runtime.message = f"Submitted {len(jobs)} Render Set jobs"
        return
    job_id = result["job_id"]
    if not watch or scene is None:
        runtime.message = "Submitted " + job_id
        if fallback:
            runtime.message += " · full-frame fallback"
        return

    spec = jobs[0]["spec"]
    frame_start = int(spec["frame_start"])
    frame_end = int(spec["frame_end"])
    frame_step = max(1, int(spec.get("frame_step") or 1))
    total_frames = max(1, ((frame_end - frame_start) // frame_step) + 1)
    tracker = RenderTracker(
        client=client,
        scene=scene,
        job_id=job_id,
        mode=jobs[0]["mode"],
        output_format=spec["output_format"],
        frame_start=frame_start,
        total_frames=total_frames,
        total_samples=int(spec.get("samples") or 1),
        open_window=open_window,
        on_update=_redraw,
    )
    runtime.tracker = tracker
    try:
        saved = yield from tracker.run()
        if saved:
            runtime.last_output_path = saved
            runtime.last_output_dir = tracker.output_dir
        runtime.message = tracker.status_line
        if fallback:
            runtime.message += " · full-frame fallback"
    finally:
        runtime.tracker = None
        _redraw()


class LiveSession:
    def __init__(self, client, scene, area, prefs, *, force_overlay=False, force_follow=False, hijacked_shading=False):
        self.client = client
        self.scene = scene
        self.prefs = prefs
        mode = "POST_VIEW_OVERLAY" if force_overlay else prefs.live_mode
        self.follow = True if force_follow else bool(prefs.follow_viewport)
        self.hijacked_shading = hijacked_shading
        self.tiled_requested = bool(getattr(prefs, "tiled_live", True))
        self.is_tiled = False
        self.view = LiveView(area, mode, show_tile_overlay=bool(getattr(prefs, "show_tile_overlay", True)))
        self.capture = None
        self.session_id = ""
        self.status = "Preparing snapshot"
        self.stopping = False
        self.uploading = False
        self.tile_seq = 0
        self.refine_at = 0.0

    def close_local(self):
        if self.capture:
            self.capture.close()
            self.capture = None
        self.view.close()

    def _snapshot(self):
        # The coordinator accepts HOT/WARM in ApplyDiff. RESYNC requires
        # ResyncSnapshot, which Companion v1 does not expose. Upload first,
        # then release the old worker and re-open on the new manifest.
        if self.capture:
            self.capture.close()
        self.capture = Capture(self.scene, self.view.area, self.follow, self.view)
        self.capture.start()
        report = preflight.inspect_scene(self.scene, self.view.image)
        engine = preflight.engine(self.scene)
        self.uploading = True
        try:
            uploaded = yield from _upload(self.client, [report])
        finally:
            self.uploading = False
        if self.session_id:
            yield from self.client.stop_session(self.session_id)
            self.session_id = ""
        if self.stopping:
            return
        self.capture.sample(time.monotonic())
        projection = self.capture.projection
        req = {
            "name": self.scene.name, "engine": engine, "blender_version": preflight.version_string(),
            "manifest_hash": uploaded["manifest_hash"], "cas_hashes": uploaded["cas_hashes"],
            "resolution_x": projection["resolution_x"], "resolution_y": projection["resolution_y"],
        }
        if self.tiled_requested:
            req["tiled"] = True
            req["codec"] = "PNG_SDR8"
            cols = int(getattr(self.prefs, "tile_cols", 0))
            rows = int(getattr(self.prefs, "tile_rows", 0))
            if cols > 0:
                req["tile_cols"] = cols
            if rows > 0:
                req["tile_rows"] = rows
            if engine == "BLENDER_EEVEE":
                req["overscan_px"] = int(getattr(self.prefs, "eevee_tile_overscan", 32))
        session = yield from self.client.start_session(req)
        self.session_id = session["session_id"]
        self.is_tiled = bool(session.get("tile_grid"))
        self.capture.epoch = session.get("epoch") or 1
        self.capture.rev = session.get("latest_rev", 0)
        self.fence = FrameFence(self.capture.epoch, self.capture.rev)
        self.seq = 0
        self.tile_seq = 0
        self.refine_at = 0.0
        if self.is_tiled:
            grid = session["tile_grid"]
            self.view.workers = grid.get("workers") or []
            self.status = f"Tiled Live · {len(self.view.workers)} node(s)"
        else:
            self.status = "Waiting for first frame"
        _redraw()

    def run(self):
        if self.scene.camera is None:
            raise ValueError("Live View needs a scene camera for the remote projection")
        yield from self._snapshot()
        if not self.stopping:
            self.view.open()
        first = True
        next_poll = 0.0
        while not self.stopping:
            if (bpy.context.scene != self.scene or self.view.area not in list(bpy.context.screen.areas)
                    or self.view.area.type != "VIEW_3D"):
                break
            if self.hijacked_shading:
                if (not getattr(self.scene, "rayflock_use_cluster", True)
                        or not getattr(self.prefs, "hijack_rendered_shading", True)):
                    break
                shading = self.view.area.spaces.active.shading.type
                if shading in {"WIREFRAME", "MATERIAL"}:
                    break
                if shading == "RENDERED":
                    self.view.area.spaces.active.shading.type = "SOLID"
            self.view.show_tile_overlay = bool(getattr(self.prefs, "show_tile_overlay", True))
            self.view.check_overlay()
            now = time.monotonic()
            want_follow = True if self.hijacked_shading else bool(self.prefs.follow_viewport)
            if self.capture.follow != want_follow:
                self.follow = want_follow
                self.capture.force_resync()
            self.capture.sample(now)
            diff = self.capture.flush(self.session_id, now, immediate=first)
            was_first = first
            first = False
            if diff and diff["class"] == "RESYNC":
                self.status = "Resyncing snapshot"
                _redraw()
                yield from self._snapshot()
                first = True
                continue
            target_samples = max(1, int(getattr(self.prefs, "live_preview_samples", 16)))
            progressive = bool(getattr(self.prefs, "progressive_live", True))
            orbit_scale = max(0.25, min(1.0, float(getattr(self.prefs, "interactive_scale", 0.5))))
            full_w = int((self.capture.projection or {}).get("resolution_x") or 640)
            full_h = int((self.capture.projection or {}).get("resolution_y") or 360)

            if diff:
                if not was_first and (orbit_scale < 0.99 or target_samples > 1):
                    # Fast blurry low-res 1-sample pass during active viewport orbit/editing.
                    diff["resolution_x"] = max(64, int(round(full_w * orbit_scale)) & ~1)
                    diff["resolution_y"] = max(64, int(round(full_h * orbit_scale)) & ~1)
                    diff["samples"] = 1
                    diff["progressive"] = False
                    self.refine_at = now + 0.25
                else:
                    diff["resolution_x"] = full_w
                    diff["resolution_y"] = full_h
                    diff["samples"] = target_samples
                    diff["progressive"] = progressive
                    self.refine_at = 0.0
                self.fence.advance(diff["epoch"], diff["rev"])
                yield from self.client.push_diff(diff)
            elif self.refine_at and now >= self.refine_at:
                # Viewport settled: upgrade from blurry preview to full-res progressive 0->N streaming.
                self.refine_at = 0.0
                self.capture.rev += 1
                refine_diff = {
                    "session_id": self.session_id,
                    "epoch": self.capture.epoch,
                    "rev": self.capture.rev,
                    "class": "HOT",
                    "resolution_x": full_w,
                    "resolution_y": full_h,
                    "samples": target_samples,
                    "progressive": progressive,
                }
                self.fence.advance(refine_diff["epoch"], refine_diff["rev"])
                yield from self.client.push_diff(refine_diff)

            if now >= next_poll:
                next_poll = now + (0.045 if self.is_tiled else 0.06)
                try:
                    if self.is_tiled:
                        batch = yield from self.client.tiles(self.session_id, self.tile_seq)
                        if batch is not None:
                            new_seq = int(batch.get("latest_seq") or 0)
                            if new_seq > self.tile_seq:
                                self.tile_seq = new_seq
                            self.view.apply_tile_batch(batch)
                            done = int(batch.get("completed_tiles") or 0)
                            tot = int(batch.get("total_tiles") or 0)
                            n_workers = len(batch.get("workers") or self.view.workers)
                            rev = int(batch.get("rev") or self.capture.rev)
                            self.status = f"Rev {rev} · {done}/{tot} tiles · {n_workers} node(s)"
                            _redraw()
                    else:
                        frame = yield from self.client.frame(self.session_id, self.seq)
                        if frame is not None and frame.seq > self.seq:
                            self.seq = frame.seq
                            if self.fence.accept(frame):
                                self.view.display(frame)
                                self.status = (f"Revision {frame.rev} · {frame.samples_done}/"
                                               f"{frame.samples_target} samples · {frame.elapsed_ms} ms")
                                _redraw()
                except TimeoutError:
                    yield
                    continue
            yield


class Runtime:
    """Own the active request, render tracker, or live session, including teardown on file load."""

    def __init__(self):
        self.task = self.stream = self.live = self.tracker = self.auto_task = None
        self.connected = False
        self.ready_workers = self.total_workers = 0
        self.fleet = self.manager_url = self.message = self.error = ""
        self.last_output_path = self.last_output_dir = ""

    def schedule(self, task, message, live=None):
        self.error = ""
        self.message = message
        if live:
            self.live, self.stream = live, task
        else:
            self.task = task
        if not bpy.app.timers.is_registered(_tick):
            bpy.app.timers.register(_tick)
        _redraw()

    def finish_live(self):
        live = self.live
        self.stream.close()
        self.stream = self.live = None
        live.close_local()
        if live.session_id:
            self.schedule(live.client.stop_session(live.session_id), "Live View stopped")

    def reset(self):
        if bpy.app.timers.is_registered(_tick):
            bpy.app.timers.unregister(_tick)
        if self.auto_task:
            self.auto_task.close()
        if self.tracker:
            self.tracker.finish_wm_progress()
        if self.task:
            self.task.close()
        if self.live:
            self.stream.close()
            self.live.close_local()
            if self.live.session_id:
                # On file load/disable there is no next timer tick. Pump briefly
                # (<=150ms) so EINPROGRESS sockets actually flush the stop request.
                stop = self.live.client.stop_session(self.live.session_id)
                deadline = time.monotonic() + 0.15
                try:
                    while time.monotonic() < deadline:
                        next(stop)
                        time.sleep(0.005)
                except (StopIteration, OSError, TimeoutError):
                    pass
                finally:
                    stop.close()
        self.__init__()


runtime = Runtime()


def _auto_connect_tick():
    """Silently auto-connect and refresh Companion fleet status without blocking Blender."""
    try:
        prefs = preferences(bpy.context)
    except Exception:
        return 5.0
    if not getattr(prefs, "auto_connect", True):
        if runtime.auto_task:
            runtime.auto_task.close()
            runtime.auto_task = None
        return 5.0

    if runtime.auto_task is not None:
        try:
            next(runtime.auto_task)
            return 0.025
        except StopIteration:
            runtime.auto_task = None
            _redraw()
            return 5.0
        except Exception:
            runtime.auto_task = None
            runtime.connected = False
            runtime.ready_workers = 0
            runtime.total_workers = 0
            if runtime.fleet:
                runtime.fleet = ""
                _redraw()
            return 10.0

    if runtime.task or runtime.live:
        return 5.0
    try:
        client = _client(bpy.context)
    except Exception:
        runtime.connected = False
        return 10.0
    runtime.auto_task = _refresh(client, silent=True)
    return 0.025


def start_auto_connect(first_interval=0.4):
    if not bpy.app.timers.is_registered(_auto_connect_tick):
        bpy.app.timers.register(_auto_connect_tick, first_interval=first_interval, persistent=True)


def stop_auto_connect():
    if bpy.app.timers.is_registered(_auto_connect_tick):
        bpy.app.timers.unregister(_auto_connect_tick)
    if runtime.auto_task:
        runtime.auto_task.close()
        runtime.auto_task = None


def check_rendered_shading_takeover():
    """Intercept 3D Viewport Rendered shading mode and route it to RayFlock Tiled Live."""
    if runtime.live or runtime.task:
        return False
    scene = getattr(bpy.context, "scene", None)
    if scene is None or not getattr(scene, "rayflock_use_cluster", False):
        return False
    try:
        prefs = preferences(bpy.context)
    except Exception:
        return False
    if not getattr(prefs, "hijack_rendered_viewport", True):
        return False
    wm = getattr(bpy.context, "window_manager", None)
    if not wm:
        return False
    for window in wm.windows:
        for area in window.screen.areas:
            if area.type == "VIEW_3D" and area.spaces.active.shading.type == "RENDERED":
                try:
                    client = _client(bpy.context)
                except Exception as error:
                    runtime.error = f"RayFlock Companion offline: {error}"
                    return False
                # Flip local shading to SOLID immediately to avoid local GPU burn.
                area.spaces.active.shading.type = "SOLID"
                live = LiveSession(
                    client, scene, area, prefs,
                    force_overlay=True, force_follow=True, hijacked_shading=True,
                )
                runtime.schedule(live.run(), "", live)
                return True
    return False


def _shading_watch_tick():
    check_rendered_shading_takeover()
    return 0.1


def start_shading_watch():
    if not bpy.app.timers.is_registered(_shading_watch_tick):
        bpy.app.timers.register(_shading_watch_tick, first_interval=0.2, persistent=True)


def stop_shading_watch():
    if bpy.app.timers.is_registered(_shading_watch_tick):
        bpy.app.timers.unregister(_shading_watch_tick)


def _tick():
    if runtime.task:
        try:
            next(runtime.task)
        except StopIteration:
            runtime.task = None
            _redraw()
        except Exception as error:
            runtime.task = None
            runtime.error = str(error)
            runtime.message = ""
            _redraw()
    if runtime.live and runtime.live.stopping and runtime.live.uploading:
        # Closing the generator immediately cancels the socket and releases
        # the snapshot. Session creation must instead finish to get its ID.
        runtime.finish_live()
        _redraw()
    elif runtime.stream:
        try:
            next(runtime.stream)
        except StopIteration:
            runtime.finish_live()
            _redraw()
        except Exception as error:
            runtime.finish_live()
            runtime.error = str(error)
            _redraw()
    if runtime.task or runtime.stream:
        return 0.025
    return None


@persistent
def load_pre(*args):
    runtime.reset()


@persistent
def load_post(*args):
    if not bpy.app.background:
        start_auto_connect(first_interval=0.3)


class _Action:
    @classmethod
    def poll(cls, context):
        return not runtime.task and not runtime.live

    def execute(self, context):
        try:
            self.run(context, _client(context))
        except Exception as error:
            self.report({"ERROR"}, str(error))
            return {"CANCELLED"}
        return {"FINISHED"}


class RAYFLOCK_OT_connect(_Action, bpy.types.Operator):
    bl_idname = "rayflock.connect"
    bl_label = "Connect / Refresh Fleet"
    bl_description = "Check the local Companion and query worker readiness"

    def run(self, context, client):
        runtime.schedule(_refresh(client), "Connecting")


class RAYFLOCK_OT_preflight(bpy.types.Operator):
    bl_idname = "rayflock.preflight"
    bl_label = "Inspect Scene"

    def execute(self, context):
        report = preflight.inspect_scene(context.scene, runtime.live.view.image if runtime.live else None)
        count = sum(1 for _ in preflight.render_matrix(bpy.data.scenes))
        runtime.message = " · ".join([f"{count} Render Set variants", *report.notes])
        runtime.error = ""
        _redraw()
        return {"FINISHED"}


def _launch_submit(operator, context, client, mode, *, watch=False):
    is_set = mode == "RENDER_SET"
    targets = (preflight.render_matrix(bpy.data.scenes) if is_set else
               [(context.scene, context.scene.camera, None)])
    reports, jobs = {}, []
    prefs = preferences(context)
    for scene, camera, layer in targets:
        if scene.name not in reports:
            reports[scene.name] = preflight.inspect_scene(scene)
        job = preflight.job_request(scene, camera, layer, "STILL_SINGLE" if is_set else mode,
                                    prefs.fidelity_tier, reports[scene.name])
        jobs.append(job)
    if not jobs:
        raise ValueError("No cameras found for the Render Set")
    fallback = not is_set and jobs[0]["mode"] != mode
    if fallback:
        operator.report({"WARNING"}, "Sample splitting unavailable. Submitting one full frame")
    runtime.schedule(
        _submit(client, jobs, reports.values(), is_set, fallback,
                watch=watch and not is_set, scene=context.scene,
                open_window=getattr(prefs, "auto_open_render_view", True)),
        "Saving snapshot",
    )


class RAYFLOCK_OT_submit(_Action, bpy.types.Operator):
    bl_idname = "rayflock.submit"
    bl_label = "Submit Network Render"

    mode: bpy.props.EnumProperty(items=[
        ("STILL_SINGLE", "Still", "Render the current frame"),
        ("STILL_CLUSTER_CYCLES", "Cluster Cycles", "Split a Cycles still into sample ranges"),
        ("ANIMATION_POOL", "Animation", "Distribute the scene's animation range"),
        ("RENDER_SET", "Render Set", "Submit one still per scene, camera and view layer"),
    ])
    watch: bpy.props.BoolProperty(
        name="Track & Return Result",
        default=False,
        description="Poll render progress and automatically return outputs into Blender",
    )

    def run(self, context, client):
        _launch_submit(self, context, client, self.mode, watch=self.watch)


def _invoke_native_render(*, animation=False):
    if animation:
        return bpy.ops.render.render("INVOKE_DEFAULT", animation=True)
    return bpy.ops.render.render("INVOKE_DEFAULT", use_viewport=True)


class RAYFLOCK_OT_render_image(bpy.types.Operator):
    bl_idname = "rayflock.render_image"
    bl_label = "Render Image (RayFlock)"
    bl_description = "Render current frame via RayFlock cluster (or locally when cluster mode is off)"

    force_local: bpy.props.BoolProperty(default=False)
    force_cluster: bpy.props.BoolProperty(default=False)

    def execute(self, context):
        use_cluster = self.force_cluster or (
            not self.force_local and bool(getattr(context.scene, "rayflock_use_cluster", False))
        )
        if not use_cluster:
            return _invoke_native_render(animation=False)
        if runtime.task or runtime.live:
            self.report({"INFO"}, "A RayFlock render or Live session is already active")
            return {"CANCELLED"}
        try:
            client = _client(context)
            _launch_submit(self, context, client, "STILL_CLUSTER_CYCLES", watch=True)
        except Exception as error:
            self.report({"ERROR"}, f"RayFlock render failed: {error}")
            return {"CANCELLED"}
        return {"FINISHED"}


class RAYFLOCK_OT_render_animation(bpy.types.Operator):
    bl_idname = "rayflock.render_animation"
    bl_label = "Render Animation (RayFlock)"
    bl_description = "Render animation frame range across RayFlock cluster and stream frames back locally"

    force_local: bpy.props.BoolProperty(default=False)
    force_cluster: bpy.props.BoolProperty(default=False)

    def execute(self, context):
        use_cluster = self.force_cluster or (
            not self.force_local and bool(getattr(context.scene, "rayflock_use_cluster", False))
        )
        if not use_cluster:
            return _invoke_native_render(animation=True)
        if runtime.task or runtime.live:
            self.report({"INFO"}, "A RayFlock render or Live session is already active")
            return {"CANCELLED"}
        try:
            client = _client(context)
            _launch_submit(self, context, client, "ANIMATION_POOL", watch=True)
        except Exception as error:
            self.report({"ERROR"}, f"RayFlock animation render failed: {error}")
            return {"CANCELLED"}
        return {"FINISHED"}


class RAYFLOCK_OT_cancel_render(bpy.types.Operator):
    bl_idname = "rayflock.cancel_render"
    bl_label = "Cancel RayFlock Render"
    bl_description = "Cancel the currently running RayFlock cluster render job"

    @classmethod
    def poll(cls, context):
        return runtime.tracker is not None and not runtime.tracker.canceling

    def execute(self, context):
        runtime.tracker.canceling = True
        runtime.tracker.status_line = f"Canceling {runtime.tracker.job_id}..."
        _redraw()
        return {"FINISHED"}


class RAYFLOCK_OT_open_output(bpy.types.Operator):
    bl_idname = "rayflock.open_output"
    bl_label = "Open Output Folder"
    bl_description = "Open the local folder containing returned RayFlock render outputs"

    @classmethod
    def poll(cls, context):
        return bool(runtime.last_output_dir)

    def execute(self, context):
        return bpy.ops.wm.path_open(filepath=runtime.last_output_dir)


class RAYFLOCK_OT_start_live(_Action, bpy.types.Operator):
    bl_idname = "rayflock.start_live"
    bl_label = "Start RayFlock Live"

    def run(self, context, client):
        area = context.area
        if not area or area.type != "VIEW_3D":
            area = next((a for a in context.screen.areas if a.type == "VIEW_3D"), None)
        if not area:
            raise ValueError("Open a 3D Viewport for Live View")
        live = LiveSession(client, context.scene, area, preferences(context))
        runtime.schedule(live.run(), "", live)


class RAYFLOCK_OT_stop_live(bpy.types.Operator):
    bl_idname = "rayflock.stop_live"
    bl_label = "Stop RayFlock Live"

    @classmethod
    def poll(cls, context):
        return runtime.live is not None and not runtime.live.stopping

    def execute(self, context):
        runtime.live.stopping = True
        runtime.live.status = "Stopping"
        return {"FINISHED"}


class RAYFLOCK_OT_force_resync(bpy.types.Operator):
    bl_idname = "rayflock.force_resync"
    bl_label = "Force Resync"

    @classmethod
    def poll(cls, context):
        return bool(runtime.live and runtime.live.session_id and not runtime.live.stopping)

    def execute(self, context):
        runtime.live.capture.force_resync()
        return {"FINISHED"}


class RAYFLOCK_OT_toggle_tiles(bpy.types.Operator):
    bl_idname = "rayflock.toggle_tiles"
    bl_label = "Toggle Cinebench Tile Overlay"
    bl_description = "Show or hide color-coded worker tile brackets in the 3D Viewport"

    def execute(self, context):
        prefs = preferences(context)
        prefs.show_tile_overlay = not prefs.show_tile_overlay
        if runtime.live:
            runtime.live.view.show_tile_overlay = prefs.show_tile_overlay
        _redraw()
        return {"FINISHED"}


class RAYFLOCK_OT_monitor(bpy.types.Operator):
    bl_idname = "rayflock.monitor"
    bl_label = "Open Web Monitor"

    @classmethod
    def poll(cls, context):
        return bool(runtime.manager_url)

    def execute(self, context):
        url = urlsplit(runtime.manager_url)
        if url.scheme not in ("https", "http") or not url.hostname or url.username is not None:
            self.report({"ERROR"}, "Invalid Manager URL")
            return {"CANCELLED"}
        return bpy.ops.wm.url_open(url=runtime.manager_url)


CLASSES = (RAYFLOCK_OT_connect, RAYFLOCK_OT_preflight, RAYFLOCK_OT_submit,
           RAYFLOCK_OT_render_image, RAYFLOCK_OT_render_animation,
           RAYFLOCK_OT_cancel_render, RAYFLOCK_OT_open_output,
           RAYFLOCK_OT_start_live, RAYFLOCK_OT_stop_live,
           RAYFLOCK_OT_force_resync, RAYFLOCK_OT_toggle_tiles, RAYFLOCK_OT_monitor)
