import csv
import io
import json
import sqlite3
import tempfile
import time
import unittest
from contextlib import closing
from pathlib import Path
from unittest.mock import patch
from zoneinfo import ZoneInfo

from rclonemeter import dashboard as dash
from rclonemeter import metrics
from rclonemeter.config import Config, Source

UTC = ZoneInfo("UTC")


def sample(at, size=0, count=0, uptime=60):
    return {"bytes": size, "at": at, "listed": count, "errors": 0, "transfers": 0, "uptime": uptime}


class TrafficTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.path = str(Path(self.temp.name) / "history.sqlite3")
        self.t = int(time.time()) // 3600 * 3600 - 60
        self.config = Config(
            sources=(
                Source("alpha", "Alpha", url="http://localhost:5572"),
                Source("beta", "Beta", snapshot="/unused"),
            ),
            database=self.path,
            legacy_source="alpha",
        )
        self.monitor = dash.Monitor(self.config)
        self.addCleanup(lambda: self.monitor.close())

    def read(self, delta, alpha=None, beta=None):
        t = self.t + delta
        data = {}
        if alpha:
            data["alpha"] = sample(t, *alpha)
        if beta:
            data["beta"] = sample(t, *beta)
        self.monitor.record(t, data)
        return self.monitor.snapshot("24h", t)

    def reopen(self):
        self.monitor.close()
        self.monitor = dash.Monitor(self.config)

    def test_legacy_database(self):
        self.monitor.close()
        old = self.t - 3600
        with closing(sqlite3.connect(self.path)) as db, db:
            for table in ("samples", "hourly", "daily"):
                db.execute("DROP TABLE src_beta_" + table)
            db.execute("INSERT INTO hourly VALUES (?,?)", (dash.bucket(old, UTC), 123))
            db.execute("INSERT INTO daily VALUES (?,?)", (dash.bucket(old, UTC, True), 123))
            db.execute("INSERT INTO meta VALUES ('monitoring_began',?)", (str(old),))
            db.execute(
                "INSERT INTO meta VALUES ('baseline',?)",
                (json.dumps({"ts": self.t - 2, "bytes": 500}),),
            )
        self.monitor = dash.Monitor(self.config)
        d = self.read(0, (507,), (8000,))
        row = d["points"][-2]
        self.assertEqual((row["alpha"], row["beta"], row["combined"]), (123, None, 123))
        self.assertEqual(d["began"], {"alpha": old, "beta": self.t})
        self.assertEqual(d["totals"]["combined"]["year"], 130)
        self.assertIsNone(d["totals"]["beta"]["year"])
        self.assertEqual(dash.api(d, "/api/telemetry", "alpha")["bytes"], 507)
        self.assertEqual(dash.api(d, "/api/history", "alpha")["totals"]["year"], 130)

    def test_independent_bases_sums_and_restart(self):
        self.read(0, (300, 6), (200, 12))
        d = self.read(2, (310, 6, 62), (242, 30, 62))
        self.assertEqual(d["current"]["combined"]["rate"], 26)
        self.assertEqual(d["current"]["beta"]["listingRate"], 9)
        self.assertEqual(d["points"][-1]["combined"], 52)
        self.reopen()
        d = self.read(4, (410, 7, 64), (342, 34, 64))
        self.assertEqual(d["totals"]["combined"]["year"], 252)
        self.reopen()
        self.assertEqual(self.monitor.snapshot("1y")["totals"]["combined"]["year"], 252)

    def test_reset_outage_and_gap(self):
        self.read(0, (300,), (200,))
        d = self.read(2, (3,), (450, 1, 1))
        self.assertIsNone(d["current"]["combined"]["rate"])
        d = self.read(4, (5, 0, 62))
        self.assertEqual(d["current"]["combined"]["status"], "partial")
        self.assertEqual(d["current"]["combined"]["bytes"], 5)
        self.assertIsNone(d["current"]["beta"]["rate"])
        self.assertEqual(self.read(6)["current"]["combined"]["status"], "stale")
        d = self.read(18, (550, 300, 76), (700, 30, 17))
        self.assertEqual(d["totals"]["combined"]["year"], 2)
        self.assertIsNone(d["current"]["combined"]["rate"])

    def test_listing_only_and_csv(self):
        self.read(0, (50, 3), (0, 5))
        d = self.read(2, (50, 3, 62), (0, 12, 62))
        self.assertEqual(d["current"]["combined"]["rate"], 0)
        self.assertEqual(d["current"]["combined"]["listingRate"], 3.5)
        self.assertEqual(d["totals"]["combined"]["year"], 0)
        live = self.monitor.snapshot("live")
        rows = list(csv.reader(io.StringIO(dash.export_csv(live, "all").decode())))
        self.assertEqual(rows[-1][2:], ["0", "0", "0"])
        self.assertEqual(rows[1][2:], ["", "", ""])
        self.assertEqual(len(dash.export_csv(live, "beta").splitlines()), 3)
        for period, length in dash.RANGES.items():
            p = self.monitor.snapshot(period)
            self.assertEqual(len(p["points"]), length)
            if period != "live":
                self.assertEqual(len(dash.export_csv(p, "all").splitlines()), length + 1)

    def test_old_snapshot_and_unknown_fields(self):
        self.monitor.record(self.t, {"beta": sample(self.t - 10)})
        self.assertEqual(self.monitor.current["beta"]["status"], "stale")
        self.assertNotIn("name", metrics.validate(dict(sample(1), name="private")))
        with self.assertRaises(ValueError):
            metrics.validate(sample(1, size=-1))
        with self.assertRaises(ValueError):
            metrics.validate(sample(float("nan")))

    def test_rc_response_filtered_and_unavailable_channel(self):
        stats = {
            "bytes": 13,
            "listed": 42,
            "errors": 2,
            "elapsedTime": 20.5,
            "transferring": [{"name": "secret"}],
            "lastError": "private",
        }
        with patch("rclonemeter.metrics.http.client.HTTPConnection") as client:
            response = client.return_value.getresponse.return_value
            response.status = 200
            response.read.return_value = json.dumps(stats).encode()
            with patch("rclonemeter.metrics.Path.read_bytes", side_effect=OSError):
                dash.collect(self.monitor)
        result = self.monitor.snapshot("live")
        self.assertEqual(result["current"]["alpha"]["transfers"], 1)
        self.assertEqual(result["current"]["combined"]["status"], "partial")
        for word in ("private", "secret", "lastError", "transferring"):
            self.assertNotIn(word, json.dumps(result))

    def test_daily_split_at_utc_midnight(self):
        self.t = int(dash.datetime.now(UTC).replace(hour=0, minute=0, second=0).timestamp()) - 4
        self.read(0, (20,), (0,))
        self.read(2, (25, 0, 62), (5, 2, 62))
        d = self.read(4, (35, 0, 64), (10, 2, 64))
        self.assertEqual(d["totals"]["combined"]["today"], 15)
        self.assertEqual(d["totals"]["combined"]["year"], 25)
