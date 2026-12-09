// Package config loads and validates the load balancer's JSON configuration
// (ARCHITECTURE.md §4), so a bad config fails at startup with an error that
// names the field.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"time"
)

// Config mirrors the JSON file described in ARCHITECTURE.md §4.
type Config struct {
	Listen          string      `json:"listen"`
	Backends        []Backend   `json:"backends"`
	HealthCheck     HealthCheck `json:"health_check"`
	Timeouts        Timeouts    `json:"timeouts"`
	ShutdownTimeout Duration    `json:"shutdown_timeout"`
}

// Backend is one upstream server. It is an object rather than a bare string so
// fields such as weight can be added without a format change.
type Backend struct {
	URL string `json:"url"`
}

// HealthCheck configures the active health checker.
type HealthCheck struct {
	Path     string   `json:"path"`
	Interval Duration `json:"interval"`
	Timeout  Duration `json:"timeout"`
	Rise     int      `json:"rise"`
	Fall     int      `json:"fall"`
}

// Timeouts configures the server and the transport to backends.
type Timeouts struct {
	Dial           Duration `json:"dial"`
	ResponseHeader Duration `json:"response_header"`
	ReadHeader     Duration `json:"read_header"`
	Idle           Duration `json:"idle"`
	BackendIdle    Duration `json:"backend_idle"`
}

// Duration is a time.Duration written in JSON as a string such as "5s".
// encoding/json cannot decode that form into a time.Duration directly.
type Duration struct {
	time.Duration
}

// UnmarshalJSON accepts only a JSON string in time.ParseDuration format.
// A number is rejected: a bare 5 could mean seconds or nanoseconds.
func (d *Duration) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || b[0] != '"' {
		return fmt.Errorf("must be a duration string such as \"5s\", got %s", b)
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: must look like \"500ms\" or \"5s\"", s)
	}
	d.Duration = v
	return nil
}

// FieldError is a problem with one field of the config. Field is the path as
// written in the JSON, such as "backends[1].url" or "health_check.path".
type FieldError struct {
	Field string
	Err   error
}

func (e *FieldError) Error() string { return e.Field + ": " + e.Err.Error() }

func (e *FieldError) Unwrap() error { return e.Err }

// Load reads the config file at path, applies defaults and validates it.
// Every validation problem is reported, joined into one error; each names its
// field as a *FieldError.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	cfg, err := parse(data)
	if _, several := err.(interface{ Unwrap() []error }); several {
		// One problem per line, each starting with its field.
		return nil, fmt.Errorf("config %s:\n%w", path, err)
	}
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return cfg, nil
}

// defaults returns a Config holding every default from §4. The file is decoded
// on top of it, so a key that is absent keeps its default while a key that is
// present, even with a zero value, is taken as written and then validated.
func defaults() *Config {
	return &Config{
		HealthCheck: HealthCheck{
			Interval: Duration{5 * time.Second},
			Timeout:  Duration{1 * time.Second},
			Rise:     2,
			Fall:     3,
		},
		Timeouts: Timeouts{
			Dial:           Duration{500 * time.Millisecond},
			ResponseHeader: Duration{30 * time.Second},
			ReadHeader:     Duration{10 * time.Second},
			Idle:           Duration{60 * time.Second},
			BackendIdle:    Duration{4 * time.Second},
		},
		ShutdownTimeout: Duration{30 * time.Second},
	}
}

func parse(data []byte) (*Config, error) {
	cfg := defaults()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return nil, decodeError(data, err)
	}
	// Decode stops after the first JSON value; anything after it is a mistake
	// (such as two objects pasted together) that would otherwise go unnoticed.
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("unexpected data after the config object")
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// decodeError turns a Decode error into one that says where the problem is.
// encoding/json reports an unknown key without its parent path and an
// UnmarshalJSON error without any field, so for those it re-reads the input
// to find the path (see locate).
func decodeError(data []byte, err error) error {
	var syntax *json.SyntaxError
	switch {
	case errors.Is(err, io.EOF):
		return errors.New("file is empty")
	case errors.Is(err, io.ErrUnexpectedEOF):
		return errors.New("unexpected end of file: the JSON is incomplete")
	case errors.As(err, &syntax):
		line, col := position(data, syntax.Offset)
		return fmt.Errorf("line %d, column %d: %w", line, col, err)
	}
	if path, lerr := locate(data); lerr != nil {
		if path == "" {
			return lerr
		}
		return &FieldError{Field: path, Err: lerr}
	}
	return err
}

// position converts a byte offset into a 1-based line and column.
func position(data []byte, offset int64) (line, col int) {
	if offset > int64(len(data)) {
		offset = int64(len(data))
	}
	before := data[:offset]
	line = bytes.Count(before, []byte("\n")) + 1
	col = int(offset) - (bytes.LastIndexByte(before, '\n') + 1)
	return line, col
}

func (c *Config) validate() error {
	var errs []error
	add := func(field, format string, args ...any) {
		errs = append(errs, &FieldError{Field: field, Err: fmt.Errorf(format, args...)})
	}

	if c.Listen == "" {
		add("listen", "is required")
	}

	if len(c.Backends) == 0 {
		add("backends", "at least one backend is required")
	}
	seen := make(map[string]int) // endpoint key -> index of first backend with it
	for i, b := range c.Backends {
		field := fmt.Sprintf("backends[%d].url", i)
		key, err := endpointKey(b.URL)
		if err != nil {
			add(field, "%v", err)
			continue
		}
		if first, dup := seen[key]; dup {
			add(field, "same endpoint as backends[%d].url (both are %s)", first, key)
			continue
		}
		seen[key] = i
	}

	hc := c.HealthCheck
	switch {
	case hc.Path == "":
		add("health_check.path", "is required (there is no default: a guessed path gives false results)")
	case !strings.HasPrefix(hc.Path, "/"):
		add("health_check.path", "must start with \"/\", got %q", hc.Path)
	case strings.ContainsAny(hc.Path, "?#"):
		add("health_check.path", "must not contain \"?\" or \"#\" (they would be escaped, probing the wrong URL), got %q", hc.Path)
	}

	durations := []struct {
		field string
		d     Duration
	}{
		{"health_check.interval", hc.Interval},
		{"health_check.timeout", hc.Timeout},
		{"timeouts.dial", c.Timeouts.Dial},
		{"timeouts.response_header", c.Timeouts.ResponseHeader},
		{"timeouts.read_header", c.Timeouts.ReadHeader},
		{"timeouts.idle", c.Timeouts.Idle},
		{"timeouts.backend_idle", c.Timeouts.BackendIdle},
		{"shutdown_timeout", c.ShutdownTimeout},
	}
	for _, d := range durations {
		if d.d.Duration <= 0 {
			add(d.field, "must be greater than 0, got %s", d.d)
		}
	}
	if hc.Rise < 1 {
		add("health_check.rise", "must be at least 1, got %d", hc.Rise)
	}
	if hc.Fall < 1 {
		add("health_check.fall", "must be at least 1, got %d", hc.Fall)
	}
	// Only compare when both are valid, so one bad value gives one error.
	if hc.Timeout.Duration > 0 && hc.Interval.Duration > 0 && hc.Timeout.Duration >= hc.Interval.Duration {
		add("health_check.timeout", "must be less than health_check.interval (%s), got %s", hc.Interval, hc.Timeout)
	}

	return errors.Join(errs...)
}

// endpointKey validates a backend URL (§4: scheme http, a host, no path other
// than empty or "/", no query, no fragment) and returns a normalized
// "http://host:port" key. Two backends with the same key are the same
// endpoint: the host is compared case-insensitively, and a missing port means
// 80. Any future way of adding backends (an API, config reload) must check
// duplicates with this same key.
func endpointKey(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "http" {
		return "", fmt.Errorf("scheme must be \"http\", got %q", raw)
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("must include a host, got %q", raw)
	}
	if p := u.EscapedPath(); p != "" && p != "/" {
		return "", fmt.Errorf("must not have a path, got %q", raw)
	}
	if u.RawQuery != "" || u.ForceQuery {
		return "", fmt.Errorf("must not have a query, got %q", raw)
	}
	// url.URL can't tell "http://h#" from "http://h", so look at the raw string.
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return "", fmt.Errorf("must not have a fragment, got %q", raw)
	}
	port := u.Port()
	if port == "" {
		port = "80"
	}
	return "http://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port), nil
}
