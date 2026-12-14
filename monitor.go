package main

import (
	"encoding/json"
	"math"
	"sync"
	"time"
)

const combinedID = "combined"
const liveLimit = 301

var periods = map[string]int{"live": 0, "24h": 24, "7d": 168, "30d": 720, "1y": 365}

// Nil means that the interval could not be measured. Zero is a valid sample.
type delta struct {
	Bytes   *int64   `json:"bytes"`
	Rate    *float64 `json:"rate"`
	Listing *float64 `json:"listingRate"`
}

type status struct {
	State     string   `json:"status"`
	At        *float64 `json:"at"`
	Uptime    *float64 `json:"uptime"`
	Listed    *int64   `json:"listed"`
	Transfers *int64   `json:"transfers"`
	Errors    *int64   `json:"errors"`
	delta
}

type frame struct {
	Time   float64
	Values map[string]delta
}

type interval struct {
	Time   float64
	Label  string
	Values map[string]*int64
}

// The HTTP and WebSocket contracts both use source IDs as columns.
func (f frame) MarshalJSON() ([]byte, error) {
	row := map[string]any{"t": f.Time}
	for k, v := range f.Values {
		row[k] = v
	}
	return json.Marshal(row)
}
func (p interval) MarshalJSON() ([]byte, error) {
	row := map[string]any{"t": p.Time, "label": p.Label}
	for k, v := range p.Values {
		row[k] = v
	}
	return json.Marshal(row)
}

type totals struct {
	Today *int64 `json:"today"`
	Month *int64 `json:"month"`
	Year  *int64 `json:"year"`
}
type snapshot struct {
	Title    string              `json:"title"`
	Timezone string              `json:"timezone"`
	Range    string              `json:"range"`
	Time     float64             `json:"time"`
	Sources  []displaySource     `json:"sources"`
	Began    map[string]*float64 `json:"began"`
	Current  map[string]status   `json:"current"`
	Live     []frame             `json:"live"`
	Totals   map[string]totals   `json:"totals"`
	Points   []interval          `json:"points"`
}

func ptr[T any](v T) *T { return &v }
func add[T int64 | float64](a, b *T) *T {
	if b == nil {
		return a
	}
	if a == nil {
		return b
	}
	return ptr(*a + *b)
}

func difference(prev *baseline, r reading) delta {
	if prev == nil {
		return delta{}
	}
	dt := r.At - prev.TS
	if dt <= 0 || dt > 10 || r.Bytes < prev.Bytes || prev.Uptime != nil && math.Abs(r.Uptime-*prev.Uptime-dt) > 1 {
		return delta{}
	}
	d := delta{Bytes: ptr(r.Bytes - prev.Bytes), Rate: ptr(float64(r.Bytes-prev.Bytes) / dt)}
	if prev.Listed != nil {
		if r.Listed < *prev.Listed {
			return delta{}
		}
		d.Listing = ptr(float64(r.Listed-*prev.Listed) / dt)
	}
	return d
}

type monitor struct {
	mu      sync.RWMutex
	cfg     config
	store   *store
	current map[string]status
	live    []frame
	changed chan struct{}
}

func newMonitor(c config) (*monitor, error) {
	s, err := openStore(c)
	if err != nil {
		return nil, err
	}
	return &monitor{cfg: c, store: s, changed: make(chan struct{})}, nil
}

func (m *monitor) record(now time.Time, samples map[string]reading) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	valid := make(map[string]reading)
	for _, s := range m.cfg.Sources {
		if r, ok := samples[s.ID]; ok && seconds(now)-r.At <= 5 && r.At-seconds(now) <= 1 {
			valid[s.ID] = r
		}
	}
	points, err := m.store.record(now, valid)
	if err != nil {
		return err
	}
	combined := status{State: "ok"}
	if len(valid) == 0 {
		combined.State = "stale"
	} else if len(valid) < len(m.cfg.Sources) {
		combined.State = "partial"
	}
	var all delta
	current := map[string]status{}
	for _, s := range m.cfg.Sources {
		id := s.ID
		r, ok := valid[id]
		if !ok {
			state := status{State: "stale"}
			if last := m.store.books[id].last; last != nil {
				state.At = ptr(last.TS)
			}
			current[id] = state
			points[id] = delta{}
			continue
		}
		d := points[id]
		st := status{State: "ok", At: &r.At, Uptime: &r.Uptime, Listed: &r.Listed, Transfers: &r.Transfers, Errors: &r.Errors, delta: d}
		st.Bytes = &r.Bytes
		current[id] = st
		if combined.At == nil || r.At < *combined.At {
			combined.At = &r.At
		}
		combined.Bytes = add(combined.Bytes, st.Bytes)
		combined.Listed = add(combined.Listed, st.Listed)
		combined.Transfers = add(combined.Transfers, st.Transfers)
		combined.Errors = add(combined.Errors, st.Errors)
		all.Bytes = add(all.Bytes, d.Bytes)
		all.Rate = add(all.Rate, d.Rate)
		all.Listing = add(all.Listing, d.Listing)
	}
	combined.Rate = all.Rate
	combined.Listing = all.Listing
	points[combinedID] = all
	current[combinedID] = combined
	m.current = current
	m.live = append(m.live, frame{seconds(now), points})
	if len(m.live) > liveLimit {
		m.live = m.live[1:]
	}
	// A slow client skips directly to the latest snapshot without blocking ingestion.
	close(m.changed)
	m.changed = make(chan struct{})
	return nil
}

func (m *monitor) snapshot(period string) (snapshot, <-chan struct{}) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	newest := m.live[len(m.live)-1].Time
	now := timestamp(newest).In(m.cfg.zone)
	today := now.Format(time.DateOnly)
	year := now.AddDate(0, 0, -364).Format(time.DateOnly)
	data := snapshot{Title: m.cfg.Title, Timezone: m.cfg.Timezone, Range: period, Time: newest,
		Began: map[string]*float64{}, Current: m.current, Live: append([]frame(nil), m.live...),
		Totals: map[string]totals{}, Points: make([]interval, 0, periods[period])}
	var sum totals
	for _, source := range m.cfg.Sources {
		id := source.ID
		data.Sources = append(data.Sources, displaySource{id, source.Label})
		b := m.store.books[id]
		data.Began[id] = b.began
		var t totals
		for day, n := range b.days {
			if day < year || day > today {
				continue
			}
			if day == today {
				t.Today = &n
			}
			if len(day) >= 7 && day[:7] == today[:7] {
				t.Month = add(t.Month, &n)
			}
			t.Year = add(t.Year, &n)
		}
		data.Totals[id] = t
		sum.Today = add(sum.Today, t.Today)
		sum.Month = add(sum.Month, t.Month)
		sum.Year = add(sum.Year, t.Year)
	}
	data.Totals[combinedID] = sum
	end := now.Add(-time.Duration(now.Minute())*time.Minute - time.Duration(now.Second())*time.Second - time.Duration(now.Nanosecond()))
	daily := period == "1y"
	for i := periods[period] - 1; i >= 0; i-- {
		t := end.Add(-time.Duration(i) * time.Hour)
		key := t.Format(hourLayout)
		if daily {
			t = time.Date(now.Year(), now.Month(), now.Day()-i, 0, 0, 0, 0, m.cfg.zone)
			key = t.Format(time.DateOnly)
		}
		row := interval{seconds(t), key, map[string]*int64{combinedID: nil}}
		for id, b := range m.store.books {
			table := b.hours
			if daily {
				table = b.days
			}
			row.Values[id] = nil
			if n, ok := table[key]; ok {
				row.Values[id] = &n
				row.Values[combinedID] = add(row.Values[combinedID], &n)
			}
		}
		data.Points = append(data.Points, row)
	}
	return data, m.changed
}
