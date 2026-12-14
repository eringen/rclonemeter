package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"strconv"
	"strings"

	"github.com/dustin/go-humanize"
)

//go:embed web/*.html web/*.css web/*.js web/*.svg web/talkdom/*.js
var assets embed.FS

var page = template.Must(template.ParseFS(assets, "web/index.html"))

type card struct {
	ID, Label, Class, Activity, State, Rate, Unit, Pace, Listed, Bytes, Transfers, Errors, Uptime string
	Alert, Combined                                                                               bool
}
type screen struct {
	Title, Zone, Grid, Plots string
	Cards                    []card
}

func units(n float64) (string, string) {
	names := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	i := 0
	for n >= 1024 && i < len(names)-1 {
		n /= 1024
		i++
	}
	return decimal(n, 2), names[i]
}

func decimal(n float64, digits int) string {
	return strings.TrimRight(strings.TrimRight(strconv.FormatFloat(n, 'f', digits, 64), "0"), ".")
}

func count(n *int64) string {
	if n == nil {
		return "—"
	}
	return humanize.Comma(*n)
}

func makeCard(s snapshot, source displaySource, index int) card {
	st := s.Current[source.ID]
	c := card{ID: source.ID, Label: source.Label, Class: fmt.Sprintf("source%d", index%4), Combined: source.ID == combinedID,
		Listed: count(st.Listed), Errors: count(st.Errors), Transfers: count(st.Transfers), Bytes: "—", Pace: "—", Uptime: "—", Rate: "—",
		State: "idle", Activity: "Idle", Alert: st.Errors != nil && *st.Errors > 0}
	if c.Combined {
		c.Class = "combined"
		online := 0
		for _, src := range s.Sources {
			if s.Current[src.ID].State == "ok" {
				online++
			}
		}
		c.Uptime = fmt.Sprintf("%d / %d", online, len(s.Sources))
	} else if st.Uptime != nil {
		minutes := int(*st.Uptime) / 60
		c.Uptime = fmt.Sprintf("%dh %dm", minutes/60%24, minutes%60)
		if minutes >= 1440 {
			c.Uptime = fmt.Sprintf("%dd ", minutes/1440) + c.Uptime
		}
	}
	if st.Rate != nil {
		c.Rate, c.Unit = units(*st.Rate)
		c.Unit += "/s"
	}
	if st.Bytes != nil {
		value, unit := units(float64(*st.Bytes))
		c.Bytes = value + " " + unit
	}
	if st.Listing != nil {
		c.Pace = decimal(*st.Listing, 1)
	}
	listing := false
	for _, f := range s.Live[max(0, len(s.Live)-5):] {
		rate := f.Values[c.ID].Listing
		if rate != nil && *rate > 0 {
			listing = true
			break
		}
	}
	switch {
	case st.State == "stale":
		c.Activity, c.State = "Offline", "warn"
	case st.State == "partial":
		c.Activity, c.State = "Partial", "warn"
	case st.Rate == nil:
		c.Activity = "Sampling"
	case *st.Rate > 0 && listing:
		c.Activity, c.State = "Listing + traffic", "active"
	case *st.Rate > 0:
		c.Activity, c.State = "Transferring", "active"
	case listing:
		c.Activity, c.State = "Listing", "active"
	}
	return c
}
func makeScreen(s snapshot) screen {
	v := screen{Title: s.Title, Zone: s.Timezone, Grid: "grid", Plots: "plots"}
	if len(s.Sources) > 1 {
		v.Cards = append(v.Cards, makeCard(s, displaySource{combinedID, "Combined"}, 0))
	}
	for i, src := range s.Sources {
		v.Cards = append(v.Cards, makeCard(s, src, i))
	}
	if len(v.Cards) == 1 {
		v.Grid += " one"
		v.Plots += " one"
	} else if len(v.Cards)%3 != 0 {
		v.Grid += " two"
	}
	return v
}

// Both transports use the same TalkDOM receiver envelopes. Cards are HTML
// rendered by Go. Graphs keep their canvas nodes, focus and pointer state.
type envelope struct {
	Receiver string `json:"receiver"`
	Op       string `json:"op"`
	Content  string `json:"content"`
}

func messages(s snapshot, incremental bool) ([]envelope, error) {
	var html bytes.Buffer
	if err := page.ExecuteTemplate(&html, "cards", makeScreen(s)); err != nil {
		return nil, err
	}
	if incremental {
		s.Live = s.Live[len(s.Live)-1:]
		if n := len(s.Points); n > 0 {
			s.Points = s.Points[n-1:]
		}
	}
	chart, err := json.Marshal(struct {
		snapshot
		Incremental bool `json:"incremental"`
	}{s, incremental})
	if err != nil {
		return nil, err
	}
	return []envelope{{"meters", "morph", html.String()}, {"series", "text", string(chart)}}, nil
}

func (m *monitor) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		s, _ := m.snapshot("live")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		page.ExecuteTemplate(w, "index.html", makeScreen(s))
	})
	for path, mime := range map[string]string{"style.css": "text/css", "icon.svg": "image/svg+xml", "charts.js": "text/javascript", "talkdom/talkdom.min.js": "text/javascript", "talkdom/talkdom-ws.min.js": "text/javascript"} {
		content, err := assets.ReadFile("web/" + path)
		if err != nil {
			panic(err)
		}
		mux.HandleFunc("GET /"+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", mime+"; charset=utf-8")
			w.Write(content)
		})
	}
	for _, p := range []string{"dashboard", "history", "history.csv", "telemetry"} {
		mux.HandleFunc("GET /api/"+p, m.api)
	}
	mux.HandleFunc("GET /ws", m.socket)
	mux.HandleFunc("GET /updates", func(w http.ResponseWriter, r *http.Request) {
		period := r.URL.Query().Get("range")
		if _, ok := periods[period]; !ok {
			http.Error(w, "invalid range", 400)
			return
		}
		s, _ := m.snapshot(period)
		batch, err := messages(s, false)
		if err != nil {
			http.Error(w, "render error", 500)
			return
		}
		writeJSON(w, batch)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; connect-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		mux.ServeHTTP(w, r)
	})
}
