package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func testConfig(t *testing.T) config {
	t.Helper()
	c := config{Sources: []source{{ID: "alpha", Label: "Archive", URL: "http://localhost:5572"}, {ID: "beta", Label: "Media", Socket: "local.sock"}}, Title: "Traffic", Timezone: "UTC", Host: "127.0.0.1", Port: 3030, Legacy: "alpha", Database: "history.sqlite3"}
	if err := c.validate(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	return c
}

func openTest(t *testing.T, c config) *monitor {
	t.Helper()
	m, err := newMonitor(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.store.db.Close() })
	return m
}

func update(t *testing.T, m *monitor, start time.Time, step int, a, b int64) snapshot {
	t.Helper()
	now := start.Add(time.Duration(step) * time.Second)
	v := map[string]reading{}
	for id, n := range map[string]int64{"alpha": a, "beta": b} {
		if n >= 0 {
			v[id] = reading{At: seconds(now), Bytes: n, Listed: int64(step) * 5, Uptime: 100 + float64(step)}
		}
	}
	if err := m.record(now, v); err != nil {
		t.Fatal(err)
	}
	s, _ := m.snapshot("24h")
	return s
}
func TestPersistence(t *testing.T) {
	c := testConfig(t)
	m := openTest(t, c)
	start := time.Date(2026, 1, 1, 23, 59, 56, 0, time.UTC)
	first := update(t, m, start, 0, 300, 200)
	if first.Current["alpha"].Rate != nil {
		t.Fatal("initial rate")
	}
	s := update(t, m, start, 2, 310, 242)
	if *s.Current["combined"].Rate != 26 || *s.Current["alpha"].Listing != 5 || *s.Totals["combined"].Today != 52 {
		t.Fatal("incorrect rate or total")
	}
	m.store.db.Close()
	c.Sources[0], c.Sources[1] = c.Sources[1], c.Sources[0]
	m = openTest(t, c)
	after := update(t, m, start, 4, 410, 342)
	if *after.Totals["alpha"].Today != 100 || *after.Totals["combined"].Year != 252 || *after.Totals["beta"].Year != 142 {
		t.Fatal("lost baseline or wrong day")
	}
	if *after.Points[22].Values["combined"] != 52 || *after.Points[23].Values["combined"] != 200 {
		t.Fatal("wrong hourly split")
	}
	c.Legacy = "beta"
	if _, err := newMonitor(c); err == nil {
		t.Fatal("legacy owner changed")
	}
}

func TestPythonHistory(t *testing.T) {
	c := testConfig(t)
	db, err := sql.Open("sqlite", c.Database)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE meta(key TEXT PRIMARY KEY,value TEXT);
 INSERT INTO meta VALUES('monitoring_began','100.0'),('baseline','{"ts": 3599, "bytes": 1000}');
 CREATE TABLE hourly(bucket TEXT PRIMARY KEY,bytes INTEGER NOT NULL);
 INSERT INTO hourly VALUES('1970-01-01T00:00:00+00:00',123);
 CREATE TABLE daily(bucket TEXT PRIMARY KEY,bytes INTEGER NOT NULL);
 INSERT INTO daily VALUES('1970-01-01',123);`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	m := openTest(t, c)
	s := update(t, m, time.Unix(3601, 0), 0, 1007, 9000)
	if *s.Began["alpha"] != 100 || *s.Totals["combined"].Year != 130 || s.Totals["beta"].Year != nil || *s.Points[22].Values["alpha"] != 123 {
		t.Fatal("history migration")
	}
}

func TestOutageResetAndZero(t *testing.T) {
	m := openTest(t, testConfig(t))
	start := time.Now()
	update(t, m, start, 0, 100, 100)
	a := update(t, m, start, 2, 100, -1)
	if a.Current["combined"].State != "partial" || a.Current["beta"].Rate != nil || *a.Current["combined"].Rate != 0 || *a.Totals["alpha"].Year != 0 {
		t.Fatal("missing vs zero")
	}
	b := update(t, m, start, 4, 1, 0)
	if b.Current["combined"].Rate != nil {
		t.Fatal("reset counted")
	}
	if update(t, m, start, 6, -1, -1).Current["combined"].State != "stale" {
		t.Fatal("expected stale")
	}
	d := update(t, m, start, 20, 400, 500)
	if d.Current["combined"].Rate != nil || *d.Totals["combined"].Year != 0 {
		t.Fatal("unobserved interval counted")
	}
	if difference(&baseline{TS: 1, Uptime: ptr(100.)}, reading{At: 3, Bytes: 99, Uptime: 1}).Rate != nil {
		t.Fatal("restart counted")
	}
}

func TestSources(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/core/stats" {
			t.Error("unexpected RC request")
		}
		u, p, ok := r.BasicAuth()
		if !ok || u != "user" || p != "example" {
			t.Error("missing auth")
		}
		w.Write([]byte(`{"bytes":50,"listed":4,"errors":0,"elapsedTime":2.5,"transferring":[{"name":"sensitive"}],"lastError":"private"}`))
	})
	t.Setenv("TEST_RC", "user:example")
	server := httptest.NewServer(handler)
	defer server.Close()
	sources := []source{{URL: server.URL, AuthEnv: "TEST_RC"}}
	if runtime.GOOS != "windows" {
		sock := filepath.Join(t.TempDir(), "rc")
		l, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		unix := &http.Server{Handler: handler}
		go unix.Serve(l)
		defer unix.Close()
		sources = append(sources, source{Socket: sock, AuthEnv: "TEST_RC"})
	}
	for _, s := range sources {
		c := newCollector(s)
		r, err := c.read(context.Background())
		c.client.CloseIdleConnections()
		if err != nil || r.Transfers != 1 || r.Bytes != 50 {
			t.Fatalf("source: %v %#v", err, r)
		}
		p := filepath.Join(t.TempDir(), "stats")
		if err = writeSnapshot(p, r); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(p)
		var fields map[string]any
		if json.Unmarshal(raw, &fields) != nil || len(fields) != 6 {
			t.Fatal("unfiltered snapshot")
		}
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0640 {
			t.Fatal(info.Mode())
		}
		reader := newCollector(source{Snapshot: p})
		if got, err := reader.read(context.Background()); got != r || err != nil {
			t.Fatal("snapshot round trip")
		}
		r.At -= 10
		if err = writeSnapshot(p, r); err != nil {
			t.Fatal(err)
		}
		if _, err = reader.read(context.Background()); err == nil {
			t.Fatal("stale snapshot")
		}
	}
}

func TestInvalidSource(t *testing.T) {
	for _, id := range []string{"beta", "bad-id", "combined", "label", "t", "x;DROP", "all", "constructor"} {
		c := testConfig(t)
		c.Sources[0].ID = id
		c.Legacy = ""
		if c.validate(".") == nil {
			t.Error("accepted", id)
		}
	}
	c := testConfig(t)
	c.Sources[0].URL = "http://a:b@localhost"
	if c.validate(".") == nil {
		t.Fatal("credentials in URL")
	}
}
