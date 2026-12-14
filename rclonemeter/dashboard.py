"""Read-only rclone traffic dashboard. Each rclone process has its own baseline."""

import csv
import io
import json
import signal
import sqlite3
import threading
import time
from collections import deque
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import parse_qs, urlsplit
from zoneinfo import ZoneInfo

from . import metrics

RANGES = {"live": 0, "24h": 24, "7d": 168, "30d": 720, "1y": 365}
POLL = 2
MAX_GAP = 10


def bucket(ts, zone, daily=False):
    local = datetime.fromtimestamp(ts, zone)
    if daily:
        return local.date().isoformat()
    return local.replace(minute=0, second=0, microsecond=0).isoformat()


def change(before, sample):
    if not before:
        return None, None
    dt = sample["at"] - before["at"]
    if not 0 < dt <= MAX_GAP:
        return None, None
    if "uptime" in before and abs(sample["uptime"] - before["uptime"] - dt) > 1:
        return None, None
    value = sample["bytes"] - before["bytes"]
    entries = sample["listed"] - before.get("listed", sample["listed"])
    if value < 0 or entries < 0:
        return None, None
    return value, entries if "listed" in before else None


def total(values):
    measured = [v for v in values if v is not None]
    return sum(measured) if measured else None


def combined(rows):
    good = [r for r in rows if r["status"] == "ok"]
    status = "ok" if len(good) == len(rows) else "partial" if good else "stale"
    result = {"status": status, "uptime": None, "at": min((r["at"] for r in good), default=None)}
    for key in ("bytes", "rate", "listingRate", "listed", "transfers", "errors"):
        result[key] = total(r[key] for r in good)
    return result


class Monitor:
    """One writer, short locked snapshots, one SQLite file for scheduled backups."""

    def prefix(self, name):
        # An explicitly chosen source can continue a prior single-source database.
        return "" if name == self.config.legacy_source else f"src_{name}_"

    def __init__(self, config):
        self.config = config
        self.sources = tuple(s.id for s in config.sources)
        self.zone = ZoneInfo(config.timezone)
        path = config.database
        self.lock = threading.Lock()
        self.db = db = sqlite3.connect(path, check_same_thread=False)
        db.execute("PRAGMA journal_mode=WAL")
        db.execute("PRAGMA synchronous=NORMAL")
        db.execute("CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY,value TEXT)")
        self.current = {}
        self.previous = {}
        self.began = {}
        self.live = deque(maxlen=301)
        self.pending = []
        self.last_flush = time.monotonic()
        meta = dict(db.execute("SELECT key,value FROM meta"))
        for setting, value in (
            ("legacy_source", config.legacy_source),
            ("timezone", config.timezone),
        ):
            if setting in meta and meta[setting] != value:
                db.close()
                raise ValueError(f"Changing {setting} would reinterpret recorded history")
            db.execute("INSERT OR IGNORE INTO meta VALUES(?,?)", (setting, value))
        db.commit()
        for name in self.sources:
            p = self.prefix(name)
            db.execute(
                f"CREATE TABLE IF NOT EXISTS {p}samples(ts REAL PRIMARY KEY, bytes INTEGER NOT NULL)"
            )
            for table in ("hourly", "daily"):
                db.execute(
                    f"CREATE TABLE IF NOT EXISTS {p}{table}(bucket TEXT PRIMARY KEY, bytes INTEGER NOT NULL)"
                )
            self.began[name] = (
                float(meta[p + "monitoring_began"]) if p + "monitoring_began" in meta else None
            )
            old = json.loads(meta.get(p + "baseline", "null"))
            if old:
                old["at"] = old.pop("ts")
            self.previous[name] = old
        db.commit()

    def record(self, now, readings):
        with self.lock:
            frame = {"t": now}
            for name in self.sources:
                sample = readings.get(name)
                before = self.previous[name]
                point = {"bytes": None, "rate": None, "listingRate": None}
                if not sample or not -1 <= now - sample["at"] <= 5:
                    self.current[name] = dict(
                        status="stale",
                        at=before["at"] if before else None,
                        uptime=None,
                        listed=None,
                        transfers=None,
                        errors=None,
                        **point,
                    )
                else:
                    delta, listings = change(before, sample)
                    dt = sample["at"] - before["at"] if before else 0
                    if delta is not None:
                        self.pending.append((name, sample["at"], delta))
                        point.update(bytes=delta, rate=delta / dt)
                        if listings is not None:
                            point["listingRate"] = listings / dt
                    self.current[name] = dict(
                        sample, status="ok", rate=point["rate"], listingRate=point["listingRate"]
                    )
                    self.previous[name] = sample
                    if self.began[name] is None:
                        self.began[name] = sample["at"]
                frame[name] = point
            self.current["combined"] = combined([self.current[k] for k in self.sources])
            frame["combined"] = {k: total(frame[s][k] for s in self.sources) for k in point}
            self.live.append(frame)
            if time.monotonic() - self.last_flush >= 10:
                self._flush(now)

    def _flush(self, now):
        with self.db:
            for name, ts, delta in self.pending:
                p = self.prefix(name)
                row = self.db.execute(f"INSERT OR IGNORE INTO {p}samples VALUES(?,?)", (ts, delta))
                if not row.rowcount:
                    continue
                for table in ("hourly", "daily"):
                    self.db.execute(
                        f"INSERT INTO {p}{table} VALUES(?,?) "
                        "ON CONFLICT(bucket) DO UPDATE SET bytes=bytes+excluded.bytes",
                        (bucket(ts, self.zone, table == "daily"), delta),
                    )
            for name in self.sources:
                p = self.prefix(name)
                if self.previous[name]:
                    last = self.previous[name].copy()
                    last["ts"] = last.pop("at")
                    self.db.executemany(
                        "INSERT OR REPLACE INTO meta VALUES(?,?)",
                        [
                            (p + "baseline", json.dumps(last)),
                            (p + "monitoring_began", str(self.began[name])),
                        ],
                    )
                self.db.execute(f"DELETE FROM {p}samples WHERE ts<?", (now - 8 * 86400,))
                self.db.execute(
                    f"DELETE FROM {p}hourly WHERE bucket<?", (bucket(now - 35 * 86400, self.zone),)
                )
                self.db.execute(
                    f"DELETE FROM {p}daily WHERE bucket<?",
                    (bucket(now - 410 * 86400, self.zone, True),),
                )
        self.pending.clear()
        self.last_flush = time.monotonic()

    def close(self):
        with self.lock:
            self._flush(time.time())
            self.db.close()

    def snapshot(self, period, now=None):
        now = time.time() if now is None else now
        with self.lock:
            daily = period == "1y"
            table = "daily" if daily else "hourly"
            local = datetime.fromtimestamp(now, self.zone)
            today = local.date().isoformat()
            start = (local.date() - timedelta(days=364)).isoformat()
            end = local.replace(minute=0, second=0, microsecond=0)
            if daily:
                end = end.replace(hour=0)
            slots = [
                (end - timedelta(days=i)).timestamp() if daily else end.timestamp() - i * 3600
                for i in reversed(range(RANGES[period]))
            ]
            dates = [bucket(t, self.zone, daily) for t in slots]
            totals, history = {}, {}
            for name in self.sources:
                p = self.prefix(name)
                sums = dict(
                    self.db.execute(f"SELECT bucket,bytes FROM {p}daily WHERE bucket>=?", (start,))
                )
                rows = (
                    dict(
                        self.db.execute(
                            f"SELECT bucket,bytes FROM {p}{table} WHERE bucket>=?", (dates[0],)
                        )
                    )
                    if dates
                    else {}
                )
                for source, ts, value in self.pending:
                    if source != name:
                        continue
                    day = bucket(ts, self.zone, True)
                    sums[day] = sums.get(day, 0) + value
                    key = bucket(ts, self.zone, daily)
                    rows[key] = rows.get(key, 0) + value
                history[name] = rows
                totals[name] = {
                    "today": sums.get(today),
                    "month": total(v for k, v in sums.items() if k[:7] == today[:7]),
                    "year": total(sums.values()),
                }
            totals["combined"] = {
                k: total(totals[s][k] for s in self.sources) for k in totals[self.sources[0]]
            }
            points = []
            for t, key in zip(slots, dates):
                row = {s: history[s].get(key) for s in self.sources}
                points.append(dict(row, t=t, label=key, combined=total(row.values())))
            return {
                "range": period,
                "points": points,
                "totals": totals,
                "live": list(self.live),
                "title": self.config.title,
                "timezone": self.config.timezone,
                "sources": [{"id": s.id, "label": s.label} for s in self.config.sources],
                "current": self.current.copy(),
                "began": self.began.copy(),
                "time": now,
            }


def series(snapshot, source):
    if snapshot["range"] == "live":
        return [
            dict(
                point[source],
                t=point["t"],
                label=datetime.fromtimestamp(
                    point["t"], ZoneInfo(snapshot["timezone"])
                ).isoformat(),
            )
            for point in snapshot["live"]
        ]
    return [{"t": p["t"], "label": p["label"], "bytes": p[source]} for p in snapshot["points"]]


def export_csv(snapshot, source):
    out = io.StringIO()
    writer = csv.writer(out)
    views = [s["id"] for s in snapshot["sources"]] + ["combined"]
    if source == "all":
        writer.writerow(["timestamp_utc", "local_interval", *[s + "_bytes" for s in views]])
        for point in snapshot["points"]:
            writer.writerow([point["t"], point["label"], *[point[s] for s in views]])
        for point in snapshot["live"] if snapshot["range"] == "live" else []:
            writer.writerow(
                [
                    point["t"],
                    datetime.fromtimestamp(point["t"], ZoneInfo(snapshot["timezone"])).isoformat(),
                    *[point[s]["bytes"] for s in views],
                ]
            )
    else:
        writer.writerow(["timestamp_utc", "local_interval", "bytes"])
        for p in series(snapshot, source):
            writer.writerow([p["t"], p["label"], p["bytes"]])
    return out.getvalue().encode()


def api(snapshot, endpoint, source):
    if endpoint == "/api/dashboard":
        return snapshot
    began = snapshot["began"].get(source)
    if source == "combined":
        began = min((t for t in snapshot["began"].values() if t is not None), default=None)
    if endpoint == "/api/telemetry":
        row = snapshot["current"][source]
        updated = (
            datetime.fromtimestamp(row["at"], ZoneInfo(snapshot["timezone"])).isoformat()
            if row["at"]
            else None
        )
        return dict(
            row,
            history=series(dict(snapshot, range="live"), source),
            statusText=row["status"],
            lastUpdate=updated,
            monitoringBegan=began,
        )
    return {
        "range": snapshot["range"],
        "points": series(snapshot, source),
        "totals": snapshot["totals"][source],
        "monitoringBegan": began,
    }


ASSETS = {
    "/": ("index.html", "text/html"),
    "/icon.svg": ("icon.svg", "image/svg+xml"),
    "/charts.js": ("charts.js", "text/javascript"),
    "/style.css": ("style.css", "text/css"),
}


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        url = urlsplit(self.path)
        query = parse_qs(url.query)
        period = query.get("range", ["live"])[0]
        sources = self.server.monitor.sources
        source = query.get("source", [sources[0]])[0]
        if url.path in ASSETS:
            name, mime = ASSETS[url.path]
            body = Path(__file__).with_name(name).read_bytes()
        elif url.path in ("/api/dashboard", "/api/history", "/api/history.csv", "/api/telemetry"):
            is_csv = url.path.endswith(".csv")
            if period not in RANGES or not (
                source in (*sources, "combined") or (is_csv and source == "all")
            ):
                return self.send_error(400)
            data = self.server.monitor.snapshot(period)
            if is_csv:
                body, mime = export_csv(data, source), "text/csv"
            else:
                mime = "application/json"
                body = json.dumps(
                    api(data, url.path, source), separators=(",", ":"), allow_nan=False
                ).encode()
        else:
            return self.send_error(404)
        self.send_response(200)
        self.send_header("Content-Type", mime + "; charset=utf-8")
        if mime == "text/csv":
            self.send_header(
                "Content-Disposition", f'attachment; filename="rclonemeter-{source}-{period}.csv"'
            )
        self.send_header("Cache-Control", "no-store")
        self.send_header("X-Content-Type-Options", "nosniff")
        self.send_header(
            "Content-Security-Policy",
            "default-src 'self'; object-src 'none'; frame-ancestors 'none'",
        )
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        try:
            self.wfile.write(body)
        except (BrokenPipeError, ConnectionResetError):
            pass

    def log_message(self, *_):
        pass


def read_all(config):
    def read(source):
        try:
            return metrics.fetch(source)
        except metrics.READ_ERRORS:
            return None

    with ThreadPoolExecutor(max_workers=len(config.sources)) as pool:
        return {
            s.id: sample
            for s, sample in zip(config.sources, pool.map(read, config.sources))
            if sample
        }


def collect(monitor):
    data = read_all(monitor.config)
    monitor.record(time.time(), data)


def serve(config):
    monitor = Monitor(config)
    stop = threading.Event()
    signal.signal(signal.SIGTERM, lambda *_: stop.set())
    collect(monitor)
    with ThreadingHTTPServer((config.host, config.port), Handler) as server:
        server.monitor = monitor
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            while not stop.wait(POLL):
                collect(monitor)
        finally:
            server.shutdown()
            monitor.close()
