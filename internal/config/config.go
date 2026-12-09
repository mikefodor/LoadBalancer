// Package config loads and validates the load balancer's JSON configuration
// (ARCHITECTURE.md §4), so a bad config fails at startup with an error that
// names the field.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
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
	// encoding/json alone lets case-variant and duplicate keys and null through,
	// and reports some errors without a path, so a strict pass runs first.
	if err := checkStrict(data); err != nil {
		return nil, err
	}
	cfg := defaults()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return nil, err // checkStrict should have caught it; report it as is
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) validate() error {
	var errs []error
	add := func(field, format string, args ...any) {
		errs = append(errs, &FieldError{Field: field, Err: fmt.Errorf(format, args...)})
	}

	if c.Listen == "" {
		add("listen", "is required")
	} else if err := checkListen(c.Listen); err != nil {
		add("listen", "%v", err)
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

// endpointKey validates a backend URL (§4: scheme http, a host, a port in
// 1-65535 if given, no user info, no path other than empty or "/", no query,
// no fragment) and returns a normalized "http://host:port" key. Two backends
// with the same key are the same endpoint: the port is compared as a number
// with 80 when missing, an IP address in its canonical form (an IPv4-mapped
// IPv6 address as plain IPv4), and a host name case-insensitively. Any future
// way of adding backends (an API, config reload) must check duplicates with
// this same key.
func endpointKey(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		// Report only the cause: url.Error repeats the URL, which could hold
		// a password.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return "", fmt.Errorf("invalid URL: %w", err)
	}
	// Checked first, so no later error repeats a password. The proxy would
	// not send these credentials, so accepting them would silently drop them.
	if u.User != nil {
		return "", errors.New("must not contain a user name or password")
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
	port := 80
	if p := u.Port(); p != "" {
		port, err = strconv.Atoi(p) // url.Parse has checked it is all digits
		if err != nil || port < 1 || port > 65535 {
			return "", fmt.Errorf("port must be from 1 to 65535, got %s in %q", p, raw)
		}
	}
	host := strings.ToLower(u.Hostname())
	if addr, err := netip.ParseAddr(host); err == nil {
		host = addr.Unmap().String()
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(port)), nil
}

// checkListen validates the listen address: host:port or :port, with a
// numeric port from 0 to 65535. Port 0 is allowed: it asks the OS for a free
// port, which tests rely on. The host is left to net.Listen to resolve.
func checkListen(addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("must be host:port or :port, got %q", addr)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 0 || n > 65535 {
		return fmt.Errorf("port must be a number from 0 to 65535, got %q", port)
	}
	return nil
}
