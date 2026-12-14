import json
import os
import socketserver
import tempfile
import threading
import time
import unittest
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from unittest.mock import patch
from urllib.error import HTTPError
from urllib.request import urlopen

from rclonemeter import dashboard, metrics
from rclonemeter.config import Config, Source


class FakeRC(BaseHTTPRequestHandler):
    def do_POST(self):
        self.server.request = (self.path, self.headers.get("Authorization"))
        self.send_response(200)
        self.end_headers()
        self.wfile.write(
            json.dumps(
                {
                    "bytes": 1200,
                    "listed": 99,
                    "errors": 0,
                    "elapsedTime": 20,
                    "transferring": [{"name": "redacted"}],
                }
            ).encode()
        )

    def log_message(self, *_):
        pass


@contextmanager
def running(server):
    with server:
        thread = threading.Thread(target=server.serve_forever, args=(0.02,), daemon=True)
        thread.start()
        try:
            yield server.server_address
        finally:
            server.shutdown()
            thread.join()


class IntegrationTest(unittest.TestCase):
    def test_config_paths_and_invalid_sources(self):
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder).resolve() / "config.json"
            path.write_text('{"sources":[{"id":"photos","snapshot":"stats.json"}]}')
            c = Config.load(path)
            self.assertEqual(Path(c.database), path.parent / "history.sqlite3")
            self.assertEqual(Path(c.sources[0].snapshot), path.parent / "stats.json")
            self.assertEqual(c.sources[0].label, "photos")
            with self.assertRaises(ValueError):
                Config(sources=c.sources * 2)
        for invalid in ("all", "combined", "t", "label", "x;drop", "1bad", ""):
            with self.subTest(invalid=invalid), self.assertRaises(ValueError):
                Source(invalid, "Bad", url="http://127.0.0.1")
        with self.assertRaises(ValueError):
            Source("one", "Bad", url="https://user:password@example.invalid")
        with self.assertRaises(ValueError):
            Source("one", "Bad", url="http://127.0.0.1", socket="duplicate")

    def test_rc_prefix_and_credentials(self):
        mock = HTTPServer(("127.0.0.1", 0), FakeRC)
        with running(mock) as (host, port), patch.dict(os.environ, {"RC_TEST": "a:b"}):
            source = Source("a", "Example", url=f"http://{host}:{port}/prefix/", auth_env="RC_TEST")
            sample = metrics.fetch(source)
        self.assertEqual(mock.request, ("/prefix/core/stats", "Basic YTpi"))
        self.assertEqual(sample["transfers"], 1)
        self.assertNotIn("redacted", str(sample))

    @unittest.skipUnless(hasattr(socketserver, "UnixStreamServer"), "Unix sockets required")
    def test_unix_socket_and_snapshot(self):
        with tempfile.TemporaryDirectory() as root:
            sock = str(Path(root) / "rc.sock")
            with running(socketserver.UnixStreamServer(sock, FakeRC)):
                stats = metrics.fetch(Source("local", "Source", socket=sock))
            path = Path(root) / "stats.json"
            metrics.write_snapshot(path, dict(stats, unexpected="hidden"))
            spec = Source("imported", "Snapshot", snapshot=str(path))
            self.assertEqual(metrics.fetch(spec), stats)
            self.assertNotIn("hidden", path.read_text())
            self.assertEqual(path.stat().st_mode & 0o777, 0o640)
            metrics.write_snapshot(path, dict(stats, at=time.time() - 10))
            with self.assertRaises(ValueError):
                metrics.fetch(spec)

    def test_web_assets_privacy_and_errors(self):
        config = Config(
            sources=tuple(
                Source(name, name, url="https://hidden.invalid") for name in ["a", "b", "c"]
            ),
            database=":memory:",
        )
        m = dashboard.Monitor(config)
        self.addCleanup(m.close)
        now = time.time()
        m.record(
            now,
            {
                s.id: {
                    "bytes": 400,
                    "at": now,
                    "uptime": 1,
                    "transfers": 0,
                    "errors": 0,
                    "listed": 2,
                }
                for s in config.sources
            },
        )
        server = dashboard.ThreadingHTTPServer(("127.0.0.1", 0), dashboard.Handler)
        server.monitor = m
        with running(server) as (host, port):
            base = f"http://{host}:{port}"
            for url in dashboard.ASSETS:
                with urlopen(base + url, timeout=2) as response:
                    self.assertTrue(response.read())
            with urlopen(base + "/api/dashboard?range=7d", timeout=2) as response:
                content = response.read()
                self.assertNotIn(b"hidden.invalid", content)
                self.assertEqual(json.loads(content)["current"]["combined"]["bytes"], 1200)
            for url, expected in [
                ("/config.json", 404),
                ("/core/stats", 404),
                ("/api/history?range=typo", 400),
                ("/api/telemetry?source=x", 400),
            ]:
                with self.assertRaises(HTTPError) as ctx:
                    urlopen(base + url, timeout=2)
                self.assertEqual(ctx.exception.code, expected)
                ctx.exception.close()

    def test_reordering_keeps_sources_separate(self):
        a, b = Source("a", "First", snapshot="one"), Source("b", "Second", snapshot="two")
        with tempfile.TemporaryDirectory() as root:
            path = str(Path(root) / "history.sqlite3")
            now = time.time()
            m = dashboard.Monitor(Config(sources=(a, b), database=path))
            for i in (0, 1):
                m.record(
                    now + i,
                    {
                        s.id: {
                            "at": now + i,
                            "listed": 0,
                            "transfers": 0,
                            "errors": 0,
                            "uptime": i + 10,
                            "bytes": i * n,
                        }
                        for s, n in [(a, 18), (b, 4)]
                    },
                )
            m.close()
            m = dashboard.Monitor(Config(sources=(b, a), database=path))
            totals = m.snapshot("1y", now + 1)["totals"]
            m.close()
            self.assertEqual(totals["b"]["year"], 4)
            self.assertEqual(totals["combined"]["year"], 22)
            with self.assertRaises(ValueError):
                dashboard.Monitor(Config(sources=(b, a), database=path, legacy_source="a"))
