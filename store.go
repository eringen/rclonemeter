package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	_ "modernc.org/sqlite"
)

const hourLayout = "2006-01-02T15:00:00-07:00"

// Keep the original metadata keys and RFC3339 bucket labels, including +00:00.
type baseline struct {
	TS     float64  `json:"ts"`
	Bytes  int64    `json:"bytes"`
	Uptime *float64 `json:"uptime,omitempty"`
	Listed *int64   `json:"listed,omitempty"`
}

type logbook struct {
	prefix      string
	last        *baseline
	began       *float64
	hours, days map[string]int64
}

type store struct {
	db        *sql.DB
	zone      *time.Location
	books     map[string]*logbook
	lastPrune time.Time
}

func openStore(c config) (*store, error) {
	db, err := sql.Open("sqlite", c.Database)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &store{db: db, zone: c.zone, books: make(map[string]*logbook)}
	if err = s.init(c); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *store) init(c config) error {
	for _, stmt := range []string{"PRAGMA busy_timeout=5000", "PRAGMA journal_mode=WAL", "PRAGMA synchronous=NORMAL", "CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY,value TEXT)"} {
		if _, err := s.db.Exec(stmt); err != nil {
			return err
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for key, value := range map[string]string{"timezone": c.Timezone, "legacy_source": c.Legacy} {
		if _, err = tx.Exec("INSERT OR IGNORE INTO meta VALUES(?,?)", key, value); err != nil {
			return err
		}
		var stored string
		if err = tx.QueryRow("SELECT value FROM meta WHERE key=?", key).Scan(&stored); err != nil {
			return err
		}
		if stored != value {
			return fmt.Errorf("%s differs from recorded history", key)
		}
	}
	for _, source := range c.Sources {
		// SQL identifiers come only from the validated, unique configuration IDs.
		p := "src_" + source.ID + "_"
		if source.ID == c.Legacy {
			p = ""
		}
		b := &logbook{prefix: p, hours: map[string]int64{}, days: map[string]int64{}}
		s.books[source.ID] = b
		if _, err = tx.Exec("CREATE TABLE IF NOT EXISTS " + p + "samples(ts REAL PRIMARY KEY, bytes INTEGER NOT NULL)"); err != nil {
			return err
		}
		for name, index := range map[string]map[string]int64{"hourly": b.hours, "daily": b.days} {
			table := p + name
			if _, err = tx.Exec("CREATE TABLE IF NOT EXISTS " + table + "(bucket TEXT PRIMARY KEY, bytes INTEGER NOT NULL)"); err != nil {
				return err
			}
			if err = loadBuckets(tx, table, index); err != nil {
				return err
			}
		}
		for key, dst := range map[string]any{"baseline": &b.last, "monitoring_began": &b.began} {
			var raw string
			err = tx.QueryRow("SELECT value FROM meta WHERE key=?", p+key).Scan(&raw)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return err
			}
			if err = json.Unmarshal([]byte(raw), dst); err != nil {
				return fmt.Errorf("invalid stored %s for %s", key, source.ID)
			}
		}
	}
	return tx.Commit()
}

func loadBuckets(tx *sql.Tx, table string, index map[string]int64) error {
	rows, err := tx.Query("SELECT bucket,bytes FROM " + table)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var n int64
		if err = rows.Scan(&k, &n); err != nil {
			return err
		}
		index[k] = n
	}
	return rows.Err()
}

type addition struct {
	id        string
	last      baseline
	point     delta
	hour, day string
}

// Commit all sources together. Publish the new baselines and chart data only
// after the transaction succeeds, including on shutdown or a transient failure.
func (s *store) record(now time.Time, samples map[string]reading) (map[string]delta, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var changes []addition
	for id, r := range samples {
		b := s.books[id]
		local := timestamp(r.At).In(s.zone)
		a := addition{id, baseline{r.At, r.Bytes, &r.Uptime, &r.Listed}, difference(b.last, r), local.Format(hourLayout), local.Format(time.DateOnly)}
		if b.began == nil {
			if _, err = tx.Exec("INSERT OR REPLACE INTO meta VALUES(?,?)", b.prefix+"monitoring_began", strconv.FormatFloat(r.At, 'f', -1, 64)); err != nil {
				return nil, err
			}
		}
		raw, err := json.Marshal(a.last)
		if err != nil {
			return nil, err
		}
		if _, err = tx.Exec("INSERT OR REPLACE INTO meta VALUES(?,?)", b.prefix+"baseline", string(raw)); err != nil {
			return nil, err
		}
		if a.point.Bytes != nil {
			res, err := tx.Exec("INSERT OR IGNORE INTO "+b.prefix+"samples VALUES(?,?)", r.At, *a.point.Bytes)
			if err != nil {
				return nil, err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return nil, err
			}
			if n == 0 {
				continue
			}
			for table, key := range map[string]string{"hourly": a.hour, "daily": a.day} {
				if _, err = tx.Exec("INSERT INTO "+b.prefix+table+" VALUES(?,?) ON CONFLICT(bucket) DO UPDATE SET bytes=bytes+excluded.bytes", key, *a.point.Bytes); err != nil {
					return nil, err
				}
			}
		}
		changes = append(changes, a)
	}
	prune := now.Sub(s.lastPrune) >= time.Hour
	hourCutoff := now.In(s.zone).AddDate(0, 0, -35).Format(hourLayout)
	dayCutoff := now.In(s.zone).AddDate(0, 0, -410).Format(time.DateOnly)
	if prune {
		for _, b := range s.books {
			for table, cutoff := range map[string]any{"samples WHERE ts": seconds(now.Add(-8 * 24 * time.Hour)), "hourly WHERE bucket": hourCutoff, "daily WHERE bucket": dayCutoff} {
				if _, err = tx.Exec("DELETE FROM "+b.prefix+table+" < ?", cutoff); err != nil {
					return nil, err
				}
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if prune {
		s.lastPrune = now
		for _, b := range s.books {
			for k := range b.hours {
				if k < hourCutoff {
					delete(b.hours, k)
				}
			}
			for k := range b.days {
				if k < dayCutoff {
					delete(b.days, k)
				}
			}
		}
	}
	points := make(map[string]delta, len(changes))
	for _, a := range changes {
		b := s.books[a.id]
		b.last = &a.last
		if b.began == nil {
			b.began = &a.last.TS
		}
		points[a.id] = a.point
		if a.point.Bytes != nil {
			b.hours[a.hour] += *a.point.Bytes
			b.days[a.day] += *a.point.Bytes
		}
	}
	return points, nil
}
