# SPDX-License-Identifier: GPL-3.0-or-later
"""A single-threaded local HTTP peer, advanced between Blender timer ticks."""

import base64
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler
import json
from pathlib import Path
import select
import socket
import struct
import tempfile
import time
from unittest.mock import patch

from extension import ipc_client

TOKEN = "rf_ipc_test"
PAYLOAD = bytes([255, 0, 0, 255, 0, 255, 0, 255] * 2)
DIGEST = "1" * 64


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def reply(self, code, data=None, seq=None):
        self.send_response(code)
        if seq is not None:
            self.send_header("Content-Type", "application/octet-stream")
            self.send_header("X-RayFlock-Frame-Seq", str(seq))
            self.send_header("Content-Length", str(len(data)))
        elif data is not None:
            data = json.dumps(data).encode()
            self.send_header("Transfer-Encoding", "chunked")
            data = b"%x\r\n" % len(data) + data + b"\r\n0\r\n\r\n"
        self.send_header("Connection", "close")
        self.end_headers()
        if data:
            self.wfile.write(data)

    def handle_request(self):
        if self.headers.get("Authorization") != "Bearer " + TOKEN:
            return self.reply(401, {"code": "UNAUTHORIZED", "message": "Invalid token"})
        assert self.path.startswith("/ipc/v1/")
        path = self.path[len("/ipc/v1"):]
        length = int(self.headers.get("Content-Length", 0))
        body = json.loads(self.rfile.read(length)) if length else None
        self.server.log.append((self.command, path, body))
        key = self.command + " " + path
        if key == "GET /health":
            return self.reply(200, {"status": "ok", "manager_url": "https://manager:8443"})
        if key == "GET /cluster/status":
            return self.reply(200, {"nodes": [{}], "ready_workers": 1, "total_vram_mb": 24576})
        if key == "POST /cas/upload-manifest":
            assert Path(body["files"][0]["local_path"]).is_file()
            return self.reply(200, {"manifest": {"main_blend_path": body["main_blend_path"]},
                                    "manifest_hash": DIGEST, "cas_hashes": [DIGEST]})
        if key == "POST /jobs/submit":
            assert body["manifest_hash"] == DIGEST
            self.server.job_mode = body.get("mode", "STILL_CLUSTER_CYCLES")
            self.server.job_polls = 0
            self.server.job_canceled = False
            return self.reply(201, {"job_id": "j1"})
        if key == "GET /jobs/j1":
            self.server.job_polls += 1
            mode = getattr(self.server, "job_mode", "STILL_CLUSTER_CYCLES")
            if getattr(self.server, "job_canceled", False):
                return self.reply(200, {"job": {"job_id": "j1", "state": "CANCELED"}, "tasks": [], "artifacts": []})
            if mode == "ANIMATION_POOL":
                if self.server.job_polls == 1:
                    return self.reply(200, {
                        "job": {"job_id": "j1", "state": "RUNNING", "progress_pct": 50.0,
                                "completed_frames": 1, "total_frames": 2,
                                "completed_samples": 16, "total_samples": 32},
                        "tasks": [{"assigned_worker_id": "wrk-ryzen-395", "state": "RUNNING"}],
                        "artifacts": [{"artifact_id": "art-f1", "kind": "FRAME_OUTPUT",
                                       "name": "frame-1.png", "frame_num": 1}],
                    })
                return self.reply(200, {
                    "job": {"job_id": "j1", "state": "COMPLETED", "progress_pct": 100.0,
                            "completed_frames": 2, "total_frames": 2,
                            "completed_samples": 32, "total_samples": 32,
                            "final_artifact_id": "art-f2"},
                    "tasks": [],
                    "artifacts": [
                        {"artifact_id": "art-f1", "kind": "FRAME_OUTPUT", "name": "frame-1.png", "frame_num": 1},
                        {"artifact_id": "art-f2", "kind": "FRAME_OUTPUT", "name": "frame-2.png", "frame_num": 2},
                    ],
                })
            if self.server.job_polls == 1:
                return self.reply(200, {
                    "job": {"job_id": "j1", "state": "RUNNING", "progress_pct": 50.0,
                            "completed_frames": 0, "total_frames": 1,
                            "completed_samples": 64, "total_samples": 128},
                    "tasks": [{"assigned_worker_id": "wrk-blackwell-sff", "state": "RUNNING"}],
                    "artifacts": [],
                })
            return self.reply(200, {
                "job": {"job_id": "j1", "state": "COMPLETED", "progress_pct": 100.0,
                        "completed_frames": 1, "total_frames": 1,
                        "completed_samples": 128, "total_samples": 128,
                        "final_artifact_id": "art-final"},
                "tasks": [],
                "artifacts": [{"artifact_id": "art-final", "kind": "FINAL_OUTPUT",
                               "name": "frame-1.png", "frame_num": 1}],
            })
        if key == "POST /jobs/j1/cancel":
            self.server.job_canceled = True
            return self.reply(200, {"job_id": "j1", "state": "CANCELED"})
        if key == "POST /jobs/j1/download":
            dest = Path(body["dest_path"])
            dest.parent.mkdir(parents=True, exist_ok=True)
            data = getattr(self.server, "sample_png_bytes", b"\x89PNG\r\n\x1a\n")
            dest.write_bytes(data)
            return self.reply(200, {"ok": True, "job_id": "j1", "artifact_name": body.get("artifact_name", "final"),
                                    "dest_path": str(dest), "content_type": "image/png", "bytes": len(data)})
        if key == "GET /jobs?limit=3":
            return self.reply(200, [{"job_id": "j1"}])
        if key == "POST /sessions/start":
            self.server.rev = 0
            self.server.tile_seq = 0
            resp = {"session_id": "s1", "epoch": 2, "latest_rev": 0}
            if getattr(self.server, "enable_tiled_sessions", False) and body.get("tiled"):
                resp["worker_ids"] = ["wrk-blackwell-sff", "wrk-ryzen-395"]
                resp["tile_grid"] = {
                    "cols": 2, "rows": 1, "overscan_px": body.get("overscan_px", 0),
                    "workers": [
                        {"worker_id": "wrk-blackwell-sff", "label": "RTX PRO 4000", "color_hex": "#22c55e", "slot": 0},
                        {"worker_id": "wrk-ryzen-395", "label": "Ryzen 395", "color_hex": "#f59e0b", "slot": 1},
                    ],
                }
            return self.reply(201, resp)
        if key.startswith("GET /sessions/s1/tiles?since_seq="):
            if self.server.rev == 0:
                return self.reply(200, {
                    "session_id": "s1", "session_state": "WARM", "epoch": 2, "rev": 0,
                    "canvas_w": 8, "canvas_h": 4, "total_tiles": 2, "completed_tiles": 0,
                    "latest_seq": 0, "workers": [], "active_tiles": [], "tiles": [],
                })
            since = int(path.split("since_seq=")[1])
            tile_rgba_0 = bytes([255, 0, 0, 255] * 16)
            tile_rgba_1 = bytes([0, 255, 0, 255] * 16)
            all_tiles = [
                {"seq": 1, "tile_id": 0, "total_tiles": 2, "x": 0, "y": 0, "width": 4, "height": 4,
                 "canvas_w": 8, "canvas_h": 4, "worker_id": "wrk-blackwell-sff", "color_hex": "#22c55e",
                 "codec": 2, "flags": 5, "samples_done": 4, "samples_target": 4, "elapsed_ms": 12,
                 "payload_base64": base64.b64encode(tile_rgba_0).decode()},
                {"seq": 2, "tile_id": 1, "total_tiles": 2, "x": 4, "y": 0, "width": 4, "height": 4,
                 "canvas_w": 8, "canvas_h": 4, "worker_id": "wrk-ryzen-395", "color_hex": "#f59e0b",
                 "codec": 2, "flags": 5, "samples_done": 4, "samples_target": 4, "elapsed_ms": 15,
                 "payload_base64": base64.b64encode(tile_rgba_1).decode()},
            ]
            new_tiles = [t for t in all_tiles if t["seq"] > since]
            return self.reply(200, {
                "session_id": "s1", "session_state": "RENDERING", "epoch": 2, "rev": self.server.rev,
                "canvas_w": 8, "canvas_h": 4, "total_tiles": 2, "completed_tiles": 2, "latest_seq": 2,
                "workers": [
                    {"worker_id": "wrk-blackwell-sff", "label": "RTX PRO 4000", "color_hex": "#22c55e", "slot": 0},
                    {"worker_id": "wrk-ryzen-395", "label": "Ryzen 395", "color_hex": "#f59e0b", "slot": 1},
                ],
                "active_tiles": [{"tile_id": 1, "x": 4, "y": 0, "width": 4, "height": 4,
                                  "worker_id": "wrk-ryzen-395", "label": "Ryzen 395", "color_hex": "#f59e0b"}],
                "tiles": new_tiles,
            })
        if key == "POST /sessions/s1/diff":
            assert body["class"] in {"HOT", "WARM"}
            assert body["epoch"] == 2 and body["rev"] > self.server.rev
            self.server.rev = body["rev"]
            return self.reply(202, {"queued": True, "epoch": 2, "rev": self.server.rev})
        if key.startswith("GET /sessions/s1/frame?since_seq="):
            rev = self.server.rev
            if not rev or f"since_seq={rev}&" in path:
                return self.reply(204)
            fields = (1, 2, 5, 0, 2, rev, 8, 8, 2, 2, 333)
            if path.endswith("&format=raw"):
                assert self.headers["Accept"] == "application/octet-stream"
                return self.reply(200, struct.pack(">4sBBBBIQIIHHI", b"RFVF", *fields) + PAYLOAD, rev)
            names = ("Version Codec Flags Reserved Epoch Rev SamplesDone SamplesTarget Width "
                     "Height ElapsedMS").split()
            result = {"session_id": "s1", "frame_seq": rev, "header": dict(zip(names, fields)),
                      "payload_size": len(PAYLOAD), "payload_file_path": str(self.server.slot),
                      "session_state": "WARM", "dropped_stale": 0}
            self.server.slot.write_bytes(PAYLOAD)
            if "include_payload=false" not in path:
                result["payload_base64"] = base64.b64encode(PAYLOAD).decode()
            return self.reply(200, result)
        if key in {"POST /sessions/s1/stop", "DELETE /sessions/s1"}:
            return self.reply(200, {"stopped": True})
        return self.reply(404, {"message": key})

    do_GET = do_DELETE = do_POST = handle_request


class Peer:
    def __init__(self):
        self.log = []
        self.rev = 0
        self.client = self.server = self.listener = None

    def pump(self):
        if self.listener and not self.server and select.select([self.listener], [], [], 0)[0]:
            self.server, _ = self.listener.accept()
        if self.server and select.select([self.server], [], [], 0)[0]:
            with self.server:
                self.server.settimeout(0.2)
                Handler(self.server, self.address, self)
            self.server = None

    def run(self, operation):
        while True:
            try:
                next(operation)
            except StopIteration as result:
                return result.value
            self.pump()
            time.sleep(0.001)

    def pair(self, family, kind):
        # Connected sockets exercise the real HTTP bytes, nonblocking send,
        # receive, chunked decoding and EOF even when bind(2) is sandboxed.
        assert family == self.family and kind == socket.SOCK_STREAM
        client, self.server = socket.socketpair()
        expected = self.address

        class Connected(socket.socket):
            def connect_ex(self, address):
                assert address == expected
                return 0

        return Connected(fileno=client.detach(), family=socket.AF_UNIX)

    @contextmanager
    def serve(self, unix, paired=False):
        with tempfile.TemporaryDirectory() as folder:
            self.slot = Path(folder) / "session_s1_latest.rgba8"
            self.family = socket.AF_UNIX if unix else socket.AF_INET
            self.address = str(Path(folder) / "ipc") if unix else ("127.0.0.1", 4567 if paired else 0)
            try:
                if not paired:
                    self.listener = socket.socket(self.family, socket.SOCK_STREAM)
                    self.listener.bind(self.address)
                    self.listener.listen()
                    self.address = self.listener.getsockname()
                info = {"token": TOKEN, "transport": "unix" if unix else "tcp"}
                if unix:
                    info["socket_path"] = self.address
                    self.endpoint = "http+unix://" + self.address
                else:
                    info["address"] = "%s:%s" % self.address
                    self.endpoint = "http://" + info["address"]
                self.discovery = Path(folder) / "discovery.json"
                self.discovery.write_text(json.dumps(info))
                if paired:
                    with patch.object(ipc_client, "socket", wraps=socket) as module:
                        module.socket = self.pair
                        module.AF_INET, module.AF_UNIX = socket.AF_INET, socket.AF_UNIX
                        module.SOCK_STREAM = socket.SOCK_STREAM
                        module.SOL_SOCKET, module.SO_ERROR = socket.SOL_SOCKET, socket.SO_ERROR
                        yield self
                else:
                    yield self
            finally:
                if self.listener:
                    self.listener.close()
                if self.server:
                    self.server.close()
