import argparse
from pathlib import Path
from zoneinfo import ZoneInfoNotFoundError

from . import dashboard, metrics
from .config import Config


def main():
    parser = argparse.ArgumentParser(
        prog="rclonemeter", description="Read-only rclone traffic dashboard"
    )
    parser.add_argument("--version", action="version", version="%(prog)s 0.1.0")
    parser.add_argument(
        "--config", type=Path, default=Path("config.json"), help="JSON configuration"
    )
    parser.add_argument(
        "--check", action="store_true", help="Validate configuration and sample each source once"
    )
    export = parser.add_subparsers(dest="command").add_parser(
        "export", help="Export only counters from a private RC socket"
    )
    export.add_argument("--socket", required=True)
    export.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if args.command == "export":
        metrics.export(args.socket, args.output)
        return
    try:
        config = Config.load(args.config)
    except (OSError, ValueError, TypeError, KeyError, AttributeError, ZoneInfoNotFoundError) as exc:
        parser.error(
            f"Cannot load configuration ({type(exc).__name__}). Check the file, fields and timezone."
        )
    if args.check:
        values = dashboard.read_all(config)
        for s in config.sources:
            print(s.id, "ok" if s.id in values else "unavailable")
        return int(len(values) != len(config.sources))
    dashboard.serve(config)


if __name__ == "__main__":
    raise SystemExit(main())
