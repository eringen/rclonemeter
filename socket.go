package main

import (
	"context"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// One same-origin socket per dashboard. Range selection never changes the
// sampling schedule or the view of another subscriber.
func (m *monitor) socket(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionNoContextTakeover})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(512)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	choices := make(chan string)
	go func() {
		defer cancel()
		for {
			var cmd struct {
				Range string `json:"range"`
			}
			if err := wsjson.Read(ctx, conn, &cmd); err != nil {
				return
			}
			if _, ok := periods[cmd.Range]; !ok {
				conn.Close(websocket.StatusPolicyViolation, "invalid range")
				return
			}
			select {
			case choices <- cmd.Range:
			case <-ctx.Done():
				return
			}
		}
	}()
	var period string
	var changed <-chan struct{}
	var last float64
	first := time.NewTimer(10 * time.Second)
	defer first.Stop()
	for {
		full := false
		select {
		case <-ctx.Done():
			return
		case <-first.C:
			return
		case period = <-choices:
			first.Stop()
			full = true
		case <-changed:
		}
		s, next := m.snapshot(period)
		changed = next
		// Rebuild on reconnect, range changes, missed samples and bucket rollover.
		incr := !full && len(s.Live) >= 2 && s.Live[len(s.Live)-2].Time == last
		if n := len(s.Points); n > 0 && last < s.Points[n-1].Time {
			incr = false
		}
		updates, err := messages(s, incr)
		if err != nil {
			return
		}
		writeCtx, stop := context.WithTimeout(ctx, 5*time.Second)
		for _, msg := range updates {
			if err = wsjson.Write(writeCtx, conn, msg); err != nil {
				break
			}
		}
		stop()
		if err != nil {
			return
		}
		last = s.Time
	}
}
