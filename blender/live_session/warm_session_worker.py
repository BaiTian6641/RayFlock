# SPDX-License-Identifier: GPL-3.0-or-later
"""WarmSessionStartSpec plus codec, frame_path (or frame_fd), optional cas_root and snapshots.
stdin accepts Go's {"type":"diff","diff":SessionDiff}, apply_diff, cancel, resync, ping and shutdown.
stdout carries JSON events (stderr when stdout is reserved for length-prefixed RFVF).
"""

from collections import deque
from datetime import datetime, timezone
import json
import os
from pathlib import Path
from queue import Queue, Empty
import socket
import struct
import sys
import tempfile
import threading
import time

import bpy

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from adapters import compat
from live_session import frames, patches
from runtime import common


def read_commands(queue):
    # A separate file object avoids holding sys.stdin's buffered lock at shutdown.
    with os.fdopen(os.dup(0), "rb") as pipe:
        for line in pipe:
            try:
                command = json.loads(line)
                if not isinstance(command, dict):
                    raise ValueError("expected a JSON object")
            except (ValueError, RecursionError) as error:
                command = {"cmd": "invalid", "message": str(error)}
            queue.put(command)
            if command.get("cmd", command.get("type")) == "shutdown":
                return
    queue.put({"cmd": "shutdown"})


class _TCPFrameWriter:
    def __init__(self, addr):
        host, port_str = addr.rsplit(":", 1)
        self._sock = socket.create_connection((host, int(port_str)), timeout=15)

    def write(self, data):
        self._sock.sendall(data)

    def flush(self):
        pass

    def close(self):
        self._sock.close()

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc, tb):
        self.close()


def frame_stream(config):
    if config.get("frame_addr"):
        return _TCPFrameWriter(config["frame_addr"])
    if config.get("frame_mode") == "stdout":
        # Go reads a binary length starting at byte zero. Keep JSON and Blender
        # render logs off this descriptor, including during snapshot loading.
        stream = os.fdopen(os.dup(1), "wb")
        os.dup2(2, 1)
        return stream
    if "frame_fd" in config:
        return os.fdopen(os.dup(config["frame_fd"]), "wb")
    path = Path(config.get("frame_path") or config.get("frame_output_path") or
                Path(config["sandbox_dir"]) / "frames.rfvf")
    path.parent.mkdir(parents=True, exist_ok=True)
    return path.open("wb")


def load_snapshot(config):
    scene = common.load_scene(config)
    common.select_engine(scene, config)
    scene.render.use_persistent_data = True
    scene.render.use_border = False
    scene.render.resolution_percentage = 100
    # A session may override just one axis, leaving the other at snapshot size.
    for field in ("resolution_x", "resolution_y"):
        if field in config:
            setattr(scene.render, field, patches.integer(config[field], 4, 65535))
    if scene.render.engine == "CYCLES":
        compat.configure_cycles_sampling(scene, config.get("seed", scene.cycles.seed),
                                         config.get("samples", 2), False, 0, 0)
        scene.cycles.use_denoising = config.get("denoise", False)
    else:
        scene.eevee.taa_render_samples = config.get("samples", 2)
    frames.attach_viewer(scene)
    return scene


def revision(data, default_epoch):
    return (patches.integer(data.get("epoch", default_epoch), 0, 2**32-1),
            patches.integer(data["rev"], 0, 2**64-1))


class Session:
    def __init__(self, config):
        config = {**config.get("session", {}), **config}
        self.config = config
        self.session_id = config.get("session_id", "")
        self.root = Path(config.get("cas_root") or Path(config.get("sandbox_dir", ".")) / "cas").resolve()
        codec = config.get("codec", "WEBP_SDR8")
        self.codec = frames.CODECS.get(codec.upper()) if isinstance(codec, str) else codec
        if type(self.codec) is not int or self.codec not in frames.CODECS.values():
            raise ValueError("unsupported RFVF codec")
        self.latest = revision({"rev": config.get("latest_rev", 0)}, config.get("epoch", 1))
        self.seen_tiles = set()
        self.pending = None
        self.tile_queue = deque()
        self._stashed = deque()
        self.progressive = bool(config.get("progressive", False))
        self.closing = False
        self.scene = load_snapshot(config)
        self.check_resolution({})

    def check_resolution(self, diff):
        r = self.scene.render
        width = patches.integer(diff.get("resolution_x", r.resolution_x), 4, 65535)
        height = patches.integer(diff.get("resolution_y", r.resolution_y), 4, 65535)
        if self.codec == 2 and width * height * 4 > frames.MAX_PAYLOAD:
            raise ValueError("RGBA8_RAW frame exceeds the RFVF size limit")

    def event(self, kind, key=None, **data):
        epoch, rev = key or self.latest
        print(json.dumps({"type": kind, "session_id": self.session_id, "epoch": epoch, "rev": rev,
                          "timestamp": datetime.now(timezone.utc).isoformat(), **data}), flush=True)

    def resync(self, cmd):
        epoch = patches.integer(cmd["epoch"], 0, 2**32-1)
        if epoch <= self.latest[0]:
            self.event("dropped", (epoch, 0), reason="stale")
            return
        # Only the trusted local launcher can map manifest hashes to files.
        config = self.config.copy()
        if "manifest_hash" in cmd and cmd["manifest_hash"] != config.get("manifest_hash"):
            config["blend_path"] = config["snapshots"][cmd["manifest_hash"]]
            config["manifest_hash"] = cmd["manifest_hash"]
        self.event("resync_started", (epoch, 0))
        if not config.get("blend_path"):
            bpy.ops.wm.read_factory_settings(use_empty=False)
        self.scene = load_snapshot(config)
        self.config = config
        self.check_resolution({})
        self.latest = (epoch, 0)
        self.seen_tiles.clear()
        self.pending = None
        self.tile_queue.clear()
        self.event("resync_done")

    def command(self, cmd):
        action = cmd.get("cmd", cmd.get("type"))
        if action == "shutdown":
            self.closing = True
        elif action == "ping":
            self.event("pong")
        elif action == "resync":
            self.resync(cmd)
        elif action == "cancel":
            key = revision(cmd, self.latest[0]) if "rev" in cmd else self.latest
            if self.pending == key:
                self.pending = None
                self.tile_queue.clear()
            self.event("canceled", key)
        elif action in ("diff", "apply_diff"):
            diff = cmd.get("diff", {k: v for k, v in cmd.items() if k not in ("cmd", "type")})
            if not isinstance(diff, dict) or diff.get("session_id", self.session_id) != self.session_id:
                raise ValueError("invalid session diff")
            key = revision(diff, self.latest[0])
            raw_tile = diff.get("tile")
            tile_id = raw_tile.get("tile_id") if isinstance(raw_tile, dict) else None
            if key < self.latest or (key == self.latest and (tile_id is None or tile_id in self.seen_tiles)):
                self.event("dropped", key, reason="stale")
                return
            # Fold absolute values in order so coalescing a lens update with a
            # light update preserves both, while rendering the newest state once.
            self.check_resolution(diff)
            tile = patches.apply_diff(self.scene, diff, self.root)
            if "progressive" in diff and diff["progressive"] is not None:
                self.progressive = bool(diff["progressive"])
            if key > self.latest:
                if self.pending:
                    self.event("dropped", self.pending, reason="superseded")
                self.latest = key
                self.seen_tiles.clear()
                self.tile_queue.clear()
            self.pending = key
            if tile is not None:
                if not any(t["tile_id"] == tile["tile_id"] for t in self.tile_queue):
                    self.tile_queue.append(tile)
            else:
                self.tile_queue.clear()
        else:
            raise ValueError(cmd.get("message", "unknown command"))

    def _cmd_error_context(self, cmd):
        if not isinstance(cmd, dict):
            return None, {}
        diff = cmd.get("diff") if isinstance(cmd.get("diff"), dict) else cmd
        key = None
        try:
            if "rev" in diff:
                key = revision(diff, self.latest[0])
            elif "epoch" in diff:
                key = (patches.integer(diff["epoch"], 0, 2**32 - 1), 0)
        except Exception:
            key = None
        extra = {}
        raw_tile = diff.get("tile")
        if isinstance(raw_tile, dict) and isinstance(raw_tile.get("tile_id"), int):
            extra["tile_id"] = raw_tile["tile_id"]
        return key, extra

    def _check_preempt(self, queue, key):
        """Inspect queued commands without mutating scene state before finally restores chunk settings."""
        while True:
            try:
                cmd = queue.get_nowait()
            except Empty:
                return False
            action = cmd.get("cmd", cmd.get("type")) if isinstance(cmd, dict) else None
            if action == "ping":
                self.event("pong")
                continue
            if action == "shutdown":
                self.closing = True
                continue
            if action == "cancel":
                self._stashed.append(cmd)
                try:
                    ckey = revision(cmd, self.latest[0]) if "rev" in cmd else self.latest
                except Exception:
                    return True
                if ckey == key:
                    return True
                continue
            if action == "resync":
                self._stashed.append(cmd)
                try:
                    if patches.integer(cmd["epoch"], 0, 2**32 - 1) > key[0]:
                        return True
                except Exception:
                    return True
                continue
            if action in ("diff", "apply_diff"):
                self._stashed.append(cmd)
                diff = cmd.get("diff", {k: v for k, v in cmd.items() if k not in ("cmd", "type")})
                try:
                    dkey = revision(diff, self.latest[0])
                except Exception:
                    return True
                if dkey > key:
                    return True
                continue
            self._stashed.append(cmd)

    def drain(self, queue, block=False):
        while self._stashed or not self.closing:
            if self._stashed:
                cmd = self._stashed.popleft()
                block = False
            elif self.closing:
                return
            else:
                try:
                    cmd = queue.get(block=block)
                except Empty:
                    return
                block = False
            try:
                self.command(cmd)
            except (ValueError, KeyError, TypeError, IndexError, OSError, RuntimeError,
                    AttributeError, OverflowError) as error:
                err_key, extra = self._cmd_error_context(cmd)
                self.event("error", err_key, message=str(error), **extra)

    def _render_progressive_cycles(self, queue, stream, folder, key, tile, crop_box, start):
        scene = self.scene
        target = max(1, int(scene.cycles.samples))
        orig_adapt = scene.cycles.use_adaptive_sampling
        orig_denoise = scene.cycles.use_denoising
        scene.cycles.use_sample_subset = True
        scene.cycles.samples = target
        scene.cycles.use_adaptive_sampling = False
        scene.cycles.use_denoising = False
        accum = None
        done = 0
        try:
            for step in frames.progressive_chunks(target):
                if self._check_preempt(queue, key):
                    return False, "preempted", 0
                scene.cycles.sample_offset = done
                scene.cycles.sample_subset_length = step
                common.render(scene)
                if self._check_preempt(queue, key):
                    return False, "preempted", 0
                chunk = frames.read_linear_crop(scene, crop_box, folder)
                if accum is None:
                    accum = chunk * float(step)
                else:
                    accum += chunk * float(step)
                done += step
                is_final = done >= target
                frame, source = frames.encode_linear_progressive(
                    scene, accum / float(done), self.codec, key, done, target,
                    is_final, tile, folder, start,
                )
                if self._check_preempt(queue, key):
                    return False, "preempted", 0
                stream.write(struct.pack(">I", len(frame)) + frame)
                stream.flush()
            return True, source, len(frame)
        finally:
            scene.cycles.use_sample_subset = False
            scene.cycles.sample_offset = 0
            scene.cycles.sample_subset_length = 0
            scene.cycles.use_adaptive_sampling = orig_adapt
            scene.cycles.use_denoising = orig_denoise

    def _render_progressive_eevee(self, queue, stream, folder, key, tile, crop_box, start):
        scene = self.scene
        target = max(1, int(scene.eevee.taa_render_samples))
        steps = [min(2, target), target] if target > 4 else [target]
        last_source = ""
        last_bytes = 0
        try:
            for s_count in steps:
                if self._check_preempt(queue, key):
                    return False, "preempted", 0
                scene.eevee.taa_render_samples = s_count
                common.render(scene)
                if self._check_preempt(queue, key):
                    return False, "preempted", 0
                is_final = s_count >= target
                if tile is not None:
                    frame, last_source = frames.encode_tile(
                        scene, self.codec, key, tile, crop_box, folder, start,
                        samples_done=s_count, samples_target=target, is_final=is_final,
                    )
                else:
                    frame, last_source = frames.encode(
                        scene, self.codec, key, folder, start,
                        samples_done=s_count, samples_target=target, is_final=is_final,
                    )
                if self._check_preempt(queue, key):
                    return False, "preempted", 0
                stream.write(struct.pack(">I", len(frame)) + frame)
                stream.flush()
                last_bytes = len(frame)
            return True, last_source, last_bytes
        finally:
            scene.eevee.taa_render_samples = target

    def run(self, queue, stream, folder):
        render = self.scene.render
        self.event("ready", state="WARM", codec=self.codec,
                   codec_name=next(name for name, code in frames.CODECS.items() if code == self.codec),
                   resolution_x=render.resolution_x, resolution_y=render.resolution_y)
        while self.pending or self.tile_queue or not self.closing:
            self.drain(queue, block=self.pending is None and not self.tile_queue and not self._stashed)
            if not self.pending:
                continue
            key = self.pending
            tile = self.tile_queue.popleft() if self.tile_queue else None
            start = time.perf_counter()
            try:
                if tile is not None:
                    crop_box = frames.configure_tile_border(self.scene, tile)
                else:
                    self.scene.render.use_border = False
                    self.scene.render.use_crop_to_border = False
                    crop_box = None
                is_cycles = self.scene.render.engine == "CYCLES"
                target_spp = int(self.scene.cycles.samples if is_cycles else self.scene.eevee.taa_render_samples)
                if self.progressive and target_spp > 1 and is_cycles and bpy.app.version >= (4, 4, 0) and frames.has_openimageio():
                    ok, source, frame_bytes = self._render_progressive_cycles(queue, stream, folder, key, tile, crop_box, start)
                    if not ok:
                        if not self.tile_queue:
                            self.pending = None
                        continue
                elif self.progressive and target_spp > 4 and not is_cycles:
                    ok, source, frame_bytes = self._render_progressive_eevee(queue, stream, folder, key, tile, crop_box, start)
                    if not ok:
                        if not self.tile_queue:
                            self.pending = None
                        continue
                else:
                    common.render(self.scene)
                    self.drain(queue)
                    if self.pending != key:
                        continue
                    if tile is not None:
                        frame, source = frames.encode_tile(self.scene, self.codec, key, tile, crop_box, folder, start)
                    else:
                        frame, source = frames.encode(self.scene, self.codec, key, folder, start)
                    self.drain(queue)
                    if self.pending != key:
                        continue
                    stream.write(struct.pack(">I", len(frame)) + frame)
                    stream.flush()
                    frame_bytes = len(frame)
            except (ValueError, RuntimeError, OSError, ImportError) as error:
                extra = {"tile_id": tile["tile_id"]} if tile is not None else {}
                self.event("error", key, message=str(error), **extra)
                if not self.tile_queue:
                    self.pending = None
                continue
            if tile is not None:
                self.seen_tiles.add(tile["tile_id"])
            extra = {"tile_id": tile["tile_id"]} if tile is not None else {}
            self.event("ack_rev", key, readback=source, frame_bytes=frame_bytes, **extra)
            if not self.tile_queue:
                self.pending = None
        self.event("closed", state="CLOSED")


def main():
    config = common.read_spec()
    commands = Queue()
    shm = "/dev/shm" if sys.platform.startswith("linux") and os.access("/dev/shm", os.W_OK) else None
    with tempfile.TemporaryDirectory(dir=shm) as folder, frame_stream(config) as stream:
        session = Session(config)
        reader = threading.Thread(target=read_commands, args=(commands,), daemon=True)
        reader.start()
        session.run(commands, stream, Path(folder))
        reader.join(timeout=1)


if __name__ == "__main__":
    try:
        main()
    except Exception as error:
        print(json.dumps({"type": "error", "message": str(error)}), flush=True)
        sys.exit(1)
