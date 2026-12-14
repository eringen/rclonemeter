package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func get(t *testing.T, h http.Handler, path string, want int) string {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	if w.Code != want || w.Body.Len() == 0 {
		t.Fatalf("%s: %d, %d bytes", path, w.Code, w.Body.Len())
	}
	for _, private := range []string{"local.sock", "localhost:5572", "auth_env"} {
		if strings.Contains(w.Body.String(), private) {
			t.Errorf("leaked config on %s", path)
		}
	}
	return w.Body.String()
}

func TestWeb(t *testing.T) {
	c := testConfig(t)
	c.Sources[0].Label = "<img src=x>"
	m := openTest(t, c)
	start := time.Unix(12345, 0)
	update(t, m, start, 0, 100, 200)
	update(t, m, start, 2, 100, 210)
	h := m.routes()
	body := get(t, h, "/", 200)
	for _, want := range []string{"&lt;img src=x&gt;", "meters ws: /ws", "series ws: /ws", "morph-ignore", "card-alpha", "plot-beta"} {
		if !strings.Contains(body, want) {
			t.Error("missing", want)
		}
	}
	for _, path := range []string{"/icon.svg", "/style.css", "/charts.js", "/talkdom/talkdom.min.js", "/talkdom/talkdom-ws.min.js"} {
		get(t, h, path, 200)
	}
	for _, path := range []string{"/config.json", "/core/stats", "/web/index.html"} {
		get(t, h, path, 404)
	}
	for _, path := range []string{"/updates?range=typo", "/api/history?source=all", "/api/history?range=typo", "/api/telemetry?source=typo"} {
		get(t, h, path, 400)
	}
	for period, n := range periods {
		var s struct {
			Current map[string]status
			Points  []json.RawMessage
		}
		if err := json.Unmarshal([]byte(get(t, h, "/api/dashboard?range="+period, 200)), &s); err != nil || len(s.Points) != n || *s.Current[combinedID].Bytes != 310 {
			t.Fatalf("bad dashboard %s: %v", period, err)
		}
		rows, err := csv.NewReader(strings.NewReader(get(t, h, "/api/history.csv?source=all&range="+period, 200))).ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		if period == "live" {
			n = 2
		}
		if len(rows) != n+1 || strings.Join(rows[0][2:], ",") != "alpha_bytes,beta_bytes,combined_bytes" || strings.Join(rows[1][2:], ",") != ",," || strings.Join(rows[n][2:], ",") != "0,10,10" {
			t.Errorf("incorrect CSV for %s", period)
		}
	}
	for path, want := range map[string]string{"/api/telemetry": "\"bytes\":100", "/api/history?source=combined&range=7d": "\"year\":10"} {
		body := get(t, h, path, 200)
		if !json.Valid([]byte(body)) || !strings.Contains(body, want) {
			t.Errorf("unexpected response for %s", path)
		}
	}
	var batch []envelope
	if err := json.Unmarshal([]byte(get(t, h, "/updates?range=1y", 200)), &batch); err != nil {
		t.Fatal(err)
	}
	checkBatch(t, batch, "1y", 2, 365, false)
}

func checkBatch(t *testing.T, batch []envelope, period string, live, points int, incr bool) {
	t.Helper()
	if len(batch) != 2 || batch[0].Op != "morph" || batch[0].Receiver != "meters" || !strings.Contains(batch[0].Content, "morph-ignore") || batch[1].Op != "text" || batch[1].Receiver != "series" {
		t.Fatal("incorrect TalkDOM receivers")
	}
	var chart struct {
		Range        string
		Incremental  bool
		Live, Points []json.RawMessage
	}
	if err := json.Unmarshal([]byte(batch[1].Content), &chart); err != nil {
		t.Fatal(err)
	}
	if chart.Range != period || chart.Incremental != incr || len(chart.Live) != live || len(chart.Points) != points {
		t.Errorf("got %s live=%d points=%d incremental=%v", chart.Range, len(chart.Live), len(chart.Points), chart.Incremental)
	}
}

func TestWebSocket(t *testing.T) {
	m := openTest(t, testConfig(t))
	start := time.Date(2026, 2, 3, 1, 59, 56, 0, time.UTC)
	update(t, m, start, 0, 100, 200)
	srv := httptest.NewServer(m.routes())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	if conn, res, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"https://other.invalid"}}}); err == nil || res == nil || res.StatusCode != http.StatusForbidden {
		if conn != nil {
			conn.CloseNow()
		}
		t.Fatalf("unexpected cross-origin result: %v", err)
	}
	dial := func() *websocket.Conn {
		c, _, err := websocket.Dial(ctx, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		c.SetReadLimit(1 << 20)
		t.Cleanup(func() { c.CloseNow() })
		return c
	}
	send := func(c *websocket.Conn, period string) {
		if err := wsjson.Write(ctx, c, map[string]string{"range": period}); err != nil {
			t.Fatal(err)
		}
	}
	read := func(c *websocket.Conn) []envelope {
		batch := make([]envelope, 2)
		for i := range batch {
			if err := wsjson.Read(ctx, c, &batch[i]); err != nil {
				t.Fatal(err)
			}
		}
		return batch
	}
	a, b := dial(), dial()
	send(a, "24h")
	send(b, "live")
	checkBatch(t, read(a), "24h", 1, 24, false)
	checkBatch(t, read(b), "live", 1, 0, false)
	update(t, m, start, 2, 120, 205)
	checkBatch(t, read(a), "24h", 1, 1, true)
	checkBatch(t, read(b), "live", 1, 0, true)
	send(a, "7d")
	checkBatch(t, read(a), "7d", 2, 168, false)
	update(t, m, start, 4, 130, 210)
	checkBatch(t, read(a), "7d", 3, 168, false)
	checkBatch(t, read(b), "live", 1, 0, true)
	send(a, "unknown")
	if _, _, err := a.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Errorf("bad range: %v", err)
	}
	fresh := dial()
	send(fresh, "7d")
	checkBatch(t, read(fresh), "7d", 3, 168, false)
}

func TestCheckCommand(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"sources":[{"id":"archive","snapshot":"stats.json"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--config", path, "--check"}
	if run(t.Context(), args) == nil {
		t.Fatal("missing source passed check")
	}
	if err := writeSnapshot(filepath.Join(dir, "stats.json"), reading{At: seconds(time.Now())}); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "history.sqlite3")); !os.IsNotExist(err) {
		t.Fatal("check wrote to history")
	}
}

func TestIPv4Listener(t *testing.T) {
	ln, err := listen("0.0.0.0", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if ln.Addr().(*net.TCPAddr).IP.To4() == nil {
		t.Fatal("IPv4 wildcard was widened to IPv6")
	}
}
