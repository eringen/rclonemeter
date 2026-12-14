package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Reading is also the complete file format shared with the optional exporter.
type reading struct {
	Bytes     int64   `json:"bytes"`
	Listed    int64   `json:"listed"`
	Errors    int64   `json:"errors"`
	Transfers int64   `json:"transfers"`
	Uptime    float64 `json:"uptime"`
	At        float64 `json:"at"`
}

func seconds(t time.Time) float64   { return float64(t.UnixMicro()) / 1e6 }
func timestamp(t float64) time.Time { return time.UnixMicro(int64(t * 1e6)) }

type collector struct {
	source
	client *http.Client
}

func newCollector(s source) collector {
	tr := &http.Transport{IdleConnTimeout: 30 * time.Second, MaxIdleConnsPerHost: 1}
	if s.Socket != "" {
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", s.Socket)
		}
		s.URL = "http://localhost"
	}
	return collector{s, &http.Client{Transport: tr, Timeout: 1500 * time.Millisecond, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (c collector) read(ctx context.Context) (reading, error) {
	var body io.ReadCloser
	if c.Snapshot != "" {
		file, err := os.Open(c.Snapshot)
		if err != nil {
			return reading{}, err
		}
		body = file
	} else {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.URL, "/")+"/core/stats", nil)
		if err != nil {
			return reading{}, err
		}
		if c.AuthEnv != "" {
			user, pass, ok := strings.Cut(os.Getenv(c.AuthEnv), ":")
			if !ok {
				return reading{}, errors.New("missing RC credentials")
			}
			req.SetBasicAuth(user, pass)
		}
		res, err := c.client.Do(req)
		if err != nil {
			return reading{}, err
		}
		body = res.Body
		if res.StatusCode != http.StatusOK {
			body.Close()
			return reading{}, errors.New("RC statistics unavailable")
		}
	}
	defer body.Close()
	// Do not deserialize or store paths, transfer details or backend errors.
	var raw struct {
		Bytes, Listed, Errors, Transfers *int64
		At, Uptime, ElapsedTime          *float64
		Transferring                     []struct{}
	}
	b, err := io.ReadAll(io.LimitReader(body, 1<<20))
	if err != nil {
		return reading{}, err
	}
	if err = json.Unmarshal(b, &raw); err != nil {
		return reading{}, err
	}
	now := seconds(time.Now())
	if c.Snapshot == "" {
		n := int64(len(raw.Transferring))
		raw.Transfers = &n
		raw.At = &now
		raw.Uptime = raw.ElapsedTime
		if raw.Listed == nil {
			raw.Listed = new(int64)
		}
	}
	if raw.Bytes == nil || raw.Listed == nil || raw.Errors == nil || raw.Transfers == nil || raw.At == nil || raw.Uptime == nil ||
		*raw.Bytes < 0 || *raw.Listed < 0 || *raw.Errors < 0 || *raw.Transfers < 0 || *raw.Uptime < 0 || now-*raw.At > 5 || *raw.At > now+1 {
		return reading{}, errors.New("missing, invalid or expired statistics")
	}
	return reading{*raw.Bytes, *raw.Listed, *raw.Errors, *raw.Transfers, *raw.Uptime, *raw.At}, nil
}

func collect(ctx context.Context, sources []collector) map[string]reading {
	out := make(map[string]reading)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, c := range sources {
		wg.Go(func() {
			if sample, err := c.read(ctx); err == nil {
				mu.Lock()
				out[c.ID] = sample
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return out
}

func writeSnapshot(path string, r reading) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".rclonemeter-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	err = json.NewEncoder(tmp).Encode(r)
	if err == nil {
		err = tmp.Chmod(0640)
	}
	if e := tmp.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func exportLoop(ctx context.Context, socket, output string) error {
	if socket == "" || output == "" || filepath.Clean(socket) == filepath.Clean(output) {
		return fmt.Errorf("export needs distinct --socket and --output paths")
	}
	c := newCollector(source{Socket: socket})
	defer c.client.CloseIdleConnections()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		if r, err := c.read(ctx); err == nil {
			if err = writeSnapshot(output, r); err != nil {
				return err
			}
		}
		// A stale snapshot automatically expires, even if this process stops.
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}
