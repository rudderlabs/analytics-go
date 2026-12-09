package analytics

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestConfigRequiresDataPlaneUrl(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cfg   Config
		field string
	}{
		{"zero value", Config{}, "DataPlaneUrl"},
		{"whitespace", Config{DataPlaneUrl: "   "}, "DataPlaneUrl"},
		{"whitespace overrides endpoint", Config{DataPlaneUrl: "  ", Endpoint: "https://dataplane.example.com"}, "DataPlaneUrl"},
		{"missing scheme", Config{DataPlaneUrl: "dataplane.example.com"}, "DataPlaneUrl"},
		{"scheme only", Config{DataPlaneUrl: "https://"}, "DataPlaneUrl"},
		{"scheme and slashes only", Config{DataPlaneUrl: "https:///"}, "DataPlaneUrl"},
		{"port without host", Config{DataPlaneUrl: "http://:8090"}, "DataPlaneUrl"},
		{"query string", Config{DataPlaneUrl: "https://dataplane.example.com/prefix?tenant=a"}, "DataPlaneUrl"},
		{"empty query", Config{DataPlaneUrl: "https://dataplane.example.com/prefix?"}, "DataPlaneUrl"},
		{"fragment", Config{DataPlaneUrl: "https://dataplane.example.com/prefix#section"}, "DataPlaneUrl"},
		{"empty fragment", Config{DataPlaneUrl: "https://dataplane.example.com/prefix#"}, "DataPlaneUrl"},
		{"unsupported scheme", Config{DataPlaneUrl: "ftp://dataplane.example.com"}, "DataPlaneUrl"},
		{"invalid endpoint", Config{Endpoint: "://bad"}, "Endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.validate()
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			e, ok := err.(ConfigError)
			if !ok {
				t.Fatalf("expected ConfigError, got %T: %v", err, err)
			}
			if !strings.HasPrefix(e.Reason, tc.field+" ") {
				t.Errorf("wrong field in reason %q, want %s", e.Reason, tc.field)
			}
			if e.Field != tc.field {
				t.Fatalf("expected field %q, got %q (%v)", tc.field, e.Field, e)
			}
		})
	}
}

func TestConfigValidDataPlaneUrl(t *testing.T) {
	for _, cfg := range []Config{
		{DataPlaneUrl: "https://dataplane.example.com"},
		{DataPlaneUrl: "https://dataplane.example.com/"},
		{DataPlaneUrl: "http://localhost:8080/prefix/"},
		{Endpoint: "https://dataplane.example.com"},
	} {
		if err := cfg.validate(); err != nil {
			t.Errorf("validating valid config %+v failed: %v", cfg, err)
		}
	}
}

func TestConfigInvalidInterval(t *testing.T) {
	c := Config{
		DataPlaneUrl: "https://dataplane.example.com",
		Interval:     -1 * time.Second,
	}

	if err := c.validate(); err == nil {
		t.Error("no error returned when validating a malformed config")

	} else if e, ok := err.(ConfigError); !ok {
		t.Error("invalid error returned when checking a malformed config:", err)

	} else if e.Field != "Interval" || e.Value.(time.Duration) != (-1*time.Second) {
		t.Error("invalid field error reported:", e)
	}
}

func TestConfigInvalidBatchSize(t *testing.T) {
	c := Config{
		DataPlaneUrl: "https://dataplane.example.com",
		BatchSize:    -1,
	}

	if err := c.validate(); err == nil {
		t.Error("no error returned when validating a malformed config")

	} else if e, ok := err.(ConfigError); !ok {
		t.Error("invalid error returned when checking a malformed config:", err)

	} else if e.Field != "BatchSize" || e.Value.(int) != -1 {
		t.Error("invalid field error reported:", e)
	}
}

func TestConfigMaxMessageBytesHardLimit(t *testing.T) {
	c := Config{
		DataPlaneUrl:    "https://dataplane.example.com",
		MaxMessageBytes: 5000000, // 5 MB > 4 MB limit
	}

	if err := c.validate(); err == nil {
		t.Error("no error returned when validating a malformed config")

	} else if e, ok := err.(ConfigError); !ok {
		t.Error("invalid error returned when checking a malformed config:", err)

	} else if e.Field != "MaxMessageBytes" || e.Value.(int) != 5000000 {
		t.Error("invalid field error reported:", e)
	}
}

func TestConfigMaxBatchBytesHardLimit(t *testing.T) {
	c := Config{
		DataPlaneUrl:  "https://dataplane.example.com",
		MaxBatchBytes: 5000000, // 5 MB > 4 MB limit
	}

	if err := c.validate(); err == nil {
		t.Error("no error returned when validating a malformed config")

	} else if e, ok := err.(ConfigError); !ok {
		t.Error("invalid error returned when checking a malformed config:", err)

	} else if e.Field != "MaxBatchBytes" || e.Value.(int) != 5000000 {
		t.Error("invalid field error reported:", e)
	}
}

func TestNormalizedDataPlaneRequestURL(t *testing.T) {
	var requestURL string
	client, f := newFlushClient(t, Config{
		DataPlaneUrl: " https://host/path/ ",
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			requestURL = r.URL.String()
			return testTransportOK.RoundTrip(r)
		}),
	})
	defer client.Close()
	if err := client.Enqueue(Track{UserId: "a", Event: "b"}); err != nil {
		t.Fatal(err)
	}
	if err := f.Flush(flushCtx(t)); err != nil {
		t.Fatal(err)
	}
	if requestURL != "https://host/path/v1/batch" {
		t.Fatalf("unexpected batch URL %q", requestURL)
	}
}

func TestDeliveryDefaults(t *testing.T) {
	cfg := makeConfig(Config{})
	if cfg.maxRetryDuration != 45*time.Second || cfg.maxElapsedTime != 300*time.Second {
		t.Fatalf("unexpected foreground/elapsed budgets %v/%v", cfg.maxRetryDuration, cfg.maxElapsedTime)
	}
	if cap := cfg.RetryAfter(24); cap != 10*time.Second {
		t.Fatalf("default backoff cap %v, want 10s", cap)
	}
}
