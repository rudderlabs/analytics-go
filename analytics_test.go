package analytics

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Helper type used to implement the io.Reader interface on function values.
type readFunc func([]byte) (int, error)

func (f readFunc) Read(b []byte) (int, error) { return f(b) }

// Helper type used to implement the http.RoundTripper interface on function
// values.
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (f roundTripperFunc) CancelRequest(r *http.Request) {}

// Instances of this type are used to mock the client callbacks in unit tests.
type testCallback struct {
	success func(Message)
	failure func(Message, error)
}

func (c testCallback) Success(m Message) {
	if c.success != nil {
		c.success(m)
	}
}

func (c testCallback) Failure(m Message, e error) {
	if c.failure != nil {
		c.failure(m, e)
	}
}

// Instances of this type are used to mock the client logger in unit tests.
type testLogger struct {
	logf   func(string, ...interface{})
	errorf func(string, ...interface{})
}

func (l testLogger) Logf(format string, args ...interface{}) {
	if l.logf != nil {
		l.logf(format, args...)
	}
}

func (l testLogger) Errorf(format string, args ...interface{}) {
	if l.errorf != nil {
		l.errorf(format, args...)
	}
}

var _ Message = (*testErrorMessage)(nil)

// Instances of this type are used to force message validation errors in unit
// tests.
type testErrorMessage struct{}

func (m testErrorMessage) Validate() error { return errorTest }

const fixtureVersion = "__VERSION__"

var (
	// A control error returned by mock functions to emulate a failure.
	errorTest = errors.New("test error")

	// HTTP transport that always succeeds.
	testTransportOK = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			Status:     http.StatusText(http.StatusOK),
			StatusCode: http.StatusOK,
			Proto:      r.Proto,
			ProtoMajor: r.ProtoMajor,
			ProtoMinor: r.ProtoMinor,
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    r,
		}, nil
	})

	// HTTP transport that sleeps for a little while and eventually succeeds.
	testTransportDelayed = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		time.Sleep(10 * time.Millisecond)
		return testTransportOK.RoundTrip(r)
	})

	// HTTP transport that always returns a 400.
	testTransportBadRequest = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			Status:     http.StatusText(http.StatusBadRequest),
			StatusCode: http.StatusBadRequest,
			Proto:      r.Proto,
			ProtoMajor: r.ProtoMajor,
			ProtoMinor: r.ProtoMinor,
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    r,
		}, nil
	})

	// HTTP transport that always returns a 400 with an erroring body reader.
	testTransportBodyError = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			Status:     http.StatusText(http.StatusBadRequest),
			StatusCode: http.StatusBadRequest,
			Proto:      r.Proto,
			ProtoMajor: r.ProtoMajor,
			ProtoMinor: r.ProtoMinor,
			Body:       io.NopCloser(readFunc(func(b []byte) (int, error) { return 0, errorTest })),
			Request:    r,
		}, nil
	})

	// HTTP transport that always return an error.
	testTransportError = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return nil, errorTest
	})

	WRITE_KEY      = "WRITE_KEY"
	DATA_PLANE_URL = "https://dataplane.example.com"
)

func fixture(name string) string {
	f, err := os.Open(filepath.Join("fixtures", name))
	if err != nil {
		panic(err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		panic(err)
	}
	return strings.ReplaceAll(string(b), `"`+fixtureVersion+`"`, `"`+Version+`"`)
}

func mockId() string { return "I'm unique" }

func mockTime() time.Time {
	// time.Unix(0, 0) fails on Circle
	return time.Date(2009, time.November, 10, 23, 0, 0, 0, time.UTC)
}

func mockServer() (chan []byte, *httptest.Server) {
	done := make(chan []byte, 1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := bytes.NewBuffer(nil)
		if r.Header.Get("Content-Encoding") == "gzip" {
			reader, _ := gzip.NewReader(r.Body)
			defer reader.Close()
			io.Copy(buf, reader)
		} else {
			io.Copy(buf, r.Body)
		}

		var v interface{}
		err := json.Unmarshal(buf.Bytes(), &v)
		if err != nil {
			panic(err)
		}

		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			panic(err)
		}

		done <- b
	}))

	return done, server
}

func AreEqualJSON(s1, s2 string) (bool, error) {
	var o1 interface{}
	var o2 interface{}

	var err error
	err = json.Unmarshal([]byte(s1), &o1)
	if err != nil {
		return false, fmt.Errorf("Error mashalling string 1 :: %s", err.Error())
	}
	err = json.Unmarshal([]byte(s2), &o2)
	if err != nil {
		return false, fmt.Errorf("Error mashalling string 2 :: %s", err.Error())
	}

	return reflect.DeepEqual(o1, o2), nil
}

func ExampleTrack() {
	body, server := mockServer()
	defer server.Close()
	client, _ := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: server.URL,
		BatchSize:    1,
		now:          mockTime,
		uid:          mockId,
	})
	defer client.Close()

	client.Enqueue(Track{
		Event:       "Download",
		UserId:      "123456",
		AnonymousId: "789012",
		Properties: Properties{
			"application": "Rudder Desktop",
			"version":     "1.1.0",
			"platform":    "osx",
		},
	})

	result := strings.ReplaceAll(string(<-body), `"`+Version+`"`, `"`+fixtureVersion+`"`)
	fmt.Printf("%s\n", result)
	// Output:
	// {
	//   "batch": [
	//     {
	//       "anonymousId": "789012",
	//       "channel": "server",
	//       "context": {
	//         "library": {
	//           "name": "analytics-go",
	//           "version": "__VERSION__"
	//         }
	//       },
	//       "event": "Download",
	//       "messageId": "I'm unique",
	//       "originalTimestamp": "2009-11-10T23:00:00Z",
	//       "properties": {
	//         "application": "Rudder Desktop",
	//         "platform": "osx",
	//         "version": "1.1.0"
	//       },
	//       "sentAt": "2009-11-10T23:00:00Z",
	//       "type": "track",
	//       "userId": "123456"
	//     }
	//   ]
	// }
}

func TestClientReportsVersion(t *testing.T) {
	userAgent := make(chan string, 1)
	transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		userAgent <- r.UserAgent()
		return testTransportOK.RoundTrip(r)
	})

	client, err := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: DATA_PLANE_URL,
		Transport:    transport,
		BatchSize:    1,
		DisableGzip:  true,
	})
	if err != nil {
		t.Fatal("creating client:", err)
	}
	if err := client.Enqueue(Track{UserId: "user-123", Event: "Version Test"}); err != nil {
		t.Fatal("enqueuing event:", err)
	}
	if err := client.Close(); err != nil {
		t.Fatal("closing client:", err)
	}

	expected := "analytics-go (version: " + Version + ")"
	if actual := <-userAgent; actual != expected {
		t.Errorf("invalid User-Agent: expected %q, received %q", expected, actual)
	}
}

func TestEnqueue(t *testing.T) {
	tests := map[string]struct {
		ref string
		msg Message
	}{
		"alias": {
			fixture("test-enqueue-alias.json"),
			Alias{PreviousId: "A", UserId: "B"},
		},

		"group": {
			fixture("test-enqueue-group.json"),
			Group{GroupId: "A", UserId: "B", AnonymousId: "C"},
		},

		"identify": {
			fixture("test-enqueue-identify.json"),
			Identify{UserId: "B"},
		},

		"page": {
			fixture("test-enqueue-page.json"),
			Page{Name: "A", UserId: "B", AnonymousId: "C"},
		},

		"screen": {
			fixture("test-enqueue-screen.json"),
			Screen{Name: "A", UserId: "B", AnonymousId: "C"},
		},

		"track": {
			fixture("test-enqueue-track.json"),
			Track{
				Event:       "Download",
				UserId:      "123456",
				AnonymousId: "789012",
				Properties: Properties{
					"application": "Rudder Desktop",
					"version":     "1.1.0",
					"platform":    "osx",
				},
			},
		},
		"*alias": {
			fixture("test-enqueue-alias.json"),
			&Alias{PreviousId: "A", UserId: "B"},
		},

		"*group": {
			fixture("test-enqueue-group.json"),
			&Group{GroupId: "A", UserId: "B", AnonymousId: "C"},
		},

		"*identify": {
			fixture("test-enqueue-identify.json"),
			&Identify{UserId: "B"},
		},

		"*page": {
			fixture("test-enqueue-page.json"),
			&Page{Name: "A", UserId: "B", AnonymousId: "C"},
		},

		"*screen": {
			fixture("test-enqueue-screen.json"),
			&Screen{Name: "A", UserId: "B", AnonymousId: "C"},
		},

		"*track": {
			fixture("test-enqueue-track.json"),
			&Track{
				Event:       "Download",
				UserId:      "123456",
				AnonymousId: "789012",
				Properties: Properties{
					"application": "Rudder Desktop",
					"version":     "1.1.0",
					"platform":    "osx",
				},
			},
		},
	}

	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: server.URL,
		Verbose:      true,
		Logger:       t,
		BatchSize:    1,
		now:          mockTime,
		uid:          mockId,
	})
	defer client.Close()

	for name, test := range tests {
		if err := client.Enqueue(test.msg); err != nil {
			t.Error(err)
			return
		}

		res := string(<-body)
		if areEqual, _ := AreEqualJSON(res, test.ref); areEqual == false {
			t.Errorf("%s: invalid response:\n- expected %s\n- received: %s", name, test.ref, res)
		}
	}
}

var _ Message = (*customMessage)(nil)

type customMessage struct{}

func (c *customMessage) Validate() error {
	return nil
}

func TestEnqueuingCustomTypeFails(t *testing.T) {
	client, err := New(WRITE_KEY, DATA_PLANE_URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	err = client.Enqueue(&customMessage{})

	if err.Error() != "messages with custom types cannot be enqueued: *analytics.customMessage" {
		t.Errorf("invalid/missing error when queuing unsupported message: %v", err)
	}
}

func TestEnqueuingNilMessageFails(t *testing.T) {
	client, err := New(WRITE_KEY, DATA_PLANE_URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	for _, msg := range []Message{nil, (*Track)(nil)} {
		err := client.Enqueue(msg)
		if err == nil || err.Error() != "messages with custom types cannot be enqueued: <nil>" {
			t.Errorf("invalid/missing error when queuing nil message %T: %v", msg, err)
		}
	}
}

func TestNewRequiresDataPlaneUrl(t *testing.T) {
	for _, raw := range []string{"", "   ", "https://", "dataplane.example.com"} {
		client, err := New(WRITE_KEY, raw)
		if err == nil {
			client.Close()
			t.Fatalf("expected error for dataPlaneUrl %q", raw)
		}
		if client != nil {
			t.Fatalf("expected nil client for dataPlaneUrl %q", raw)
		}
		if _, ok := err.(ConfigError); !ok {
			t.Fatalf("expected ConfigError for %q, got %T: %v", raw, err, err)
		}
	}
}

func TestTrackWithInterval(t *testing.T) {
	const interval = 100 * time.Millisecond
	ref := fixture("test-interval-track.json")

	body, server := mockServer()
	defer server.Close()

	t0 := time.Now()

	client, _ := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: server.URL,
		Interval:     interval,
		Verbose:      true,
		Logger:       t,
		now:          mockTime,
		uid:          mockId,
	})
	defer client.Close()

	client.Enqueue(Track{
		Event:       "Download",
		UserId:      "123456",
		AnonymousId: "789012",
		Properties: Properties{
			"application": "Rudder Desktop",
			"version":     "1.1.0",
			"platform":    "osx",
		},
	})

	// Will flush in 100 milliseconds
	res := string(<-body)
	if areEqual, _ := AreEqualJSON(res, ref); areEqual == false {
		t.Errorf("invalid response:\n- expected %s\n- received: %s", ref, res)
	}

	if t1 := time.Now(); t1.Sub(t0) < interval {
		t.Error("the flushing interval is too short:", interval)
	}
}

func TestTrackWithTimestamp(t *testing.T) {
	ref := fixture("test-timestamp-track.json")

	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: server.URL,
		Verbose:      true,
		Logger:       t,
		BatchSize:    1,
		now:          mockTime,
		uid:          mockId,
	})
	defer client.Close()

	client.Enqueue(Track{
		Event:       "Download",
		UserId:      "123456",
		AnonymousId: "789012",
		Properties: Properties{
			"application": "Rudder Desktop",
			"version":     "1.1.0",
			"platform":    "osx",
		},
		OriginalTimestamp: time.Date(2015, time.July, 10, 23, 0, 0, 0, time.UTC),
	})

	res := string(<-body)
	if areEqual, _ := AreEqualJSON(res, ref); areEqual == false {
		t.Errorf("invalid response:\n- expected %s\n- received: %s", ref, res)
	}
}

func TestEnableGzipSupport(t *testing.T) {
	ref := fixture("test-messageid-track.json")

	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: server.URL,
		Verbose:      true,
		Logger:       t,
		BatchSize:    1,
		now:          mockTime,
		uid:          mockId,
	})
	defer client.Close()

	client.Enqueue(Track{
		Event:       "Download",
		UserId:      "123456",
		AnonymousId: "789012",
		Properties: Properties{
			"application": "Rudder Desktop",
			"version":     "1.1.0",
			"platform":    "osx",
		},
		MessageId: "abc",
	})

	res := string(<-body)
	if areEqual, _ := AreEqualJSON(res, ref); areEqual == false {
		t.Errorf("invalid response:\n- expected %s\n- received: %s", ref, res)
	}
}

func TestDisableGzipSupport(t *testing.T) {
	ref := fixture("test-messageid-track.json")

	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: server.URL,
		Verbose:      true,
		Logger:       t,
		BatchSize:    1,
		now:          mockTime,
		uid:          mockId,
		DisableGzip:  true,
	})
	defer client.Close()

	client.Enqueue(Track{
		Event:       "Download",
		UserId:      "123456",
		AnonymousId: "789012",
		Properties: Properties{
			"application": "Rudder Desktop",
			"version":     "1.1.0",
			"platform":    "osx",
		},
		MessageId: "abc",
	})

	res := string(<-body)
	if areEqual, _ := AreEqualJSON(res, ref); areEqual == false {
		t.Errorf("invalid response:\n- expected %s\n- received: %s", ref, res)
	}
}

func TestTrackWithMessageId(t *testing.T) {
	ref := fixture("test-messageid-track.json")

	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: server.URL,
		Verbose:      true,
		Logger:       t,
		BatchSize:    1,
		now:          mockTime,
		uid:          mockId,
	})
	defer client.Close()

	client.Enqueue(Track{
		Event:       "Download",
		UserId:      "123456",
		AnonymousId: "789012",
		Properties: Properties{
			"application": "Rudder Desktop",
			"version":     "1.1.0",
			"platform":    "osx",
		},
		MessageId: "abc",
	})

	res := string(<-body)
	if areEqual, _ := AreEqualJSON(res, ref); areEqual == false {
		t.Errorf("invalid response:\n- expected %s\n- received: %s", ref, res)
	}
}

func TestTrackWithContext(t *testing.T) {
	ref := fixture("test-context-track.json")

	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: server.URL,
		Verbose:      true,
		Logger:       t,
		BatchSize:    1,
		now:          mockTime,
		uid:          mockId,
	})
	defer client.Close()

	client.Enqueue(Track{
		Event:       "Download",
		UserId:      "123456",
		AnonymousId: "789012",
		Properties: Properties{
			"application": "Rudder Desktop",
			"version":     "1.1.0",
			"platform":    "osx",
		},
		Context: &Context{
			Extra: map[string]interface{}{
				"whatever": "here",
			},
		},
	})

	res := string(<-body)
	if areEqual, _ := AreEqualJSON(res, ref); areEqual == false {
		t.Errorf("invalid response:\n- expected %s\n- received: %s", ref, res)
	}
}

func TestEnqueueAppliesDefaultContext(t *testing.T) {
	defaults := &Context{
		App:     AppInfo{Name: "default app", Version: "1.0"},
		Locale:  "en",
		Library: LibraryInfo{Name: "configured library"},
		Traits:  Traits{"plan": "free", "account": "default"},
		Extra:   map[string]interface{}{"region": "eu", "source": "default"},
	}
	messageContext := &Context{
		App:     AppInfo{Name: "event app"},
		Library: LibraryInfo{Name: "event library"},
		Traits:  Traits{"plan": "pro"},
		Extra:   map[string]interface{}{"source": "event"},
	}
	config := Config{DefaultContext: defaults}
	msg := Track{Event: "test", UserId: "user"}
	library := map[string]interface{}{"name": "analytics-go", "version": Version}

	r := runHook(t, config, msg)
	assertHookSent(t, r, 1)
	want := map[string]interface{}{
		"app":     map[string]interface{}{"name": "default app", "version": "1.0"},
		"locale":  "en",
		"library": library,
		"traits":  map[string]interface{}{"plan": "free", "account": "default"},
		"region":  "eu",
		"source":  "default",
	}
	if got := r.wire[0]["context"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("context without event overrides = %#v, want %#v", got, want)
	}

	msg.Context = messageContext
	config.BeforeEnqueue = editHook(func(event *Track) {
		if event.Context.Locale != "en" {
			t.Error("beforeEnqueue did not receive the default locale")
		}
		event.Context.Extra["source"] = "hook"
	})
	r = runHook(t, config, msg)
	assertHookSent(t, r, 1)
	want["app"] = map[string]interface{}{"name": "event app", "version": "1.0"}
	want["traits"] = map[string]interface{}{"plan": "pro", "account": "default"}
	want["source"] = "hook"
	if got := r.wire[0]["context"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("context with event overrides = %#v, want %#v", got, want)
	}
	if defaults.Library.Name != "configured library" || defaults.Extra["source"] != "default" ||
		messageContext.Library.Name != "event library" || messageContext.Extra["source"] != "event" {
		t.Fatal("enqueue changed the original default or event context")
	}
}

func TestEnqueueKeepsEventContextExtraPrecedence(t *testing.T) {
	config := Config{DefaultContext: &Context{
		App: AppInfo{Name: "default app", Version: "1.0"},
	}}
	for _, test := range []struct {
		name string
		app  AppInfo
		want map[string]interface{}
	}{
		{
			name: "event extra takes precedence over default app",
			want: map[string]interface{}{"name": "extra app"},
		},
		{
			name: "typed event app takes precedence over event extra",
			app:  AppInfo{Name: "typed app"},
			want: map[string]interface{}{"name": "typed app", "version": "1.0"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			msg := Track{Event: "test", UserId: "user", Context: &Context{
				App: test.app,
				Extra: map[string]interface{}{
					"app":     map[string]interface{}{"name": "extra app"},
					"library": map[string]interface{}{"name": "extra library"},
				},
			}}
			r := runHook(t, config, msg)
			assertHookSent(t, r, 1)
			context := r.wire[0]["context"].(map[string]interface{})
			if got := context["app"]; !reflect.DeepEqual(got, test.want) {
				t.Fatalf("context.app = %#v, want %#v", got, test.want)
			}
			library := map[string]interface{}{"name": "analytics-go", "version": Version}
			if got := context["library"]; !reflect.DeepEqual(got, library) {
				t.Fatalf("context.library = %#v, want %#v", got, library)
			}
		})
	}
}

func TestTrackMany(t *testing.T) {
	ref := fixture("test-many-track.json")

	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: server.URL,
		Verbose:      true,
		Logger:       t,
		BatchSize:    3,
		now:          mockTime,
		uid:          mockId,
	})
	defer client.Close()

	for i := 0; i < 5; i++ {
		client.Enqueue(Track{
			Event:       "Download",
			UserId:      "123456",
			AnonymousId: "789012",
			Properties: Properties{
				"application": "Rudder Desktop",
				"version":     i,
			},
		})
	}

	res := string(<-body)
	if areEqual, _ := AreEqualJSON(res, ref); areEqual == false {
		t.Errorf("invalid response:\n- expected %s\n- received: %s", ref, res)
	}
}

func TestTrackWithIntegrations(t *testing.T) {
	ref := fixture("test-integrations-track.json")

	body, server := mockServer()
	defer server.Close()

	client, _ := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: server.URL,
		Verbose:      true,
		Logger:       t,
		BatchSize:    1,
		now:          mockTime,
		uid:          mockId,
	})
	defer client.Close()

	client.Enqueue(Track{
		Event:       "Download",
		UserId:      "123456",
		AnonymousId: "789012",
		Properties: Properties{
			"application": "Rudder Desktop",
			"version":     "1.1.0",
			"platform":    "osx",
		},
		Integrations: Integrations{
			"All":      true,
			"Intercom": false,
			"Mixpanel": true,
		},
	})

	res := string(<-body)
	if areEqual, _ := AreEqualJSON(res, ref); areEqual == false {
		t.Errorf("invalid response:\n- expected %s\n- received: %s", ref, res)
	}
}

func TestClientCloseTwice(t *testing.T) {
	client, err := New(WRITE_KEY, DATA_PLANE_URL)
	if err != nil {
		t.Fatal(err)
	}

	if err := client.Close(); err != nil {
		t.Error("closing a client should not a return an error")
	}

	if err := client.Close(); err != ErrClosed {
		t.Error("closing a client a second time should return ErrClosed:", err)
	}

	if err := client.Enqueue(Track{UserId: "1", Event: "A"}); err != ErrClosed {
		t.Error("using a client after it was closed should return ErrClosed:", err)
	}
}

func TestClientConfigError(t *testing.T) {
	client, err := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: DATA_PLANE_URL,
		Interval:     -1 * time.Second,
	})

	if err == nil {
		t.Error("no error returned when creating a client with an invalid config")
	}

	if _, ok := err.(ConfigError); !ok {
		t.Errorf("invalid error type returned when creating a client with an invalid config: %T", err)
	}

	if client != nil {
		t.Error("invalid non-nil client object returned when creating a client with and invalid config:", client)
		client.Close()
	}
}

func TestClientEnqueueError(t *testing.T) {
	client, err := New(WRITE_KEY, DATA_PLANE_URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if err := client.Enqueue(testErrorMessage{}); err != errorTest {
		t.Error("invlaid error returned when queueing an invalid message:", err)
	}
}

func TestClientCallback(t *testing.T) {
	reschan := make(chan bool, 1)
	errchan := make(chan error, 1)

	client, _ := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: DATA_PLANE_URL,
		Logger:       testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			func(m Message) { reschan <- true },
			func(m Message, e error) { errchan <- e },
		},
		Transport: testTransportOK,
	})

	client.Enqueue(Track{
		UserId: "A",
		Event:  "B",
	})
	client.Close()

	select {
	case <-reschan:
	case err := <-errchan:
		t.Error("failure callback triggered:", err)
	}
}

func TestClientMarshalMessageError(t *testing.T) {
	errchan := make(chan error, 1)

	client, _ := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: DATA_PLANE_URL,
		Logger:       testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(m Message, e error) { errchan <- e },
		},
		Transport: testTransportOK,
	})

	// Functions cannot be serializable, this should break the JSON marshaling
	// and trigger the failure callback.
	client.Enqueue(Track{
		UserId:     "A",
		Event:      "B",
		Properties: Properties{"invalid": func() {}},
	})
	client.Close()

	if err := <-errchan; err == nil {
		t.Error("failure callback not triggered for unserializable message")
	} else if target := new(json.UnsupportedTypeError); !errors.As(err, &target) {
		t.Errorf("invalid error type returned by unserializable message: %T", err)
	}
}

func TestClientNewRequestError(t *testing.T) {
	client, err := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: "://localhost:80", // Malformed endpoint URL.
		Logger:       testLogger{t.Logf, t.Logf},
		Transport:    testTransportOK,
		DisableGzip:  true,
	})

	if err == nil {
		client.Close()
		t.Fatal("expected error for malformed DataPlaneUrl")
	}
	if _, ok := err.(ConfigError); !ok {
		t.Fatalf("expected ConfigError, got %T: %v", err, err)
	}
}

func TestClientRoundTripperError(t *testing.T) {
	errchan := make(chan error, 1)

	client, _ := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: DATA_PLANE_URL,
		Logger:       testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(m Message, e error) { errchan <- e },
		},
		Transport: testTransportError,
	})

	client.Enqueue(Track{UserId: "A", Event: "B"})
	client.Close()

	if err := <-errchan; err == nil {
		t.Error("failure callback not triggered for an invalid request")
	} else if e := new(url.Error); !errors.As(err, &e) {
		t.Errorf("invalid error returned by round tripper: %T: %s", err, err)
	} else if e.Err != errorTest {
		t.Errorf("invalid error returned by round tripper: %T: %s", e.Err, e.Err)
	}
}

func TestClientRetryError(t *testing.T) {
	errchan := make(chan error, 1)

	client, _ := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: DATA_PLANE_URL,
		Logger:       testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(m Message, e error) { errchan <- e },
		},
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			return nil, errorTest
		}),
		BatchSize:  1,
		RetryAfter: func(i int) time.Duration { return time.Millisecond },
	})

	client.Enqueue(Track{UserId: "A", Event: "B"})

	// Each retry should happen ~1 millisecond, this should give enough time to
	// the test to trigger the failure callback.
	time.Sleep(50 * time.Millisecond)

	if err := <-errchan; err == nil {
		t.Error("failure callback not triggered for a retry falure")
	} else if e := new(url.Error); !errors.As(err, &e) {
		t.Errorf("invalid error returned by round tripper: %T: %s", err, err)
	} else if e.Err != errorTest {
		t.Errorf("invalid error returned by round tripper: %T: %s", e.Err, e.Err)
	}

	client.Close()
}

func TestClientResponse400(t *testing.T) {
	errchan := make(chan error, 1)

	client, _ := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: DATA_PLANE_URL,
		Logger:       testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(m Message, e error) { errchan <- e },
		},
		// This HTTP transport always return 400's.
		Transport: testTransportBadRequest,
	})

	client.Enqueue(Track{UserId: "A", Event: "B"})
	client.Close()

	if err := <-errchan; err == nil {
		t.Error("failure callback not triggered for a 400 response")
	}
}

func TestClientResponseBodyError(t *testing.T) {
	errchan := make(chan error, 1)

	client, _ := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: DATA_PLANE_URL,
		Logger:       testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(m Message, e error) { errchan <- e },
		},
		// This HTTP transport always return 400's with an erroring body.
		Transport: testTransportBodyError,
	})

	client.Enqueue(Track{UserId: "A", Event: "B"})
	client.Close()

	if err := <-errchan; err == nil {
		t.Error("failure callback not triggered for a 400 response")
	} else if !errors.Is(err, errorTest) {
		t.Errorf("invalid error returned by erroring response body: %T: %s", err, err)
	} else {
		var apiErr APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
			t.Errorf("expected 400 APIError wrapping body error, got %T: %v", err, err)
		}
	}
}

func TestClientMaxConcurrentRequests(t *testing.T) {
	reschan := make(chan bool, 1)
	errchan := make(chan error, 1)

	client, _ := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: DATA_PLANE_URL,
		Logger:       testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			func(m Message) { reschan <- true },
			func(m Message, e error) { errchan <- e },
		},
		Transport: testTransportDelayed,
		// Only one concurreny request can be submitted, because the transport
		// introduces a short delay one of the uploads should fail.
		BatchSize:             1,
		maxConcurrentRequests: 1,
	})

	client.Enqueue(Track{UserId: "A", Event: "B"})
	client.Enqueue(Track{UserId: "A", Event: "B"})
	client.Close()

	if _, ok := <-reschan; !ok {
		t.Error("one of the requests should have succeeded but the result channel was empty")
	}

	if err := <-errchan; err == nil {
		t.Error("failure callback not triggered after reaching the request limit")
	} else if !errors.Is(err, ErrTooManyRequests) {
		t.Errorf("invalid error returned by erroring response body: %T: %s", err, err)
	}
}

func TestClientFailureCallbackReportsAPIErrorDetails(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"Invalid Write Key"}`))
	}))
	defer server.Close()

	errchan := make(chan error, 1)
	client, err := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: server.URL,
		BatchSize:    1,
		Logger:       testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(_ Message, e error) { errchan <- e },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Enqueue(Track{UserId: "u1", Event: "AuthTest"}); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}

	if attempts != 1 {
		t.Fatalf("expected 1 attempt for terminal 401, got %d", attempts)
	}
	got := <-errchan
	var apiErr APIError
	if !errors.As(got, &apiErr) {
		t.Fatalf("expected APIError, got %T: %v", got, got)
	}
	if apiErr.StatusCode != http.StatusUnauthorized ||
		apiErr.StatusText != "Unauthorized" ||
		apiErr.Reason != "Invalid Write Key" {
		t.Fatalf("unexpected APIError: %+v", apiErr)
	}
	if !strings.Contains(apiErr.Error(), "401") ||
		!strings.Contains(apiErr.Error(), "Unauthorized") ||
		!strings.Contains(apiErr.Error(), "Invalid Write Key") {
		t.Fatalf("APIError string missing details: %q", apiErr.Error())
	}
}

func TestClientFailureCallbackReports5xxAfterRetries(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream overloaded"}}`))
	}))
	defer server.Close()

	errchan := make(chan error, 1)
	client, err := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: server.URL,
		BatchSize:    1,
		RetryAfter:   func(int) time.Duration { return time.Millisecond },
		Logger:       testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(_ Message, e error) { errchan <- e },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Enqueue(Track{UserId: "u1", Event: "ServerErr"}); err != nil {
		t.Fatal(err)
	}
	if err := client.Flush(flushCtx(t)); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}

	if attempts != 10 {
		t.Fatalf("expected 10 retry attempts for 503, got %d", attempts)
	}
	got := <-errchan
	var apiErr APIError
	if !errors.As(got, &apiErr) {
		t.Fatalf("expected APIError, got %T: %v", got, got)
	}
	if apiErr.StatusCode != http.StatusServiceUnavailable ||
		apiErr.StatusText != "Service Unavailable" ||
		apiErr.Reason != "upstream overloaded" {
		t.Fatalf("unexpected APIError: %+v", apiErr)
	}
}

func TestClientFailureCallbackPlainTextAndEmptyBody(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statusCode int
		body       string
		wantText   string
		wantReason string
	}{
		{"plain text 405", http.StatusMethodNotAllowed, "method not allowed here", "Method Not Allowed", "method not allowed here"},
		{"empty body 403", http.StatusForbidden, "", "Forbidden", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errchan := make(chan error, 1)
			client, err := NewWithConfig(WRITE_KEY, Config{
				DataPlaneUrl: DATA_PLANE_URL,
				BatchSize:    1,
				Logger:       testLogger{t.Logf, t.Logf},
				Callback: testCallback{
					nil,
					func(_ Message, e error) { errchan <- e },
				},
				Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: tc.statusCode,
						Status:     "",
						Body:       io.NopCloser(strings.NewReader(tc.body)),
						Request:    r,
					}, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := client.Enqueue(Track{UserId: "u1", Event: "Plain"}); err != nil {
				t.Fatal(err)
			}
			if err := client.Close(); err != nil {
				t.Fatal(err)
			}
			got := <-errchan
			var apiErr APIError
			if !errors.As(got, &apiErr) {
				t.Fatalf("expected APIError, got %T: %v", got, got)
			}
			if apiErr.StatusCode != tc.statusCode || apiErr.StatusText != tc.wantText || apiErr.Reason != tc.wantReason {
				t.Fatalf("got %+v, want status=%d text=%q reason=%q", apiErr, tc.statusCode, tc.wantText, tc.wantReason)
			}
		})
	}
}

func TestClientTruncated401DoesNotRetryAndReturnsAPIError(t *testing.T) {
	var attempts int
	errchan := make(chan error, 1)
	client, err := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: DATA_PLANE_URL,
		BatchSize:    1,
		Logger:       testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(_ Message, e error) { errchan <- e },
		},
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			attempts++
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Status:     "401 Unauthorized",
				Body:       io.NopCloser(readFunc(func([]byte) (int, error) { return 0, io.ErrUnexpectedEOF })),
				Request:    r,
			}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Enqueue(Track{UserId: "u1", Event: "Truncated401"}); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}

	if attempts != 1 {
		t.Fatalf("expected 1 attempt for truncated 401, got %d", attempts)
	}
	got := <-errchan
	var apiErr APIError
	if !errors.As(got, &apiErr) {
		t.Fatalf("expected APIError, got %T: %v", got, got)
	}
	if apiErr.StatusCode != http.StatusUnauthorized || apiErr.StatusText != "Unauthorized" {
		t.Fatalf("unexpected APIError: %+v", apiErr)
	}
	if !errors.Is(got, io.ErrUnexpectedEOF) {
		t.Fatalf("expected ErrUnexpectedEOF to be wrapped, got %v", got)
	}
}

func TestClient451RespectsBatchDeadlineAndPreservesReason(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cluster-info" {
			select {
			case <-r.Context().Done():
			case <-time.After(500 * time.Millisecond):
				_, _ = w.Write([]byte(`{"nodeCount":2}`))
			}
			return
		}
		w.WriteHeader(http.StatusUnavailableForLegalReasons)
		_, _ = w.Write([]byte(`{"error":"routing table is stale"}`))
	}))
	defer server.Close()

	errchan := make(chan error, 1)
	client, err := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl:     server.URL,
		Interval:         time.Hour,
		maxRetryDuration: 80 * time.Millisecond,
		Logger:           testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(_ Message, e error) { errchan <- e },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if err := client.Enqueue(Track{UserId: "u1", Event: "ClusterRefresh"}); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if err := client.Flush(flushCtx(t)); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Flush exceeded batch deadline during 451 cluster-info refresh: %v", elapsed)
	}

	got := <-errchan
	var apiErr APIError
	if !errors.As(got, &apiErr) {
		t.Fatalf("expected APIError, got %T: %v", got, got)
	}
	if apiErr.StatusCode != http.StatusUnavailableForLegalReasons || apiErr.Reason != "routing table is stale" {
		t.Fatalf("expected preserved 451 server reason, got %+v", apiErr)
	}
}

func TestClient451CloseNotifiesAllRemainingNodes(t *testing.T) {
	var postCount int32
	second451 := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cluster-info" {
			_, _ = w.Write([]byte(`{"nodeCount":2}`))
			return
		}
		if atomic.AddInt32(&postCount, 1) == 2 {
			select {
			case second451 <- struct{}{}:
			default:
			}
		}
		w.WriteHeader(http.StatusUnavailableForLegalReasons)
		_, _ = w.Write([]byte(`{"error":"stale nodes"}`))
	}))
	defer server.Close()

	failures := make(chan error, 4)
	client, err := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl:     server.URL,
		Interval:         time.Hour,
		BatchSize:        2,
		maxRetryDuration: 20 * time.Second,
		Logger:           testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(_ Message, e error) { failures <- e },
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Pick two user IDs that hash to different buckets mod 2.
	if err := client.Enqueue(Track{UserId: "user-node-a", AnonymousId: "1", Event: "E1"}); err != nil {
		t.Fatal(err)
	}
	if err := client.Enqueue(Track{UserId: "user-node-b", AnonymousId: "2", Event: "E2"}); err != nil {
		t.Fatal(err)
	}

	<-second451
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}

	close(failures)
	count := 0
	for err := range failures {
		var apiErr APIError
		if !errors.As(err, &apiErr) || apiErr.Reason != "stale nodes" {
			t.Fatalf("unexpected failure: %v", err)
		}
		count++
	}
	if count != 2 {
		t.Fatalf("expected 2 failure callbacks across remaining nodes, got %d", count)
	}
}

func TestClientFlushThenCloseDeliversHealthySecondNode(t *testing.T) {
	var node0Hits, node1Hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cluster-info" {
			_, _ = w.Write([]byte(`{"nodeCount":2}`))
			return
		}
		target := r.Header.Get("RS-targetNode")
		if target == "0" {
			atomic.AddInt32(&node0Hits, 1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"node 0 overloaded"}`))
			return
		}
		atomic.AddInt32(&node1Hits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	successes := make(chan Message, 4)
	failures := make(chan error, 4)
	cli, err := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl:     server.URL,
		Interval:         time.Hour,
		BatchSize:        2,
		maxRetryDuration: 120 * time.Millisecond,
		RetryAfter:       func(int) time.Duration { return 500 * time.Millisecond },
		Logger:           testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			func(m Message) { successes <- m },
			func(_ Message, e error) { failures <- e },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cli.(*client).totalNodes.Store(2)

	// Pick two keys with explicit AnonymousId that deterministically hash to node 0 and node 1.
	var user0, user1 string
	for i := 0; i < 100 && (user0 == "" || user1 == ""); i++ {
		uid := fmt.Sprintf("node-user-%d", i)
		bucket := int(crc32.ChecksumIEEE([]byte(uid+":anon"))) % 2
		if bucket == 0 && user0 == "" {
			user0 = uid
		} else if bucket == 1 && user1 == "" {
			user1 = uid
		}
	}
	if user0 == "" || user1 == "" {
		t.Fatal("failed to find user IDs for both nodes")
	}

	if err := cli.Enqueue(Track{UserId: user0, AnonymousId: "anon", Event: "Node0Event"}); err != nil {
		t.Fatal(err)
	}
	if err := cli.Enqueue(Track{UserId: user1, AnonymousId: "anon", Event: "Node1Event"}); err != nil {
		t.Fatal(err)
	}

	if err := cli.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if err := cli.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if got := atomic.LoadInt32(&node1Hits); got != 1 {
		t.Fatalf("expected healthy node 1 to receive 1 request, got %d", got)
	}
	if got := len(successes); got != 1 {
		t.Fatalf("expected 1 success callback for healthy node 1, got %d", got)
	}
	if got := len(failures); got != 2 {
		t.Fatalf("want retained and final failures for node 0, got %d", got)
	}
	requireOutcome(t, <-failures, DeliveryRetrying, 1)
	requireOutcome(t, <-failures, DeliveryTerminal, 1)
}

func TestClientTruncated401BodyPreservesServerReasonAndReadErr(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cluster-info" {
			_, _ = w.Write([]byte(`{"nodeCount":1}`))
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("response writer does not support hijacking")
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack failed: %v", err)
			return
		}
		body := `{"error":"invalid write key"}`
		_, _ = buf.WriteString(fmt.Sprintf("HTTP/1.1 401 Unauthorized\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body)+50, body))
		_ = buf.Flush()
		_ = conn.Close()
	}))
	defer server.Close()

	errchan := make(chan error, 1)
	client, err := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: server.URL,
		Interval:     time.Hour,
		BatchSize:    1,
		Logger:       testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(_ Message, e error) { errchan <- e },
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := client.Enqueue(Track{UserId: "u1", Event: "Truncated401"}); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}

	got := <-errchan
	var apiErr APIError
	if !errors.As(got, &apiErr) {
		t.Fatalf("expected APIError, got %T: %v", got, got)
	}
	if apiErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", apiErr.StatusCode)
	}
	if apiErr.Reason != "invalid write key" {
		t.Fatalf("expected server reason 'invalid write key', got %q", apiErr.Reason)
	}
	if apiErr.ReadErr == nil {
		t.Fatalf("expected non-nil ReadErr on truncated body")
	}
}
