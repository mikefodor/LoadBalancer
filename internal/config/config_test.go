package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// exampleJSON is the example config from ARCHITECTURE.md §4.
const exampleJSON = `{
  "listen": ":8080",
  "backends": [
    {"url": "http://10.0.0.1:9000"},
    {"url": "http://10.0.0.2:9000"}
  ],
  "health_check": {
    "path": "/healthz",
    "interval": "5s",
    "timeout": "1s",
    "rise": 2,
    "fall": 3
  },
  "timeouts": {
    "dial": "500ms",
    "response_header": "30s",
    "read_header": "10s",
    "idle": "60s",
    "backend_idle": "4s"
  },
  "shutdown_timeout": "30s"
}`

const (
	okBackend = `{"url":"http://10.0.0.1:9000"}`
	okHealth  = `"path":"/healthz"`
)

// doc builds a config from the given backends array contents and health_check
// object contents; extra is spliced in as more top-level keys (start it with
// a comma).
func doc(backends, health, extra string) string {
	return `{"listen":":8080","backends":[` + backends + `],"health_check":{` + health + `}` + extra + `}`
}

// load writes content to a temp file and loads it.
func load(t *testing.T, content string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "lb.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

// fieldsOf returns the Field of every *FieldError inside err, in order,
// looking through wrapping and errors.Join.
func fieldsOf(err error) []string {
	if fe, ok := err.(*FieldError); ok {
		return []string{fe.Field}
	}
	switch u := err.(type) {
	case interface{ Unwrap() []error }:
		var out []string
		for _, e := range u.Unwrap() {
			out = append(out, fieldsOf(e)...)
		}
		return out
	case interface{ Unwrap() error }:
		return fieldsOf(u.Unwrap())
	}
	return nil
}

func dur(d time.Duration) Duration { return Duration{d} }

func TestLoadExample(t *testing.T) {
	cfg, err := load(t, exampleJSON)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := &Config{
		Listen: ":8080",
		Backends: []Backend{
			{URL: "http://10.0.0.1:9000"},
			{URL: "http://10.0.0.2:9000"},
		},
		HealthCheck: HealthCheck{
			Path:     "/healthz",
			Interval: dur(5 * time.Second),
			Timeout:  dur(time.Second),
			Rise:     2,
			Fall:     3,
		},
		Timeouts: Timeouts{
			Dial:           dur(500 * time.Millisecond),
			ResponseHeader: dur(30 * time.Second),
			ReadHeader:     dur(10 * time.Second),
			Idle:           dur(60 * time.Second),
			BackendIdle:    dur(4 * time.Second),
		},
		ShutdownTimeout: dur(30 * time.Second),
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("Load(example) =\n%+v\nwant\n%+v", cfg, want)
	}
}

func TestLoadDefaults(t *testing.T) {
	tests := []struct {
		name string
		json string
	}{
		{"only required fields", doc(okBackend, okHealth, "")},
		{"empty timeouts object", doc(okBackend, okHealth, `,"timeouts":{}`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := load(t, tt.json)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			want := defaults()
			want.Listen = ":8080"
			want.Backends = []Backend{{URL: "http://10.0.0.1:9000"}}
			want.HealthCheck.Path = "/healthz"
			if !reflect.DeepEqual(cfg, want) {
				t.Errorf("Load =\n%+v\nwant\n%+v", cfg, want)
			}
		})
	}

	// The defaults themselves must be the §4 values.
	d := defaults()
	got := []time.Duration{
		d.HealthCheck.Interval.Duration, d.HealthCheck.Timeout.Duration,
		d.Timeouts.Dial.Duration, d.Timeouts.ResponseHeader.Duration, d.Timeouts.ReadHeader.Duration,
		d.Timeouts.Idle.Duration, d.Timeouts.BackendIdle.Duration, d.ShutdownTimeout.Duration,
	}
	wantDur := []time.Duration{
		5 * time.Second, time.Second,
		500 * time.Millisecond, 30 * time.Second, 10 * time.Second,
		60 * time.Second, 4 * time.Second, 30 * time.Second,
	}
	if !slices.Equal(got, wantDur) || d.HealthCheck.Rise != 2 || d.HealthCheck.Fall != 3 {
		t.Errorf("defaults() = %+v, want the §4 defaults", d)
	}
}

func TestLoadValid(t *testing.T) {
	tests := []struct {
		name string
		json string
	}{
		{"backend URL with trailing slash", doc(`{"url":"http://10.0.0.1:9000/"}`, okHealth, "")},
		{"backend URL without port", doc(`{"url":"http://backend"}`, okHealth, "")},
		{"backend URL with upper-case scheme", doc(`{"url":"HTTP://backend:9000"}`, okHealth, "")},
		{"backend IPv6 URL", doc(`{"url":"http://[::1]:9000"}`, okHealth, "")},
		{"backend port 1", doc(`{"url":"http://h:1"}`, okHealth, "")},
		{"backend port 65535", doc(`{"url":"http://h:65535"}`, okHealth, "")},
		{"different IPv6 addresses", doc(`{"url":"http://[::1]:9000"},{"url":"http://[::2]:9000"}`, okHealth, "")},
		{"listen on host and port", strings.Replace(doc(okBackend, okHealth, ""), `":8080"`, `"localhost:8080"`, 1)},
		{"listen on IPv6", strings.Replace(doc(okBackend, okHealth, ""), `":8080"`, `"[::1]:8080"`, 1)},
		{"listen on port 0", strings.Replace(doc(okBackend, okHealth, ""), `":8080"`, `"127.0.0.1:0"`, 1)},
		{"same host, different ports", doc(`{"url":"http://h:9000"},{"url":"http://h:9001"}`, okHealth, "")},
		{"same port, different hosts", doc(`{"url":"http://a:9000"},{"url":"http://b:9000"}`, okHealth, "")},
		{"health path is just a slash", doc(okBackend, `"path":"/"`, "")},
		{"timeout just under interval", doc(okBackend, okHealth+`,"interval":"2s","timeout":"1999ms"`, "")},
		{"rise and fall of 1", doc(okBackend, okHealth+`,"rise":1,"fall":1`, "")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := load(t, tt.json); err != nil {
				t.Errorf("Load: unexpected error: %v", err)
			}
		})
	}
}

func TestLoadInvalid(t *testing.T) {
	type tc struct {
		name       string
		json       string
		wantFields []string // every *FieldError, in order
		wantMsg    string   // substring of the error text, if set
	}
	tests := []tc{
		// Required.
		{name: "missing listen", json: `{"backends":[` + okBackend + `],"health_check":{` + okHealth + `}}`, wantFields: []string{"listen"}},
		{name: "empty listen", json: strings.Replace(doc(okBackend, okHealth, ""), `":8080"`, `""`, 1), wantFields: []string{"listen"}},
		{name: "zero backends", json: doc("", okHealth, ""), wantFields: []string{"backends"}},
		{name: "backends missing", json: `{"listen":":8080","health_check":{` + okHealth + `}}`, wantFields: []string{"backends"}},
		{name: "missing health_check.path", json: doc(okBackend, `"interval":"5s"`, ""), wantFields: []string{"health_check.path"}},
		{name: "health_check missing", json: `{"listen":":8080","backends":[` + okBackend + `]}`, wantFields: []string{"health_check.path"}},

		{name: "listen without a colon", json: strings.Replace(doc(okBackend, okHealth, ""), `":8080"`, `"8080"`, 1), wantFields: []string{"listen"}, wantMsg: "host:port"},
		{name: "listen nonsense", json: strings.Replace(doc(okBackend, okHealth, ""), `":8080"`, `"nonsense"`, 1), wantFields: []string{"listen"}, wantMsg: "host:port"},
		{name: "listen port too large", json: strings.Replace(doc(okBackend, okHealth, ""), `":8080"`, `":65536"`, 1), wantFields: []string{"listen"}, wantMsg: "0 to 65535"},
		{name: "listen named port", json: strings.Replace(doc(okBackend, okHealth, ""), `":8080"`, `":http"`, 1), wantFields: []string{"listen"}, wantMsg: "0 to 65535"},
		{name: "listen port negative", json: strings.Replace(doc(okBackend, okHealth, ""), `":8080"`, `":-1"`, 1), wantFields: []string{"listen"}, wantMsg: "0 to 65535"},

		// Health check path.
		{name: "path without leading slash", json: doc(okBackend, `"path":"healthz"`, ""), wantFields: []string{"health_check.path"}, wantMsg: `must start with "/"`},
		{name: "path with ?", json: doc(okBackend, `"path":"/healthz?full=1"`, ""), wantFields: []string{"health_check.path"}, wantMsg: `"?" or "#"`},
		{name: "path with #", json: doc(okBackend, `"path":"/healthz#x"`, ""), wantFields: []string{"health_check.path"}, wantMsg: `"?" or "#"`},

		// Backend URLs.
		{name: "backend URL with a path", json: doc(`{"url":"http://10.0.0.1:9000/api"}`, okHealth, ""), wantFields: []string{"backends[0].url"}, wantMsg: "path"},
		{name: "backend URL with an escaped slash path", json: doc(`{"url":"http://10.0.0.1:9000/%2F"}`, okHealth, ""), wantFields: []string{"backends[0].url"}, wantMsg: "path"},
		{name: "backend URL with a query", json: doc(`{"url":"http://10.0.0.1:9000/?a=1"}`, okHealth, ""), wantFields: []string{"backends[0].url"}, wantMsg: "query"},
		{name: "backend URL with an empty query", json: doc(`{"url":"http://10.0.0.1:9000?"}`, okHealth, ""), wantFields: []string{"backends[0].url"}, wantMsg: "query"},
		{name: "backend URL with a fragment", json: doc(`{"url":"http://10.0.0.1:9000#top"}`, okHealth, ""), wantFields: []string{"backends[0].url"}, wantMsg: "fragment"},
		{name: "backend URL with an empty fragment", json: doc(`{"url":"http://10.0.0.1:9000#"}`, okHealth, ""), wantFields: []string{"backends[0].url"}, wantMsg: "fragment"},
		{name: "backend URL with https", json: doc(`{"url":"https://10.0.0.1:9000"}`, okHealth, ""), wantFields: []string{"backends[0].url"}, wantMsg: "scheme"},
		{name: "backend URL without scheme", json: doc(`{"url":"10.0.0.1:9000"}`, okHealth, ""), wantFields: []string{"backends[0].url"}},
		{name: "backend URL without host", json: doc(`{"url":"http://"}`, okHealth, ""), wantFields: []string{"backends[0].url"}, wantMsg: "host"},
		{name: "backend URL with only a port", json: doc(`{"url":"http://:9000"}`, okHealth, ""), wantFields: []string{"backends[0].url"}, wantMsg: "host"},
		{name: "backend URL empty", json: doc(`{"url":""}`, okHealth, ""), wantFields: []string{"backends[0].url"}, wantMsg: "required"},
		{name: "backend without url key", json: doc(okBackend+`,{}`, okHealth, ""), wantFields: []string{"backends[1].url"}, wantMsg: "required"},
		{name: "duplicate backend", json: doc(okBackend+`,`+okBackend, okHealth, ""), wantFields: []string{"backends[1].url"}, wantMsg: "same endpoint as backends[0].url"},
		{name: "duplicate: empty path and slash", json: doc(`{"url":"http://h:9000"},{"url":"http://h:9000/"}`, okHealth, ""), wantFields: []string{"backends[1].url"}},
		{name: "duplicate: host case differs", json: doc(`{"url":"http://Backend:9000"},{"url":"http://backend:9000"}`, okHealth, ""), wantFields: []string{"backends[1].url"}},
		{name: "duplicate: default port 80", json: doc(`{"url":"http://h"},{"url":"http://h:80"}`, okHealth, ""), wantFields: []string{"backends[1].url"}, wantMsg: "http://h:80"},
		{name: "duplicate of the first, not the second", json: doc(`{"url":"http://a"},{"url":"http://b"},{"url":"http://a/"}`, okHealth, ""), wantFields: []string{"backends[2].url"}, wantMsg: "backends[0].url"},

		{name: "backend port 0", json: doc(`{"url":"http://h:0"}`, okHealth, ""), wantFields: []string{"backends[0].url"}, wantMsg: "1 to 65535"},
		{name: "backend port 65536", json: doc(`{"url":"http://h:65536"}`, okHealth, ""), wantFields: []string{"backends[0].url"}, wantMsg: "1 to 65535"},
		{name: "backend port 99999", json: doc(`{"url":"http://h:99999"}`, okHealth, ""), wantFields: []string{"backends[0].url"}, wantMsg: "1 to 65535"},
		{name: "backend port overflowing int", json: doc(`{"url":"http://h:99999999999999999999"}`, okHealth, ""), wantFields: []string{"backends[0].url"}, wantMsg: "1 to 65535"},
		{name: "backend URL with user info", json: doc(`{"url":"http://user:s3cret@h:9000"}`, okHealth, ""), wantFields: []string{"backends[0].url"}, wantMsg: "user name or password"},
		{name: "duplicate: leading zero in port", json: doc(`{"url":"http://h:80"},{"url":"http://h:080"}`, okHealth, ""), wantFields: []string{"backends[1].url"}},
		{name: "duplicate: IPv6 written two ways", json: doc(`{"url":"http://[::1]:9000"},{"url":"http://[0:0::1]:9000"}`, okHealth, ""), wantFields: []string{"backends[1].url"}, wantMsg: "http://[::1]:9000"},
		{name: "duplicate: IPv6 hex case", json: doc(`{"url":"http://[fe80::a]:9000"},{"url":"http://[FE80::A]:9000"}`, okHealth, ""), wantFields: []string{"backends[1].url"}},
		{name: "duplicate: IPv4-mapped IPv6", json: doc(`{"url":"http://10.0.0.1:9000"},{"url":"http://[::ffff:10.0.0.1]:9000"}`, okHealth, ""), wantFields: []string{"backends[1].url"}, wantMsg: "http://10.0.0.1:9000"},

		// Decoding.
		{name: "unknown top-level field", json: doc(okBackend, okHealth, `,"lisen":":9090"`), wantFields: []string{"lisen"}, wantMsg: "unknown field"},
		{name: "unknown health_check field", json: doc(okBackend, okHealth+`,"intervall":"5s"`, ""), wantFields: []string{"health_check.intervall"}, wantMsg: "unknown field"},
		{name: "unknown backend field", json: doc(okBackend+`,{"url":"http://b","weight":2}`, okHealth, ""), wantFields: []string{"backends[1].weight"}, wantMsg: "unknown field"},
		{name: "key with different case", json: strings.Replace(doc(okBackend, okHealth, ""), `"listen"`, `"LISTEN"`, 1), wantFields: []string{"LISTEN"}, wantMsg: `did you mean "listen"`},
		{name: "nested key with different case", json: doc(`{"URL":"http://a"}`, okHealth, ""), wantFields: []string{"backends[0].URL"}, wantMsg: `did you mean "url"`},
		{name: "duplicate top-level key", json: doc(okBackend, okHealth, `,"listen":":9090"`), wantFields: []string{"listen"}, wantMsg: "duplicate key"},
		{name: "duplicate object key", json: doc(okBackend, okHealth, `,"health_check":{"path":"/other"}`), wantFields: []string{"health_check"}, wantMsg: "duplicate key"},
		{name: "duplicate nested key", json: doc(okBackend, okHealth+`,"rise":2,"rise":5`, ""), wantFields: []string{"health_check.rise"}, wantMsg: "duplicate key"},
		{name: "int as null", json: doc(okBackend, okHealth+`,"rise":null`, ""), wantFields: []string{"health_check.rise"}, wantMsg: "must not be null"},
		{name: "object as null", json: doc(okBackend, okHealth, `,"timeouts":null`), wantFields: []string{"timeouts"}, wantMsg: "must not be null"},
		{name: "string as null", json: strings.Replace(doc(okBackend, okHealth, ""), `":8080"`, `null`, 1), wantFields: []string{"listen"}, wantMsg: "must not be null"},
		{name: "backend as null", json: doc(okBackend+`,null`, okHealth, ""), wantFields: []string{"backends[1]"}, wantMsg: "must not be null"},
		{name: "int as a fraction", json: doc(okBackend, okHealth+`,"rise":2.5`, ""), wantFields: []string{"health_check.rise"}, wantMsg: "must be a whole number, got 2.5"},
		{name: "int overflowing", json: doc(okBackend, okHealth+`,"fall":1e30`, ""), wantFields: []string{"health_check.fall"}, wantMsg: "must be a whole number, got 1e30"},
		{name: "string as a number", json: strings.Replace(doc(okBackend, okHealth, ""), `":8080"`, `8080`, 1), wantFields: []string{"listen"}, wantMsg: "must be a string, got 8080"},
		{name: "bad duration", json: doc(okBackend, okHealth+`,"interval":"5 parsecs"`, ""), wantFields: []string{"health_check.interval"}, wantMsg: `invalid duration "5 parsecs"`},
		{name: "duration as a number", json: doc(okBackend, okHealth, `,"timeouts":{"dial":5}`), wantFields: []string{"timeouts.dial"}, wantMsg: "duration string"},
		{name: "duration as null", json: doc(okBackend, okHealth, `,"shutdown_timeout":null`), wantFields: []string{"shutdown_timeout"}, wantMsg: "must not be null"},
		{name: "rise as a string", json: doc(okBackend, okHealth+`,"rise":"2"`, ""), wantFields: []string{"health_check.rise"}, wantMsg: "must be a whole number, got a string"},
		{name: "backends not an array", json: `{"listen":":8080","backends":{"url":"http://a"}}`, wantFields: []string{"backends"}, wantMsg: "must be an array"},

		// Other rules.
		{name: "rise 0", json: doc(okBackend, okHealth+`,"rise":0`, ""), wantFields: []string{"health_check.rise"}},
		{name: "rise negative", json: doc(okBackend, okHealth+`,"rise":-1`, ""), wantFields: []string{"health_check.rise"}},
		{name: "fall 0", json: doc(okBackend, okHealth+`,"fall":0`, ""), wantFields: []string{"health_check.fall"}},
		{name: "timeout equals interval", json: doc(okBackend, okHealth+`,"interval":"2s","timeout":"2s"`, ""), wantFields: []string{"health_check.timeout"}, wantMsg: "less than health_check.interval"},
		{name: "timeout above interval", json: doc(okBackend, okHealth+`,"interval":"1s","timeout":"3s"`, ""), wantFields: []string{"health_check.timeout"}},
		// These two only fail because the rule is checked after defaults.
		{name: "interval below default timeout", json: doc(okBackend, okHealth+`,"interval":"500ms"`, ""), wantFields: []string{"health_check.timeout"}},
		{name: "timeout above default interval", json: doc(okBackend, okHealth+`,"timeout":"10s"`, ""), wantFields: []string{"health_check.timeout"}},

		// Several problems are all reported.
		{
			name:       "every problem reported",
			json:       `{"backends":[{"url":"https://a"},{"url":"http://b/x"}],"health_check":{"path":"healthz","rise":0}}`,
			wantFields: []string{"listen", "backends[0].url", "backends[1].url", "health_check.path", "health_check.rise"},
		},
	}

	// Every duration must be > 0: a zero and a negative case per field.
	durationFields := []struct{ field, json string }{
		{"health_check.interval", doc(okBackend, okHealth+`,"interval":%q`, "")},
		{"health_check.timeout", doc(okBackend, okHealth+`,"timeout":%q`, "")},
		{"timeouts.dial", doc(okBackend, okHealth, `,"timeouts":{"dial":%q}`)},
		{"timeouts.response_header", doc(okBackend, okHealth, `,"timeouts":{"response_header":%q}`)},
		{"timeouts.read_header", doc(okBackend, okHealth, `,"timeouts":{"read_header":%q}`)},
		{"timeouts.idle", doc(okBackend, okHealth, `,"timeouts":{"idle":%q}`)},
		{"timeouts.backend_idle", doc(okBackend, okHealth, `,"timeouts":{"backend_idle":%q}`)},
		{"shutdown_timeout", doc(okBackend, okHealth, `,"shutdown_timeout":%q`)},
	}
	for _, d := range durationFields {
		for _, v := range []string{"0s", "-1s"} {
			tests = append(tests, tc{
				name:       d.field + " " + v,
				json:       strings.Replace(d.json, "%q", `"`+v+`"`, 1),
				wantFields: []string{d.field},
				wantMsg:    "must be greater than 0",
			})
		}
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := load(t, tt.json)
			if err == nil {
				t.Fatalf("Load succeeded with %+v, want an error", cfg)
			}
			if cfg != nil {
				t.Errorf("Load returned a config alongside the error: %+v", cfg)
			}
			if got := fieldsOf(err); !slices.Equal(got, tt.wantFields) {
				t.Errorf("error fields = %q, want %q\nerror: %v", got, tt.wantFields, err)
			}
			for _, f := range tt.wantFields {
				if !strings.Contains(err.Error(), f+": ") {
					t.Errorf("error text does not name %q: %v", f, err)
				}
			}
			if tt.wantMsg != "" && !strings.Contains(err.Error(), tt.wantMsg) {
				t.Errorf("error = %v, want it to contain %q", err, tt.wantMsg)
			}
		})
	}
}

// Errors that are about the file rather than a field.
func TestLoadFileErrors(t *testing.T) {
	tests := []struct {
		name    string
		json    string
		wantMsg string
	}{
		{"empty file", "", "file is empty"},
		{"syntax error", "{\n  \"listen\": \":8080\",\n  \"backends\": [,]\n}", "line 3, column"},
		{"truncated", `{"listen":":8080"`, "unexpected end of file"},
		{"trailing data", doc(okBackend, okHealth, "") + `{}`, "unexpected data after the config object"},
		{"not an object", `[]`, "the config must be an object, got an array"},
		{"null config", `null`, "the config must not be null"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := load(t, tt.json)
			if err == nil || !strings.Contains(err.Error(), tt.wantMsg) {
				t.Errorf("Load error = %v, want it to contain %q", err, tt.wantMsg)
			}
		})
	}

	t.Run("missing file", func(t *testing.T) {
		t.Parallel()
		_, err := Load(filepath.Join(t.TempDir(), "nope.json"))
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Load error = %v, want os.ErrNotExist", err)
		}
	})
}

func TestDurationUnmarshalJSON(t *testing.T) {
	tests := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{in: `"5s"`, want: 5 * time.Second},
		{in: `"500ms"`, want: 500 * time.Millisecond},
		{in: `"1m30s"`, want: 90 * time.Second},
		{in: `"5 parsecs"`, wantErr: true},
		{in: `"5"`, wantErr: true}, // no unit
		{in: `""`, wantErr: true},
		{in: `5`, wantErr: true},
		{in: `null`, wantErr: true},
		{in: `true`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			var d Duration
			err := d.UnmarshalJSON([]byte(tt.in))
			if (err != nil) != tt.wantErr {
				t.Fatalf("UnmarshalJSON(%s) error = %v, wantErr %v", tt.in, err, tt.wantErr)
			}
			if !tt.wantErr && d.Duration != tt.want {
				t.Errorf("UnmarshalJSON(%s) = %v, want %v", tt.in, d.Duration, tt.want)
			}
		})
	}
}

// A backend URL with a password must be rejected without repeating the
// password, including when url.Parse itself fails.
func TestBackendPasswordNotEchoed(t *testing.T) {
	for _, u := range []string{
		"http://user:s3cret@h:9000",
		"http://user:s3cret@h:9000/path?q#f",
		"http://user:s3cret@h:bad",
		"http://user:s3cret@[::1",
	} {
		t.Run(u, func(t *testing.T) {
			t.Parallel()
			_, err := load(t, doc(`{"url":"`+u+`"}`, okHealth, ""))
			// The file path is left out: t.TempDir names it after the subtest,
			// which contains the URL.
			var fe *FieldError
			if !errors.As(err, &fe) {
				t.Fatalf("Load error = %v, want a *FieldError", err)
			}
			if strings.Contains(fe.Error(), "s3cret") {
				t.Errorf("error repeats the password: %v", fe)
			}
		})
	}
}
