package main

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

func numeric(n float64) string { return strconv.FormatFloat(n, 'f', -1, 64) }

func (s snapshot) views() []string {
	ids := make([]string, 0, len(s.Sources)+1)
	for _, v := range s.Sources {
		ids = append(ids, v.ID)
	}
	return append(ids, combinedID)
}

func (s snapshot) first(id string) *float64 {
	if id != combinedID {
		return s.Began[id]
	}
	var earliest *float64
	for _, v := range s.Began {
		if v != nil && (earliest == nil || *v < *earliest) {
			earliest = v
		}
	}
	return earliest
}

type observation struct {
	Time  float64 `json:"t"`
	Label string  `json:"label"`
	delta
}

func (s snapshot) history(id string, zone *time.Location) any {
	if s.Range == "live" {
		out := make([]observation, 0, len(s.Live))
		for _, p := range s.Live {
			out = append(out, observation{p.Time, timestamp(p.Time).In(zone).Format(time.RFC3339Nano), p.Values[id]})
		}
		return out
	}
	out := make([]map[string]any, 0, len(s.Points))
	for _, p := range s.Points {
		out = append(out, map[string]any{"t": p.Time, "label": p.Label, "bytes": p.Values[id]})
	}
	return out
}

func (s snapshot) csv(w http.ResponseWriter, id string, zone *time.Location) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="rclonemeter-%s-%s.csv"`, id, s.Range))
	out := csv.NewWriter(w)
	out.UseCRLF = true
	defer out.Flush()
	cols := []string{id}
	header := []string{"timestamp_utc", "local_interval"}
	if id == "all" {
		cols = s.views()
		for _, name := range cols {
			header = append(header, name+"_bytes")
		}
	} else {
		header = append(header, "bytes")
	}
	if err := out.Write(header); err != nil {
		return
	}
	write := func(at float64, label string, values map[string]*int64) error {
		row := []string{numeric(at), label}
		for _, name := range cols {
			v := ""
			if n := values[name]; n != nil {
				v = strconv.FormatInt(*n, 10)
			}
			row = append(row, v)
		}
		return out.Write(row)
	}
	if s.Range == "live" {
		for _, f := range s.Live {
			values := map[string]*int64{}
			for k, v := range f.Values {
				values[k] = v.Bytes
			}
			if err := write(f.Time, timestamp(f.Time).In(zone).Format(time.RFC3339Nano), values); err != nil {
				return
			}
		}
		return
	}
	for _, p := range s.Points {
		if err := write(p.Time, p.Label, p.Values); err != nil {
			return
		}
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (m *monitor) api(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	period := q.Get("range")
	if period == "" {
		period = "live"
	}
	id := q.Get("source")
	if id == "" {
		id = m.cfg.Sources[0].ID
	}
	_, ok := periods[period]
	if !ok || (m.store.books[id] == nil && id != combinedID && !(r.URL.Path == "/api/history.csv" && id == "all")) {
		http.Error(w, "invalid source or range", 400)
		return
	}
	s, _ := m.snapshot(period)
	zone := m.cfg.zone
	switch r.URL.Path {
	case "/api/dashboard":
		writeJSON(w, s)
	case "/api/history.csv":
		s.csv(w, id, zone)
	case "/api/history":
		writeJSON(w, map[string]any{"range": period, "points": s.history(id, zone), "totals": s.Totals[id], "monitoringBegan": s.first(id)})
	case "/api/telemetry":
		s.Range = "live"
		st := s.Current[id]
		var updated *string
		if st.At != nil {
			updated = ptr(timestamp(*st.At).In(zone).Format(time.RFC3339Nano))
		}
		writeJSON(w, struct {
			status
			History         any      `json:"history"`
			StatusText      string   `json:"statusText"`
			LastUpdate      *string  `json:"lastUpdate"`
			MonitoringBegan *float64 `json:"monitoringBegan"`
		}{st, s.history(id, zone), st.State, updated, s.first(id)})
	}
}
