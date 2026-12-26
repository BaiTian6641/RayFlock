# SPDX-License-Identifier: Apache-2.0
"""Unit tests for RayFlock pure-Python stdlib SDK and 36-byte RFVF parity."""

from __future__ import annotations

import ast
from dataclasses import replace
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import socket
import tempfile
import threading
import unittest
from unittest.mock import patch

from rayflock_client import (
    FRAME_CODEC_PNG_SDR8,
    FRAME_CODEC_WEBP_SDR8,
    FRAME_FLAG_DENOISED,
    FRAME_FLAG_DISPLAY_REFERRED,
    FRAME_FLAG_FINAL,
    MAX_FRAME_PAYLOAD_BYTES,
    RFVF_HEADER_SIZE,
    RFVF_VERSION,
    RFVFError,
    RFVFHeader,
    RFVFRevisionGuard,
    RayFlockAPIError,
    RayFlockClient,
    TLSVerificationError,
    decode_rfvf,
    encode_rfvf,
    normalize_tls_fingerprint,
    peek_rfvf_revision,
    verify_cert_der_fingerprint,
)


class _MockManagerState:
    def __init__(self) -> None:
        self.lock = threading.Lock()
        self.expected_token = "rf_cli_sdk_test_token"
        self.blobs: dict[str, bytes] = {}
        self.uploads: dict[str, dict] = {}
        self.node_policies: dict[str, dict] = {}
        self.jobs: dict[str, dict] = {}
        self.job_polls: dict[str, int] = {}
        self.artifacts: dict[tuple[str, str], bytes] = {
            ("job_1", "final.png"): b"\x89PNG\r\n\x1a\nSDK_ARTIFACT_BYTES"
        }
        self.sessions: dict[str, dict] = {}
        self.bundle_bytes = b"\x1f\x8b\x08\x00REDACTED_DIAGNOSTICS_BUNDLE"


def _make_handler(state: _MockManagerState):
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, format: str, *args) -> None:  # noqa: A002
            return

        def _send_json(self, status: int, payload) -> None:
            raw = json.dumps(payload).encode("utf-8")
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def _send_bytes(self, status: int, payload: bytes, ctype: str = "application/octet-stream") -> None:
            self.send_response(status)
            self.send_header("Content-Type", ctype)
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)

        def _read_body(self) -> bytes:
            length = int(self.headers.get("Content-Length", "0"))
            return self.rfile.read(length) if length > 0 else b""

        def _check_auth(self) -> bool:
            if self.path == "/api/v1/health":
                return True
            if self.headers.get("Authorization") != f"Bearer {state.expected_token}":
                self._send_json(401, {"code": "UNAUTHORIZED", "message": "invalid bearer token"})
                return False
            return True

        def do_GET(self) -> None:
            if not self._check_auth():
                return
            if self.path == "/api/v1/health":
                self._send_json(200, {"status": "ok", "version": "0.1.0"})
            elif self.path == "/api/v1/nodes":
                self._send_json(
                    200,
                    [
                        {
                            "worker_id": "wrk-blackwell",
                            "status": "ready",
                            "admission_budget_mb": 22528,
                        }
                    ],
                )
            elif self.path == "/api/v1/diagnostics/bundle":
                self._send_bytes(200, state.bundle_bytes, "application/gzip")
            elif self.path.startswith("/api/v1/jobs/") and "/artifacts/" in self.path:
                rest = self.path[len("/api/v1/jobs/") :]
                job_id, art_name = rest.split("/artifacts/", 1)
                data = state.artifacts.get((job_id, art_name))
                if data is None:
                    self._send_json(404, {"code": "NOT_FOUND", "message": "artifact not found"})
                    return
                self._send_bytes(200, data, "image/png")
            elif self.path.startswith("/api/v1/jobs/"):
                job_id = self.path[len("/api/v1/jobs/") :]
                with state.lock:
                    j = state.jobs.get(job_id)
                    if j is None:
                        self._send_json(404, {"code": "NOT_FOUND", "message": "job not found"})
                        return
                    polls = state.job_polls.get(job_id, 0) + 1
                    state.job_polls[job_id] = polls
                    if j["state"] == "QUEUED" and polls == 1:
                        j["state"] = "RUNNING"
                        j["progress_pct"] = 50.0
                    elif j["state"] == "RUNNING" and polls >= 2:
                        j["state"] = "COMPLETED"
                        j["progress_pct"] = 100.0
                    snap = dict(j)
                self._send_json(200, snap)
            else:
                self._send_json(404, {"code": "NOT_FOUND", "message": self.path})

        def do_POST(self) -> None:
            if not self._check_auth():
                return
            raw = self._read_body()
            body = json.loads(raw) if raw else {}

            if self.path == "/api/v1/cas/missing":
                hashes = body.get("hashes", [])
                with state.lock:
                    missing = [h for h in hashes if h not in state.blobs]
                    present = [h for h in hashes if h in state.blobs]
                self._send_json(200, {"missing": missing, "present": present})
            elif self.path == "/api/v1/cas/uploads":
                up_id = "up_py_1"
                total = int(body["total_size"])
                csize = int(body["chunk_size"])
                nchunks = (total + csize - 1) // csize
                with state.lock:
                    state.uploads[up_id] = {
                        "target_sha256": body["target_sha256"],
                        "chunk_size": csize,
                        "total_chunks": nchunks,
                        "chunks": {},
                    }
                self._send_json(
                    201,
                    {
                        "upload_id": up_id,
                        "target_sha256": body["target_sha256"],
                        "total_size": total,
                        "chunk_size": csize,
                        "total_chunks": nchunks,
                        "received_chunks": [],
                        "codec": body.get("codec", "identity"),
                    },
                )
            elif self.path.startswith("/api/v1/cas/uploads/") and self.path.endswith("/commit"):
                up_id = self.path[len("/api/v1/cas/uploads/") : -len("/commit")]
                with state.lock:
                    up = state.uploads[up_id]
                    assembled = b"".join(up["chunks"][i] for i in range(up["total_chunks"]))
                    got_sha = hashlib.sha256(assembled).hexdigest()
                    if got_sha != up["target_sha256"]:
                        self._send_json(400, {"code": "CHECKSUM_MISMATCH", "message": "sha mismatch"})
                        return
                    state.blobs[got_sha] = assembled
                self._send_json(201, {"sha256": got_sha, "size_bytes": len(assembled)})
            elif self.path == "/api/v1/jobs":
                job_id = "job_1"
                job = {
                    "job_id": job_id,
                    "name": body.get("name", "unnamed"),
                    "state": "QUEUED",
                    "progress_pct": 0.0,
                }
                with state.lock:
                    state.jobs[job_id] = job
                    state.job_polls[job_id] = 0
                self._send_json(201, job)
            elif self.path == "/api/v1/render-sets":
                variants = body.get("variants", [])
                created = [
                    {"job_id": f"rs_job_{i+1}", "name": v.get("name", f"v{i+1}"), "state": "QUEUED"}
                    for i, v in enumerate(variants)
                ]
                self._send_json(201, created)
            elif self.path.startswith("/api/v1/jobs/") and self.path.endswith("/pause"):
                job_id = self.path[len("/api/v1/jobs/") : -len("/pause")]
                with state.lock:
                    state.jobs[job_id]["state"] = "PAUSED"
                self._send_json(200, {"job_id": job_id, "state": "PAUSED", "mode": body.get("mode")})
            elif self.path.startswith("/api/v1/jobs/") and self.path.endswith("/resume"):
                job_id = self.path[len("/api/v1/jobs/") : -len("/resume")]
                with state.lock:
                    state.jobs[job_id]["state"] = "RUNNING"
                self._send_json(200, {"job_id": job_id, "state": "RUNNING"})
            elif self.path == "/api/v1/sessions":
                sess = {
                    "session_id": "sess_py_1",
                    "name": body.get("name", "live"),
                    "state": "WARM",
                    "epoch": 1,
                }
                with state.lock:
                    state.sessions["sess_py_1"] = sess
                self._send_json(201, sess)
            else:
                self._send_json(404, {"code": "NOT_FOUND", "message": self.path})

        def do_PUT(self) -> None:
            if not self._check_auth():
                return
            raw = self._read_body()
            if self.path.startswith("/api/v1/nodes/") and self.path.endswith("/policy"):
                node_id = self.path[len("/api/v1/nodes/") : -len("/policy")]
                pol = json.loads(raw)
                with state.lock:
                    state.node_policies[node_id] = pol
                self._send_json(200, {"worker_id": node_id, "policy": pol})
            elif self.path.startswith("/api/v1/cas/blobs/"):
                sha = self.path[len("/api/v1/cas/blobs/") :]
                if hashlib.sha256(raw).hexdigest() != sha:
                    self._send_json(400, {"code": "CHECKSUM_MISMATCH", "message": "blob sha mismatch"})
                    return
                with state.lock:
                    state.blobs[sha] = raw
                self._send_json(201, {"sha256": sha, "size_bytes": len(raw)})
            elif self.path.startswith("/api/v1/cas/uploads/") and "/chunks/" in self.path:
                rest = self.path[len("/api/v1/cas/uploads/") :]
                up_id, idx_str = rest.split("/chunks/", 1)
                idx = int(idx_str)
                want_chunk_sha = self.headers.get("X-RayFlock-Chunk-SHA256", "")
                if hashlib.sha256(raw).hexdigest() != want_chunk_sha:
                    self._send_json(400, {"code": "CHECKSUM_MISMATCH", "message": "chunk sha mismatch"})
                    return
                with state.lock:
                    state.uploads[up_id]["chunks"][idx] = raw
                self._send_json(200, {"chunk": idx, "stored": True})
            else:
                self._send_json(404, {"code": "NOT_FOUND", "message": self.path})

        def do_DELETE(self) -> None:
            if not self._check_auth():
                return
            if self.path.startswith("/api/v1/jobs/"):
                job_id = self.path[len("/api/v1/jobs/") :]
                with state.lock:
                    if job_id in state.jobs:
                        state.jobs[job_id]["state"] = "CANCELED"
                self._send_json(200, {"job_id": job_id, "state": "CANCELED"})
            elif self.path.startswith("/api/v1/sessions/"):
                sess_id = self.path[len("/api/v1/sessions/") :]
                with state.lock:
                    state.sessions.pop(sess_id, None)
                self._send_json(200, {"session_id": sess_id, "state": "CLOSED"})
            else:
                self._send_json(404, {"code": "NOT_FOUND", "message": self.path})

    return Handler


class TestRFVFParity(unittest.TestCase):
    def test_exact_36_byte_parity_with_go(self) -> None:
        """Verify byte-for-byte parity with Go internal/protocol/protocol_test.go TestBinaryFrameRoundTrip."""
        hdr = RFVFHeader(
            version=RFVF_VERSION,
            codec=FRAME_CODEC_WEBP_SDR8,
            flags=FRAME_FLAG_FINAL | FRAME_FLAG_DENOISED | FRAME_FLAG_DISPLAY_REFERRED,
            reserved=0,
            epoch=7,
            rev=42,
            samples_done=32,
            samples_target=128,
            width=1920,
            height=1080,
            elapsed_ms=412,
        )
        payload = b"RIFFxxxxWEBPVP8 fake-webp-payload"
        raw = encode_rfvf(hdr, payload)

        # Exact expected 36-byte big-endian RFVF header matching Go EncodeBinaryFrame:
        # "RFVF" | v=01 | codec=01 | flags=0b | res=00 | epoch=00000007 |
        # rev=000000000000002a | done=00000020 | target=00000080 | w=0780 | h=0438 | elapsed=0000019c
        expected_header_hex = (
            "52465646"
            "01010b00"
            "00000007"
            "000000000000002a"
            "00000020"
            "00000080"
            "0780"
            "0438"
            "0000019c"
        )
        self.assertEqual(len(raw), RFVF_HEADER_SIZE + len(payload))
        self.assertEqual(raw[:RFVF_HEADER_SIZE].hex(), expected_header_hex)
        self.assertEqual(peek_rfvf_revision(raw), (7, 42))

        decoded = decode_rfvf(raw)
        self.assertEqual(decoded.header, hdr)
        self.assertEqual(decoded.payload, payload)
        self.assertTrue(decoded.header.is_final)
        self.assertTrue(decoded.header.is_denoised)
        self.assertFalse(decoded.header.has_alpha)
        self.assertTrue(decoded.header.is_display_referred)

    def test_high_uint64_rev_encoding(self) -> None:
        hdr = RFVFHeader(
            codec=FRAME_CODEC_PNG_SDR8,
            epoch=0x11223344,
            rev=0x0102030405060708,
            samples_done=16,
            samples_target=64,
            width=3840,
            height=2160,
            elapsed_ms=500,
        )
        raw = encode_rfvf(hdr, b"\x89PNG")
        self.assertEqual(peek_rfvf_revision(raw), (0x11223344, 0x0102030405060708))
        dec = decode_rfvf(raw)
        self.assertEqual(dec.header.rev, 0x0102030405060708)
        self.assertEqual(dec.payload, b"\x89PNG")

    def test_invalid_frames_rejected(self) -> None:
        bad_inputs = [
            b"",
            b"RFVF",
            b"XXXX\x01\x01" + b"\x00" * 30,
            b"RFVF\x02\x01" + b"\x00" * 30,
            b"RFVF\x01\x99" + b"\x00" * 30,
        ]
        for raw in bad_inputs:
            with self.assertRaises(RFVFError):
                decode_rfvf(raw)

    def test_reserved_flags_codecs_and_size(self) -> None:
        head = RFVFHeader(1, 7, 11, 1, 1, 1, 1, 42, flags=0x0F)
        for codec in range(1, 5):
            valid = replace(head, codec=codec)
            self.assertEqual(decode_rfvf(encode_rfvf(valid, b"rgba")).header, valid)
        for field, offset, value in (("codec", 5, 0), ("codec", 5, 5),
                                     ("reserved", 7, 1), ("flags", 6, 0x10), ("flags", 6, 0x80)):
            with self.subTest(field=field, value=value):
                with self.assertRaises(RFVFError):
                    encode_rfvf(replace(head, **{field: value}), b"x")
                bad = bytearray(encode_rfvf(head, b"x"))
                bad[offset] = value
                for read in (decode_rfvf, peek_rfvf_revision):
                    with self.assertRaises(RFVFError):
                        read(bad)
        self.assertEqual(MAX_FRAME_PAYLOAD_BYTES, 64 << 20)
        large = bytearray(RFVF_HEADER_SIZE + MAX_FRAME_PAYLOAD_BYTES + 1)
        large[:RFVF_HEADER_SIZE] = encode_rfvf(head, b"")
        self.assertEqual(peek_rfvf_revision(memoryview(large)[:-1]), (7, 11))
        with self.assertRaises(RFVFError):
            encode_rfvf(head, memoryview(large)[RFVF_HEADER_SIZE:])
        for read in (decode_rfvf, peek_rfvf_revision):
            with self.assertRaises(RFVFError):
                read(large)

    def test_monotonic_revision_guard(self) -> None:
        guard = RFVFRevisionGuard()
        guard.advance_target(1, 5)

        stale = RFVFHeader(FRAME_CODEC_PNG_SDR8, 1, 4, 32, 32, 640, 360, 100, flags=FRAME_FLAG_FINAL)
        draft = RFVFHeader(FRAME_CODEC_PNG_SDR8, 1, 5, 8, 32, 640, 360, 50, flags=0)
        final = RFVFHeader(FRAME_CODEC_PNG_SDR8, 1, 5, 32, 32, 640, 360, 120, flags=FRAME_FLAG_FINAL)
        dup_final = RFVFHeader(FRAME_CODEC_PNG_SDR8, 1, 5, 32, 32, 640, 360, 125, flags=FRAME_FLAG_FINAL)
        next_epoch = RFVFHeader(FRAME_CODEC_PNG_SDR8, 2, 1, 4, 32, 640, 360, 40, flags=0)

        self.assertFalse(guard.accept(stale))
        self.assertTrue(guard.accept(draft))
        self.assertTrue(guard.accept(final))
        self.assertFalse(guard.accept(dup_final))
        self.assertTrue(guard.accept(next_epoch))
        self.assertEqual(guard.dropped_stale, 2)


class TestRayFlockClient(unittest.TestCase):
    def setUp(self) -> None:
        self.state = _MockManagerState()
        handler = _make_handler(self.state)
        try:
            self.server = ThreadingHTTPServer(("127.0.0.1", 0), handler)
        except PermissionError:
            # Sandboxed test runners may prohibit bind(). Keep the same HTTP
            # handler, request bytes and responses on already connected sockets.
            self.server = ThreadingHTTPServer(("127.0.0.1", 12345), handler, bind_and_activate=False)
            self.addCleanup(self.server.server_close)
            connection = patch("http.client.HTTPConnection.connect", lambda conn: self._connect_pair(conn))
            connection.start()
            self.addCleanup(connection.stop)
        else:
            self.addCleanup(self.server.server_close)
            self.addCleanup(self.server.shutdown)
            threading.Thread(target=self.server.serve_forever, daemon=True).start()
        host, port = self.server.server_address
        self.base_url = f"http://{host}:{port}"
        self.client = RayFlockClient(self.base_url, token=self.state.expected_token, timeout=5.0)

    def _connect_pair(self, conn):
        self.assertEqual((conn.host, conn.port), self.server.server_address)
        conn.sock, peer = socket.socketpair()
        conn.sock.settimeout(conn.timeout)
        self.server.process_request(peer, self.server.server_address)

    def test_full_client_lifecycle(self) -> None:
        # 1. Health & nodes & policy.
        self.assertEqual(self.client.health()["status"], "ok")
        nodes = self.client.list_nodes()
        self.assertEqual(len(nodes), 1)
        self.assertEqual(nodes[0]["worker_id"], "wrk-blackwell")

        pol_resp = self.client.set_node_policy("wrk-blackwell", {"vram_reserved_user_mb": 4096})
        self.assertEqual(pol_resp["policy"]["vram_reserved_user_mb"], 4096)

        # 2. CAS check_missing + single upload_blob + chunked upload_chunked.
        blob_bytes = b"rayflock-single-cas-blob-payload"
        blob_sha = hashlib.sha256(blob_bytes).hexdigest()
        missing = self.client.check_missing([blob_sha])
        self.assertEqual(missing["missing"], [blob_sha])
        self.client.upload_blob(blob_bytes)
        self.assertEqual(self.client.check_missing([blob_sha])["present"], [blob_sha])

        with tempfile.TemporaryDirectory() as tmpdir:
            big_path = Path(tmpdir) / "big_asset.vdb"
            big_data = b"VDB_CHUNK_" * 100  # 1000 bytes
            big_path.write_bytes(big_data)
            big_sha = hashlib.sha256(big_data).hexdigest()

            commit_meta = self.client.upload_chunked(big_path, chunk_size=256)
            self.assertEqual(commit_meta["sha256"], big_sha)
            self.assertEqual(self.state.blobs[big_sha], big_data)

            # 3. Submit job, pause/resume, wait_job, download artifact, cancel.
            job = self.client.submit_job({"name": "hero-still", "manifest_hash": blob_sha})
            self.assertEqual(job["job_id"], "job_1")

            self.assertEqual(self.client.pause_job("job_1")["state"], "PAUSED")
            self.assertEqual(self.client.resume_job("job_1")["state"], "RUNNING")

            seen_states: list[str] = []
            final = self.client.wait_job(
                "job_1",
                poll_interval=0.01,
                timeout=2.0,
                on_progress=lambda j: seen_states.append(j["state"]),
            )
            self.assertEqual(final["state"], "COMPLETED")
            self.assertIn("COMPLETED", seen_states)

            art_dest = Path(tmpdir) / "out.png"
            art_bytes = self.client.download_artifact("job_1", "final.png", dest_path=art_dest)
            self.assertEqual(art_bytes, self.state.artifacts[("job_1", "final.png")])
            self.assertEqual(art_dest.read_bytes(), art_bytes)

            self.assertEqual(self.client.cancel_job("job_1")["state"], "CANCELED")

            # 4. Submit Render Set.
            rs_jobs = self.client.submit_render_set(
                {
                    "name": "studio-set",
                    "variants": [{"name": "cam_front"}, {"name": "cam_side"}],
                }
            )
            self.assertEqual(len(rs_jobs), 2)

            # 5. Warm live session create & close.
            sess = self.client.create_session({"name": "live", "manifest_hash": blob_sha})
            self.assertEqual(sess["session_id"], "sess_py_1")
            closed = self.client.close_session("sess_py_1")
            self.assertEqual(closed["state"], "CLOSED")

            # 6. Diagnostics bundle download.
            bundle_dest = Path(tmpdir) / "diag.tar.gz"
            bundle = self.client.download_diagnostics_bundle(dest_path=bundle_dest)
            self.assertEqual(bundle, self.state.bundle_bytes)
            self.assertEqual(bundle_dest.read_bytes(), self.state.bundle_bytes)

    def test_auth_error_raises_api_error(self) -> None:
        bad = RayFlockClient(self.base_url, token="rf_cli_wrong")
        with self.assertRaises(RayFlockAPIError) as ctx:
            bad.list_nodes()
        self.assertEqual(ctx.exception.status, 401)
        self.assertEqual(ctx.exception.code, "UNAUTHORIZED")

    def test_tls_tofu_fingerprint_verification(self) -> None:
        fake_der = b"MOCK-X509-DER-CERTIFICATE-BYTES"
        good_hex = hashlib.sha256(fake_der).hexdigest()
        colon_fp = "SHA256:" + ":".join(good_hex[i : i + 2].upper() for i in range(0, 64, 2))
        self.assertEqual(normalize_tls_fingerprint(colon_fp), good_hex)
        self.assertEqual(verify_cert_der_fingerprint(fake_der, colon_fp), good_hex)

        with self.assertRaises(TLSVerificationError):
            verify_cert_der_fingerprint(fake_der, "0" * 64)

    def test_zero_bpy_imports_in_sdk(self) -> None:
        sdk_root = Path(__file__).resolve().parent.parent / "rayflock_client"
        for py_file in sdk_root.rglob("*.py"):
            tree = ast.parse(py_file.read_text(encoding="utf-8"), filename=str(py_file))
            for node in ast.walk(tree):
                if isinstance(node, ast.Import):
                    for alias in node.names:
                        self.assertNotEqual(alias.name.split(".")[0], "bpy", f"bpy import found in {py_file}")
                elif isinstance(node, ast.ImportFrom) and node.module:
                    self.assertNotEqual(node.module.split(".")[0], "bpy", f"from bpy import found in {py_file}")


if __name__ == "__main__":
    unittest.main()
