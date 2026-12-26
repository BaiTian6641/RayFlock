# SPDX-License-Identifier: Apache-2.0
"""Pure-stdlib RayFlock Manager REST API client (Apache-2.0, zero external deps)."""

from __future__ import annotations

import hashlib
import hmac
import http.client
import json
import os
from pathlib import Path
import ssl
import time
from typing import Any, Callable, Dict, List, Optional, Sequence, Tuple, Union
from urllib.parse import quote, urlsplit

DEFAULT_CHUNK_SIZE = 16 * 1024 * 1024
TERMINAL_JOB_STATES = frozenset({"COMPLETED", "FAILED", "CANCELED"})


class RayFlockAPIError(RuntimeError):
    """Raised when RayFlock Manager returns a non-2xx HTTP response."""

    def __init__(
        self,
        status: int,
        message: str,
        code: str = "",
        details: Optional[Dict[str, Any]] = None,
    ) -> None:
        self.status = status
        self.code = code
        self.details = details or {}
        prefix = f"HTTP {status}" + (f" ({code})" if code else "")
        super().__init__(f"{prefix}: {message}")


class TLSVerificationError(ssl.SSLError):
    """Raised when the Manager's TLS certificate fails TOFU SHA-256 fingerprint pinning."""


def normalize_tls_fingerprint(fingerprint: str) -> str:
    """Normalize SHA-256 TLS fingerprints ('sha256:...', 'AA:BB:...', or raw hex)."""
    s = fingerprint.strip().lower()
    if s.startswith("sha256:"):
        s = s[len("sha256:") :]
    s = s.replace(":", "").replace(" ", "")
    if len(s) != 64 or any(c not in "0123456789abcdef" for c in s):
        raise ValueError(f"invalid SHA-256 TLS fingerprint: {fingerprint!r}")
    return s


def verify_cert_der_fingerprint(der_bytes: bytes, expected_fingerprint: str) -> str:
    """Verify leaf certificate DER bytes match expected_fingerprint using constant-time compare."""
    if not der_bytes:
        raise TLSVerificationError("peer presented no TLS certificate")
    want = normalize_tls_fingerprint(expected_fingerprint)
    got = hashlib.sha256(der_bytes).hexdigest()
    if not hmac.compare_digest(got, want):
        raise TLSVerificationError(
            f"TLS TOFU fingerprint mismatch: got sha256:{got}, want sha256:{want}"
        )
    return got


class _PinnedHTTPSConnection(http.client.HTTPSConnection):
    """HTTPSConnection subclass enforcing optional SHA-256 leaf cert TOFU pinning."""

    def __init__(
        self,
        host: str,
        port: Optional[int] = None,
        *,
        timeout: Optional[float] = None,
        context: Optional[ssl.SSLContext] = None,
        expected_fingerprint: Optional[str] = None,
    ) -> None:
        super().__init__(host, port=port, timeout=timeout, context=context)
        self._expected_fingerprint = expected_fingerprint

    def connect(self) -> None:
        super().connect()
        if self._expected_fingerprint:
            der = self.sock.getpeercert(binary_form=True)  # type: ignore[union-attr]
            try:
                verify_cert_der_fingerprint(der or b"", self._expected_fingerprint)
            except Exception:
                self.close()
                raise


class RayFlockClient:
    """Synchronous pure-stdlib client for RayFlock Manager Control Plane API v1."""

    def __init__(
        self,
        base_url: str,
        token: str = "",
        *,
        timeout: float = 60.0,
        ca_cert: Optional[Union[str, os.PathLike[str]]] = None,
        tls_fingerprint: Optional[str] = None,
        insecure_tls: bool = False,
    ) -> None:
        parsed = urlsplit(base_url.strip())
        if parsed.scheme not in ("http", "https") or not parsed.hostname:
            raise ValueError(f"invalid RayFlock Manager base_url: {base_url!r}")

        self.base_url = base_url.rstrip("/")
        self._scheme = parsed.scheme
        self._host = parsed.hostname
        self._port = parsed.port or (443 if parsed.scheme == "https" else 80)
        self._base_path = parsed.path.rstrip("/")
        self.token = token.strip()
        self.timeout = float(timeout)
        self._expected_fp: Optional[str] = (
            normalize_tls_fingerprint(tls_fingerprint) if tls_fingerprint else None
        )
        self._ssl_context: Optional[ssl.SSLContext] = None

        if self._scheme != "https" and (ca_cert is not None or self._expected_fp is not None):
            raise ValueError("TLS verification options (ca_cert/tls_fingerprint) require an https:// base_url")

        if self._scheme == "https":
            if ca_cert is not None:
                ctx = ssl.create_default_context(cafile=str(ca_cert))
                ctx.minimum_version = ssl.TLSVersion.TLSv1_2
                self._ssl_context = ctx
            elif self._expected_fp is not None or insecure_tls:
                ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
                ctx.minimum_version = ssl.TLSVersion.TLSv1_2
                ctx.check_hostname = False
                ctx.verify_mode = ssl.CERT_NONE
                self._ssl_context = ctx
            else:
                ctx = ssl.create_default_context()
                ctx.minimum_version = ssl.TLSVersion.TLSv1_2
                self._ssl_context = ctx

    # --- Cluster & Node Control ---

    def health(self) -> Dict[str, Any]:
        """GET /api/v1/health."""
        return self._request_json("GET", "/api/v1/health")

    def list_nodes(self) -> List[Dict[str, Any]]:
        """GET /api/v1/nodes."""
        data = self._request_json("GET", "/api/v1/nodes")
        if isinstance(data, list):
            return data
        if isinstance(data, dict):
            if isinstance(data.get("nodes"), list):
                return data["nodes"]
            if isinstance(data.get("workers"), list):
                return data["workers"]
        return []

    def set_node_policy(self, node_id: str, policy: Dict[str, Any]) -> Dict[str, Any]:
        """PUT /api/v1/nodes/{id}/policy."""
        path = f"/api/v1/nodes/{quote(node_id, safe='')}/policy"
        return self._request_json("PUT", path, body_json=policy)

    # --- Content-Addressed Storage (CAS) ---

    def check_missing(self, hashes: Sequence[str]) -> Dict[str, List[str]]:
        """POST /api/v1/cas/missing."""
        resp = self._request_json("POST", "/api/v1/cas/missing", body_json={"hashes": list(hashes)})
        return {
            "missing": list(resp.get("missing") or []),
            "present": list(resp.get("present") or []),
        }

    def upload_blob(
        self,
        data_or_path: Union[bytes, bytearray, str, os.PathLike[str]],
        expected_sha256: Optional[str] = None,
        *,
        content_type: str = "application/octet-stream",
        codec: str = "identity",
    ) -> Dict[str, Any]:
        """PUT /api/v1/cas/blobs/{sha256}."""
        if isinstance(data_or_path, (bytes, bytearray)):
            raw = bytes(data_or_path)
        else:
            raw = Path(data_or_path).read_bytes()

        if codec != "identity":
            raise ValueError(f"unsupported upload_blob codec {codec!r}; only 'identity' is supported")
        digest = expected_sha256.lower() if expected_sha256 else hashlib.sha256(raw).hexdigest()
        headers = {
            "Content-Type": content_type,
            "Content-Encoding": codec,
            "X-RayFlock-Uncompressed-Size": str(len(raw)),
        }
        status, resp_bytes = self._request_raw(
            "PUT",
            f"/api/v1/cas/blobs/{quote(digest, safe='')}",
            body=raw,
            headers=headers,
        )
        return self._decode_optional_json(status, resp_bytes, default={"sha256": digest, "size_bytes": len(raw)})

    def upload_chunked(
        self,
        file_path: Union[str, os.PathLike[str]],
        expected_sha256: Optional[str] = None,
        *,
        chunk_size: int = DEFAULT_CHUNK_SIZE,
        media_type: str = "application/octet-stream",
    ) -> Dict[str, Any]:
        """Resumable chunked CAS upload: init -> PUT chunks (skipping received) -> commit."""
        if chunk_size <= 0:
            raise ValueError("chunk_size must be positive")
        p = Path(file_path)
        total_size = p.stat().st_size
        target_sha = expected_sha256.lower() if expected_sha256 else _sha256_file(p)

        init_req = {
            "target_sha256": target_sha,
            "total_size": total_size,
            "chunk_size": chunk_size,
            "codec": "identity",
            "media_type": media_type,
        }
        upload = self._request_json("POST", "/api/v1/cas/uploads", body_json=init_req)
        upload_id = str(upload["upload_id"])
        server_chunk_size = int(upload.get("chunk_size") or chunk_size)
        total_chunks = int(
            upload.get("total_chunks")
            or ((total_size + server_chunk_size - 1) // server_chunk_size if total_size > 0 else 1)
        )
        received = set(int(i) for i in (upload.get("received_chunks") or []))

        with p.open("rb") as fh:
            for idx in range(total_chunks):
                if idx in received:
                    continue
                fh.seek(idx * server_chunk_size)
                chunk = fh.read(server_chunk_size)
                chunk_sha = hashlib.sha256(chunk).hexdigest()
                chunk_headers = {
                    "Content-Type": "application/octet-stream",
                    "Content-Encoding": "identity",
                    "X-RayFlock-Chunk-SHA256": chunk_sha,
                    "X-RayFlock-Uncompressed-Size": str(len(chunk)),
                }
                self._request_raw(
                    "PUT",
                    f"/api/v1/cas/uploads/{quote(upload_id, safe='')}/chunks/{idx}",
                    body=chunk,
                    headers=chunk_headers,
                )

        return self._request_json("POST", f"/api/v1/cas/uploads/{quote(upload_id, safe='')}/commit")

    # --- Render Jobs & Render Sets ---

    def submit_job(self, job_request: Dict[str, Any]) -> Dict[str, Any]:
        """POST /api/v1/jobs."""
        return self._request_json("POST", "/api/v1/jobs", body_json=job_request)

    def submit_render_set(self, render_set_request: Dict[str, Any]) -> List[Dict[str, Any]]:
        """POST /api/v1/render-sets."""
        data = self._request_json("POST", "/api/v1/render-sets", body_json=render_set_request)
        if isinstance(data, list):
            return data
        if isinstance(data, dict) and isinstance(data.get("jobs"), list):
            return data["jobs"]
        return []

    def get_job(self, job_id: str) -> Dict[str, Any]:
        """GET /api/v1/jobs/{id}."""
        return self._request_json("GET", f"/api/v1/jobs/{quote(job_id, safe='')}")

    def wait_job(
        self,
        job_id: str,
        *,
        poll_interval: float = 0.5,
        timeout: Optional[float] = None,
        on_progress: Optional[Callable[[Dict[str, Any]], None]] = None,
    ) -> Dict[str, Any]:
        """Poll GET /api/v1/jobs/{id} until COMPLETED, FAILED, or CANCELED."""
        deadline = (time.monotonic() + timeout) if timeout is not None else None
        while True:
            detail = self.get_job(job_id)
            job_obj = detail["job"] if isinstance(detail, dict) and isinstance(detail.get("job"), dict) else detail
            if on_progress is not None:
                on_progress(job_obj)
            state = str(job_obj.get("state", "")).upper()
            if state in TERMINAL_JOB_STATES:
                return detail
            if deadline is not None and time.monotonic() >= deadline:
                raise TimeoutError(f"timed out waiting for job {job_id} (last state={state})")
            sleep_for = poll_interval
            if deadline is not None:
                sleep_for = min(sleep_for, max(0.0, deadline - time.monotonic()))
            if sleep_for > 0:
                time.sleep(sleep_for)

    def pause_job(self, job_id: str, *, mode: str = "GRACEFUL") -> Dict[str, Any]:
        """POST /api/v1/jobs/{id}/pause."""
        return self._request_json(
            "POST",
            f"/api/v1/jobs/{quote(job_id, safe='')}/pause",
            body_json={"mode": mode},
        )

    def resume_job(self, job_id: str) -> Dict[str, Any]:
        """POST /api/v1/jobs/{id}/resume."""
        return self._request_json("POST", f"/api/v1/jobs/{quote(job_id, safe='')}/resume")

    def cancel_job(self, job_id: str) -> Dict[str, Any]:
        """DELETE /api/v1/jobs/{id}."""
        return self._request_json("DELETE", f"/api/v1/jobs/{quote(job_id, safe='')}")

    def download_artifact(
        self,
        job_id: str,
        artifact_name: str,
        dest_path: Optional[Union[str, os.PathLike[str]]] = None,
    ) -> bytes:
        """GET /api/v1/jobs/{id}/artifacts/{name}."""
        path = f"/api/v1/jobs/{quote(job_id, safe='')}/artifacts/{quote(artifact_name, safe='')}"
        _, payload = self._request_raw("GET", path)
        if dest_path is not None:
            out = Path(dest_path)
            out.parent.mkdir(parents=True, exist_ok=True)
            out.write_bytes(payload)
        return payload

    # --- Warm Live Sessions & Diagnostics ---

    def create_session(self, session_request: Dict[str, Any]) -> Dict[str, Any]:
        """POST /api/v1/sessions."""
        return self._request_json("POST", "/api/v1/sessions", body_json=session_request)

    def close_session(self, session_id: str) -> Dict[str, Any]:
        """DELETE /api/v1/sessions/{id}."""
        return self._request_json("DELETE", f"/api/v1/sessions/{quote(session_id, safe='')}")

    def download_diagnostics_bundle(
        self,
        dest_path: Optional[Union[str, os.PathLike[str]]] = None,
    ) -> bytes:
        """GET /api/v1/diagnostics/bundle."""
        _, payload = self._request_raw("GET", "/api/v1/diagnostics/bundle")
        if dest_path is not None:
            out = Path(dest_path)
            out.parent.mkdir(parents=True, exist_ok=True)
            out.write_bytes(payload)
        return payload

    # --- Internal HTTP Transport ---

    def _open_connection(self) -> http.client.HTTPConnection:
        if self._scheme == "https":
            return _PinnedHTTPSConnection(
                self._host,
                port=self._port,
                timeout=self.timeout,
                context=self._ssl_context,
                expected_fingerprint=self._expected_fp,
            )
        return http.client.HTTPConnection(self._host, port=self._port, timeout=self.timeout)

    def _request_raw(
        self,
        method: str,
        path: str,
        *,
        body: Optional[bytes] = None,
        headers: Optional[Dict[str, str]] = None,
    ) -> Tuple[int, bytes]:
        req_headers: Dict[str, str] = {"User-Agent": "rayflock-client-py/0.1.0"}
        if self.token:
            req_headers["Authorization"] = f"Bearer {self.token}"
        if headers:
            req_headers.update(headers)

        full_path = f"{self._base_path}{path}"
        conn = self._open_connection()
        try:
            conn.request(method, full_path, body=body, headers=req_headers)
            resp = conn.getresponse()
            raw = resp.read()
            status = resp.status
        finally:
            conn.close()

        if status < 200 or status >= 300:
            code = ""
            details: Dict[str, Any] = {}
            msg = raw.decode("utf-8", errors="replace").strip()
            try:
                parsed = json.loads(raw)
                if isinstance(parsed, dict) and "message" in parsed:
                    code = str(parsed.get("code", ""))
                    msg = str(parsed.get("message", msg))
                    if isinstance(parsed.get("details"), dict):
                        details = parsed["details"]
            except Exception:
                pass
            raise RayFlockAPIError(status=status, message=msg, code=code, details=details)

        return status, raw

    def _request_json(
        self,
        method: str,
        path: str,
        *,
        body_json: Optional[Any] = None,
    ) -> Any:
        body: Optional[bytes] = None
        headers: Dict[str, str] = {"Accept": "application/json"}
        if body_json is not None:
            body = json.dumps(body_json).encode("utf-8")
            headers["Content-Type"] = "application/json"
        status, raw = self._request_raw(method, path, body=body, headers=headers)
        return self._decode_optional_json(status, raw, default={})

    @staticmethod
    def _decode_optional_json(status: int, raw: bytes, default: Any) -> Any:
        text = raw.strip()
        if not text:
            return default
        try:
            return json.loads(text)
        except json.JSONDecodeError as exc:
            raise RayFlockAPIError(status=status, message=f"invalid JSON response: {exc}") from exc


def _sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as fh:
        while True:
            chunk = fh.read(1024 * 1024)
            if not chunk:
                break
            h.update(chunk)
    return h.hexdigest()
