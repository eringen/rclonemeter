"""Read only core/stats. Never forward error strings, paths or remote names."""

import base64
import http.client
import json
import math
import os
import socket
import tempfile
import time
from pathlib import Path
from urllib.parse import urlsplit

from .config import Source

FIELDS = ("bytes", "listed", "errors", "uptime", "transfers", "at")
READ_ERRORS = (OSError, ValueError, TypeError, KeyError, OverflowError, http.client.HTTPException)


def validate(data):
    values = {k: data[k] for k in FIELDS}
    for key, value in values.items():
        if type(value) not in (float, int) or not math.isfinite(value) or value < 0:
            raise ValueError("Invalid counter")
        if key not in ("uptime", "at") and type(value) is not int:
            raise ValueError("Invalid count")
    return values


def fetch(source):
    if source.snapshot:
        values = validate(json.loads(Path(source.snapshot).read_bytes()))
        if not -1 <= time.time() - values["at"] <= 5:
            raise ValueError("Stale snapshot")
        return values
    endpoint = urlsplit(source.url or "http://localhost")
    connection = (
        http.client.HTTPSConnection if endpoint.scheme == "https" else http.client.HTTPConnection
    )
    conn = connection(endpoint.hostname, endpoint.port, timeout=1.5)
    headers = {}
    if source.auth_env:
        credential = os.environ[source.auth_env]
        if ":" not in credential:
            raise ValueError("Invalid credential")
        headers["Authorization"] = "Basic " + base64.b64encode(credential.encode()).decode()
    try:
        if source.socket:
            conn.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            conn.sock.settimeout(1.5)
            conn.sock.connect(source.socket)
        conn.request("POST", endpoint.path.rstrip("/") + "/core/stats", body=b"", headers=headers)
        response = conn.getresponse()
        if response.status != 200:
            raise OSError("No statistics")
        data = json.loads(response.read(2**20))
        return validate(
            {
                "at": time.time(),
                "bytes": data["bytes"],
                "listed": data.get("listed", 0),
                "errors": data["errors"],
                "uptime": data["elapsedTime"],
                "transfers": len(data.get("transferring") or []),
            }
        )
    finally:
        conn.close()


def write_snapshot(path, sample):
    # Atomically replace the file so a concurrent reader cannot see a partial record.
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as temp:
        scratch = Path(temp.name)
        try:
            temp.write(json.dumps(validate(sample)).encode())
            temp.flush()
            scratch.chmod(0o640)
            os.replace(scratch, path)
        finally:
            scratch.unlink(missing_ok=True)


def export(socket_path, output):
    source = Source("local", "Local", socket=socket_path)
    while True:
        start = time.monotonic()
        try:
            sample = fetch(source)
        except READ_ERRORS:
            # Consumers expire the old observation, including after a crash.
            pass
        else:
            write_snapshot(output, sample)
        time.sleep(max(0.1, 1 - (time.monotonic() - start)))
