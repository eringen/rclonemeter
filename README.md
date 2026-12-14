# rclonemeter

A self-hosted traffic dashboard for one or more [rclone](https://rclone.org/) processes.
See which mount is moving data, which is listing directories, and how many bytes
each transferred today. Compare sources over time or export their activity to CSV.

![Two sample sources and their combined traffic in rclonemeter](docs/dashboard.png)

*Example dashboard with simulated data. The Media source is listing entries at 0 B/s.*

## Quick start

You need Python 3.10 or newer, an IANA time zone database and at least one
running rclone process with [Remote Control (RC)](https://rclone.org/rc/)
enabled. The dashboard uses the Python standard library and bundled web assets.

```sh
git clone https://github.com/eringen/rclonemeter.git
cd rclonemeter
cp example.json config.json
python3 -m rclonemeter --check
python3 -m rclonemeter
```

The example expects an existing RC listener on `127.0.0.1:5572`. Edit the URL
or configure authentication before running the check if your setup differs.
Open [the dashboard](http://127.0.0.1:3030/) and allow two samples for rates.
History starts with the first observation. Keep the process running to collect data.

To install the command in a virtual environment, run `python3 -m pip install .`
inside that environment. You can then use `rclonemeter --config /path/to/config.json`
from any directory. Install system time zone data or the Python `tzdata` package
if Python cannot find your time zone.

## Configure sources

One source represents one rclone process. Each process should have a distinct
RC endpoint. Reusing an endpoint under two IDs will count the same bytes twice.
Here is a two-source configuration for a local network service and a Unix socket.

```json
{
  "title": "Storage traffic",
  "host": "127.0.0.1",
  "port": 3030,
  "timezone": "UTC",
  "database": "history.sqlite3",
  "sources": [
    {
      "id": "archive",
      "label": "Archive",
      "url": "http://127.0.0.1:5572",
      "auth_env": "ARCHIVE_RC_AUTH"
    },
    {
      "id": "media",
      "label": "Media",
      "socket": "/run/rclone/media.sock"
    }
  ]
}
```

- Use 1–32 unique IDs. Start with a lowercase letter and use lowercase letters,
  digits and underscores, up to 32 characters. The IDs `t`, `label`, `all`,
  `combined` and `constructor` are reserved. Keep IDs stable when renaming or
  reordering sources. Labels and the dashboard title are visible to viewers.
- Choose exactly one of `url`, `socket` or `snapshot`. The URL is the HTTP or
  HTTPS base address, including any RC prefix. The collector appends
  `/core/stats`. Relative file paths resolve from the configuration directory.
  Create the database directory first and give the service write access.
- For HTTP Basic authentication, set the variable named by `auth_env` to
  `username:password` through your service manager or secret store. Omit
  `auth_env` when the endpoint uses local socket permissions alone.
- Choose the time zone before the first run. Use a new database to change it.
  Run one writer per database. Use SQLite's backup API or `.backup` command
  for a consistent copy while the process is running.

### Keep the control interface private

The dashboard only requests [core/stats](https://rclone.org/rc/#core-stats).
An RC endpoint can also control rclone. Keep RC private, use authentication
where appropriate and use HTTPS for remote endpoints. Never put secrets in
the URL or a public configuration. The web server has no built-in login.
It binds to loopback by default. Use an authenticated reverse proxy with TLS
at the site root if you need access beyond your machine.

To keep socket privileges out of the web process, run this separate command
under an account with access to the RC socket. Choose a trusted output directory
writable only by that exporter. Grant the dashboard group read access to
the directory and file.

```sh
rclonemeter export --socket /run/rclone/media.sock --output /run/meter/media.json
```

Configure the corresponding source as
`{"id":"media","snapshot":"/run/meter/media.json"}`. The exporter replaces a
mode-0640 file once per second. It publishes only numeric counters. After
five seconds without a fresh reading the dashboard marks the source offline.

## Read the graphs

- **Live** shows up to ten minutes of transfer rates. Each card also shows the
  recent listing rate. Listings include repeated visits to the same entries.
  They can increase even when no file contents are being transferred.
- **24h, 7d and 30d** show hourly byte totals. **1y** shows daily totals.
  The current interval is included. Use the pointer or arrow keys on a chart
  to inspect an interval. Grey hatching indicates missing observations.
- **Combined** adds the available readings from all configured sources. A
  missing source makes the live total partial. Before a source was added,
  combined history includes only the sources already observed.
- The monitor samples about every two seconds. It applies counter differences
  independently, skipping resets and gaps over ten seconds. Mount totals cover
  the current process lifetime, including activity before monitoring began.
  History stores only observed changes. These counters measure rclone file
  traffic. They cannot tell you your network provider's total or identify
  the client responsible for a read.
- SQLite retains raw deltas for eight days, hourly totals for 35 days and daily
  totals for 410 days. Writes are batched about every ten seconds. An abrupt
  shutdown can lose the last batch. The live graph is held in memory.

## HTTP API

All routes use GET. Time ranges are `live`, `24h`, `7d`, `30d` and `1y`.
Use a configured source ID or `combined`. Omitting the source selects the first.

| Route | Result |
| --- | --- |
| `/api/dashboard?range=24h` | All sources, live series, interval totals and coverage |
| `/api/telemetry?source=archive` | Latest counters, live rates and sample times |
| `/api/history?source=combined&range=7d` | Recorded byte totals by interval |
| `/api/history.csv?source=all&range=30d` | CSV with one column per source and a combined column |

CSV uses bytes per interval and includes UTC epoch seconds and a local interval
label. Unavailable values are blank in CSV and null in JSON. A measured zero
means no bytes were transferred during the observation.

## Development

Run `python3 -m unittest discover -v` from the checkout. Tests use temporary
databases, local HTTP servers and a Unix socket where available. They do not
need a cloud account.

[MIT license](LICENSE)
