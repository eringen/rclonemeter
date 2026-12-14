"""Resolve trusted configuration once. Only public labels go to clients."""

import json
import re
from dataclasses import dataclass
from pathlib import Path
from urllib.parse import urlsplit
from zoneinfo import ZoneInfo


@dataclass(frozen=True)
class Source:
    id: str
    label: str
    url: str = ""
    socket: str = ""
    snapshot: str = ""
    auth_env: str = ""

    def __post_init__(self):
        if not re.fullmatch(r"[a-z][a-z0-9_]{0,31}", self.id) or self.id in (
            "all",
            "combined",
            "t",
            "label",
            "constructor",
        ):
            raise ValueError("Invalid or reserved source id")
        if not self.label.strip() or len(self.label) > 48:
            raise ValueError("Choose a label of 1–48 characters")
        if sum(bool(item) for item in (self.url, self.socket, self.snapshot)) != 1:
            raise ValueError("Specify one of url, socket or snapshot per source")
        if self.url:
            u = urlsplit(self.url)
            if (
                u.scheme not in ("https", "http")
                or not u.hostname
                or u.username is not None
                or u.query
                or u.fragment
                or u.port == 0
            ):
                raise ValueError("Use an HTTP(S) endpoint without credentials, query or fragment")
        if self.auth_env and (
            self.snapshot or not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", self.auth_env)
        ):
            raise ValueError("Invalid auth_env")


@dataclass(frozen=True)
class Config:
    sources: tuple[Source, ...]
    title: str = "Rclone traffic"
    host: str = "127.0.0.1"
    port: int = 3030
    database: str = "history.sqlite3"
    timezone: str = "UTC"
    legacy_source: str = ""

    def __post_init__(self):
        keys = {s.id for s in self.sources}
        if not 1 <= len(keys) <= 32 or len(keys) != len(self.sources):
            raise ValueError("Use 1–32 unique source IDs")
        if self.legacy_source and self.legacy_source not in keys:
            raise ValueError("Unknown legacy source")
        if type(self.port) is not int or not 1 <= self.port <= 65535 or not self.host:
            raise ValueError("Invalid listen address")
        if not self.title.strip() or len(self.title) > 64 or not self.database:
            raise ValueError("Invalid title or database location")
        ZoneInfo(self.timezone)

    @classmethod
    def load(cls, path):
        path = Path(path).resolve()
        data = json.loads(path.read_bytes())
        sources = []
        for spec in data.pop("sources"):
            spec.setdefault("label", spec["id"])
            for key in ("socket", "snapshot"):
                if key in spec:
                    spec[key] = str(path.parent / spec[key])
            sources.append(Source(**spec))
        data["database"] = str(path.parent / data.get("database", "history.sqlite3"))
        return cls(sources=tuple(sources), **data)
