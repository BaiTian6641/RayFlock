# SPDX-License-Identifier: GPL-3.0-or-later
"""Single-flight, cooperative HTTP/1.1. Advance a request from a Blender timer.

Each yield releases control to Blender. No resolver, worker thread, proxy,
redirect or blocking socket operation is involved, even for long CAS uploads.
"""

import errno
import http.client
import io
import json
import os
from pathlib import Path
import select
import socket
import stat
import time
from urllib.parse import quote, unquote, urlencode, urlsplit

from . import rfvf

POLL_TIMEOUT = 0.45
_MAX_RESPONSE = 90 << 20  # 64 MiB base64 plus JSON and HTTP headers
_PENDING = {errno.EAGAIN, errno.EWOULDBLOCK, errno.EINPROGRESS, errno.EALREADY, errno.EINTR}


class IPCError(RuntimeError):
    pass


class LoopbackHTTPConnection(http.client.HTTPConnection):
    """Let http.client format requests and parse complete, close-delimited replies."""

    family = socket.AF_INET

    def __init__(self, port):
        super().__init__("127.0.0.1", port)
        self.address = (self.host, port)
        self.outgoing = bytearray()
        self.incoming = io.BytesIO()

    def send(self, data):
        self.outgoing.extend(data)

    def makefile(self, mode):
        self.incoming.seek(0)
        return self.incoming

    def exchange(self, timeout):
        deadline = time.monotonic() + timeout
        with socket.socket(self.family, socket.SOCK_STREAM) as sock:
            sock.setblocking(False)
            code = sock.connect_ex(self.address)
            if code in _PENDING:
                while True:
                    _, writable, failed = select.select([], [sock], [sock], 0)
                    if writable or failed:
                        code = sock.getsockopt(socket.SOL_SOCKET, socket.SO_ERROR)
                        break
                    if time.monotonic() >= deadline:
                        raise TimeoutError("Companion connection timed out")
                    yield
            if code:
                raise OSError(code, os.strerror(code))

            pending = memoryview(self.outgoing)
            budget = time.monotonic() + 0.003
            while True:
                if time.monotonic() >= deadline:
                    raise TimeoutError("Companion request timed out")
                try:
                    if pending:
                        pending = pending[sock.send(pending):]
                    else:
                        block = sock.recv(256 << 10)
                        if not block:
                            break
                        if self.incoming.tell() + len(block) > _MAX_RESPONSE:
                            raise IPCError("Companion response too large")
                        self.incoming.write(block)
                    if time.monotonic() < budget:
                        continue
                except BlockingIOError:
                    pass
                yield
                budget = time.monotonic() + 0.003

        # Connection: close lets HTTPResponse safely handle both Go chunked
        # transfer and fixed-length bodies without ever reading a live socket.
        with http.client.HTTPResponse(self) as response:
            response.begin()
            if response.length and response.length > _MAX_RESPONSE:
                raise IPCError("Companion response too large")
            return response.status, response.headers, response.read()


class UnixHTTPConnection(LoopbackHTTPConnection):
    def __init__(self, path):
        if not hasattr(socket, "AF_UNIX"):
            raise IPCError("Use loopback HTTP on this platform")
        super().__init__(80)
        self.family = socket.AF_UNIX
        self.address = path


def _session_path(session_id):
    if not session_id or session_id in (".", ".."):
        raise ValueError("Missing or invalid session ID")
    return "/sessions/" + quote(session_id, safe="")


def _job_path(job_id):
    if not job_id or job_id in (".", "..") or "/" in job_id or "\\" in job_id:
        raise ValueError("Missing or invalid job ID")
    return "/jobs/" + quote(job_id, safe="")


def _discover():
    """Read a per-user Companion endpoint without following a substituted symlink."""
    roots = [os.environ.get("XDG_CONFIG_HOME"), Path.home() / ".config"]
    if os.name == "nt":
        roots.insert(0, os.environ.get("APPDATA"))
    for root in roots:
        if not root or not Path(root).is_absolute():
            continue
        path = Path(root) / "rayflock" / "companion.json"
        flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0)
        try:
            fd = os.open(path, flags)
        except FileNotFoundError:
            continue
        with os.fdopen(fd, "rb") as stream:
            info = os.fstat(fd)
            if not stat.S_ISREG(info.st_mode) or info.st_size > 65536:
                raise ValueError(f"Invalid Companion discovery file · {path}")
            if os.name == "posix" and (info.st_uid != os.getuid() or info.st_mode & 0o077):
                raise PermissionError(f"Companion discovery file must be private and owned by you · {path}")
            return json.loads(stream.read(65537))
    raise FileNotFoundError("Start RayFlock Companion or select its discovery file in Preferences")


class CompanionClient:
    def __init__(self, endpoint, token):
        if not token or not token.isascii() or any(ord(c) < 33 or ord(c) >= 127 for c in token):
            raise ValueError("Invalid Companion token")
        self._token = token
        parsed = urlsplit(endpoint)
        if parsed.query or parsed.fragment or parsed.username is not None:
            raise ValueError("Unexpected Companion URL components")
        if parsed.scheme == "http+unix":
            path = unquote(parsed.netloc + parsed.path)
            if not path.startswith("/") or path.startswith("//") or "\0" in path:
                raise ValueError("Expected an absolute Unix socket path")
            self._connection = lambda: UnixHTTPConnection(path)
        elif (parsed.scheme == "http" and parsed.hostname == "127.0.0.1"
              and parsed.port and parsed.path in ("", "/")):
            self._connection = lambda: LoopbackHTTPConnection(parsed.port)
        else:
            raise ValueError("Use http://127.0.0.1:port or http+unix:///absolute/path")

    @classmethod
    def from_file(cls, endpoint="", token_file=""):
        if token_file:
            secret = Path(token_file).expanduser().read_text(encoding="utf-8").strip()
            if not secret.startswith("{"):
                return cls(endpoint, secret)
            info = json.loads(secret)
        else:
            info = _discover()
        if not isinstance(info, dict) or not isinstance(info.get("token"), str):
            raise ValueError("Invalid Companion discovery metadata")
        if not endpoint:
            if info.get("transport") == "unix":
                endpoint = "http+unix://" + quote(info["socket_path"])
            elif info.get("transport") == "tcp":
                endpoint = "http://" + info["address"]
            else:
                raise ValueError("Unknown Companion transport")
        return cls(endpoint, info["token"])

    def _request(self, method, path, body=None, *, timeout=65, raw=False):
        conn = self._connection()
        headers = {"Authorization": "Bearer " + self._token, "Connection": "close",
                   "Accept": "application/octet-stream" if raw else "application/json"}
        if body is not None:
            headers["Content-Type"] = "application/json"
            body = json.dumps(body, allow_nan=False, separators=(",", ":")).encode()
        conn.request(method, "/ipc/v1" + path, body, headers)
        status, headers, data = yield from conn.exchange(timeout)
        if status == 204:
            return None
        if not 200 <= status < 300:
            try:
                message = json.loads(data)["message"]
            except (ValueError, TypeError, KeyError):
                message = "Companion request failed"
            raise IPCError(f"HTTP {status} · {message}")
        if raw:
            return rfvf.parse_frame(data, int(headers["X-RayFlock-Frame-Seq"]))
        return json.loads(data)

    def health(self):
        return self._request("GET", "/health", timeout=POLL_TIMEOUT)

    def cluster_status(self):
        return self._request("GET", "/cluster/status")

    def upload_manifest(self, manifest):
        return self._request("POST", "/cas/upload-manifest", manifest, timeout=600)

    def submit_job(self, job):
        return self._request("POST", "/jobs/submit", job)

    def jobs(self, **filters):
        query = "?" + urlencode(filters, doseq=True) if filters else ""
        return self._request("GET", "/jobs" + query)

    def job_detail(self, job_id):
        return self._request("GET", _job_path(job_id), timeout=10)

    def cancel_job(self, job_id):
        return self._request("POST", _job_path(job_id) + "/cancel", timeout=10)

    def download_artifact(self, job_id, dest_path, artifact_name="final"):
        return self._request("POST", _job_path(job_id) + "/download",
                             {"artifact_name": artifact_name, "dest_path": str(dest_path)},
                             timeout=120)

    def start_session(self, request):
        return self._request("POST", "/sessions/start", request, timeout=85)

    def push_diff(self, diff):
        return self._request("POST", _session_path(diff["session_id"]) + "/diff",
                             diff, timeout=POLL_TIMEOUT)

    def frame(self, session_id, since_seq=0, *, raw=True, include_payload=True):
        query = {"since_seq": since_seq}
        if raw:
            query["format"] = "raw"
        elif not include_payload:
            query["include_payload"] = "false"
        path = _session_path(session_id) + "/frame?" + urlencode(query)
        return self._request("GET", path, raw=raw, timeout=POLL_TIMEOUT)

    def tiles(self, session_id, since_seq=0):
        path = _session_path(session_id) + "/tiles?" + urlencode({"since_seq": since_seq})
        return self._request("GET", path, timeout=POLL_TIMEOUT)

    def stop_session(self, session_id, *, delete=False):
        path = _session_path(session_id)
        if delete:
            return self._request("DELETE", path)
        return self._request("POST", path + "/stop")
