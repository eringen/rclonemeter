package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata"
	"unicode/utf8"
)

type config struct {
	Title    string   `json:"title"`
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	Database string   `json:"database"`
	Timezone string   `json:"timezone"`
	Legacy   string   `json:"legacy_source"`
	Sources  []source `json:"sources"`
	zone     *time.Location
}

type source struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	URL      string `json:"url"`
	Socket   string `json:"socket"`
	Snapshot string `json:"snapshot"`
	AuthEnv  string `json:"auth_env"`
}

// Only this projection of a source may appear in the client API.
type displaySource struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

var (
	validID  = regexp.MustCompile("^[a-z][a-z0-9_]{0,31}$")
	validEnv = regexp.MustCompile("^[a-zA-Z_][a-zA-Z0-9_]*$")
)

func loadConfig(path string) (config, error) {
	c := config{Host: "127.0.0.1", Port: 3030, Database: "history.sqlite3", Timezone: "UTC", Title: "Rclone traffic"}
	file, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&c); err != nil {
		return c, fmt.Errorf("invalid configuration: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return c, fmt.Errorf("unexpected data after configuration")
	}
	return c, c.validate(filepath.Dir(path))
}

func (c *config) validate(dir string) error {
	if strings.TrimSpace(c.Host) == "" || c.Port < 1 || c.Port > 65535 || c.Database == "" || strings.TrimSpace(c.Title) == "" || utf8.RuneCountInString(c.Title) > 64 {
		return fmt.Errorf("invalid listener, title or database")
	}
	loc, err := time.LoadLocation(c.Timezone)
	if err != nil || c.Timezone == "" || c.Timezone == "Local" {
		return fmt.Errorf("use an IANA timezone")
	}
	c.zone = loc
	resolve := func(name string) string {
		if name == "" || filepath.IsAbs(name) {
			return name
		}
		return filepath.Join(dir, name)
	}
	c.Database = resolve(c.Database)
	if len(c.Sources) < 1 || len(c.Sources) > 32 {
		return fmt.Errorf("configure 1 to 32 sources")
	}
	used := map[string]bool{"combined": true, "label": true, "all": true, "t": true, "constructor": true}
	legacyFound := c.Legacy == ""
	for i := range c.Sources {
		s := &c.Sources[i]
		if used[s.ID] || !validID.MatchString(s.ID) {
			return fmt.Errorf("invalid, reserved or duplicate ID for source %d", i+1)
		}
		used[s.ID] = true
		if s.ID == c.Legacy {
			legacyFound = true
		}
		if s.Label == "" {
			s.Label = s.ID
		}
		if strings.TrimSpace(s.Label) == "" || utf8.RuneCountInString(s.Label) > 48 {
			return fmt.Errorf("invalid label for %s", s.ID)
		}
		count := 0
		for _, addr := range []string{s.URL, s.Socket, s.Snapshot} {
			if addr != "" {
				count++
			}
		}
		if count != 1 {
			return fmt.Errorf("%s requires exactly one URL, socket or snapshot", s.ID)
		}
		if s.URL != "" {
			u, err := url.Parse(s.URL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Port() == "0" {
				return fmt.Errorf("invalid HTTP(S) endpoint for %s", s.ID)
			}
		}
		if s.AuthEnv != "" && (s.Snapshot != "" || !validEnv.MatchString(s.AuthEnv)) {
			return fmt.Errorf("invalid auth_env for %s", s.ID)
		}
		s.Socket, s.Snapshot = resolve(s.Socket), resolve(s.Snapshot)
	}
	if !legacyFound {
		return fmt.Errorf("unknown legacy_source")
	}
	return nil
}
