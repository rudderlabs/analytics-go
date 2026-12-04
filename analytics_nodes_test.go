package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// usersForTwoNodes returns one user ID per node for a two-node cluster, using
// the same AnonymousId "anon" in both messages.
func usersForTwoNodes(t *testing.T) (string, string) {
	t.Helper()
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
	return user0, user1
}

func TestClientStalledNodeDoesNotStarveHealthyNode(t *testing.T) {
	var node1Hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cluster-info" {
			_, _ = w.Write([]byte(`{"nodeCount":2}`))
			return
		}
		if r.Header.Get("RS-targetNode") == "0" {
			// Send 503 headers, then stall the body until the client gives up.
			w.Header().Set("Content-Length", "64")
			w.WriteHeader(http.StatusServiceUnavailable)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		atomic.AddInt32(&node1Hits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	successes := make(chan Message, 4)
	cli, err := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl:     server.URL,
		Interval:         time.Hour,
		BatchSize:        2,
		maxRetryDuration: 300 * time.Millisecond,
		RetryAfter:       func(int) time.Duration { return 10 * time.Millisecond },
		Logger:           testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			func(m Message) { successes <- m },
			func(Message, error) {},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cli.(*client).totalNodes.Store(2)

	user0, user1 := usersForTwoNodes(t)
	if err := cli.Enqueue(Track{UserId: user0, AnonymousId: "anon", Event: "StalledNodeEvent"}); err != nil {
		t.Fatal(err)
	}
	if err := cli.Enqueue(Track{UserId: user1, AnonymousId: "anon", Event: "HealthyNodeEvent"}); err != nil {
		t.Fatal(err)
	}

	if err := cli.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if err := cli.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if got := atomic.LoadInt32(&node1Hits); got != 1 {
		t.Fatalf("expected healthy node 1 to receive 1 request inside the foreground cycle, got %d", got)
	}
	if got := len(successes); got != 1 {
		t.Fatalf("expected 1 success callback for healthy node 1, got %d", got)
	}
}

func TestClientCloseRetriesClusterDiscoveryAfter451(t *testing.T) {
	var posts, lookups int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cluster-info" {
			if atomic.AddInt32(&lookups, 1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"nodeCount":1}`))
			return
		}
		if atomic.AddInt32(&posts, 1) == 1 {
			w.WriteHeader(http.StatusUnavailableForLegalReasons)
			_, _ = w.Write([]byte(`{"error":"stale route"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	successes := make(chan Message, 1)
	failures := make(chan error, 1)
	cli, err := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl:     server.URL,
		Interval:         time.Hour,
		maxRetryDuration: 5 * time.Second,
		Logger:           testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			func(m Message) { successes <- m },
			func(_ Message, e error) { failures <- e },
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := cli.Enqueue(Track{UserId: "u1", Event: "RoutingChange"}); err != nil {
		t.Fatal(err)
	}
	// Close drains the queue; the 451 refresh must retry the failed lookup.
	if err := cli.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if got := atomic.LoadInt32(&lookups); got < 2 {
		t.Fatalf("expected cluster discovery to retry during Close, got %d lookups", got)
	}
	select {
	case e := <-failures:
		t.Fatalf("expected delivery after the routing change, got failure: %v", e)
	default:
	}
	if got := len(successes); got != 1 {
		t.Fatalf("expected 1 success callback, got %d", got)
	}
}

func TestClientForegroundCycleEndReportsLastAPIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cluster-info" {
			_, _ = w.Write([]byte(`{"nodeCount":1}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"overloaded"}`))
	}))
	defer server.Close()

	failures := make(chan error, 1)
	cli, err := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl:     server.URL,
		Interval:         time.Hour,
		maxRetryDuration: 100 * time.Millisecond,
		RetryAfter:       func(int) time.Duration { return time.Second },
		Logger:           testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			nil,
			func(_ Message, e error) {
				select {
				case failures <- e:
				default:
				}
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	if err := cli.Enqueue(Track{UserId: "u1", Event: "CycleEnd"}); err != nil {
		t.Fatal(err)
	}
	if err := cli.Flush(flushCtx(t)); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	got := <-failures
	var apiErr APIError
	if !errors.As(got, &apiErr) {
		t.Fatalf("expected the last APIError at the end of the foreground cycle, got %T: %v", got, got)
	}
	if apiErr.StatusCode != http.StatusServiceUnavailable || apiErr.Reason != "overloaded" {
		t.Fatalf("expected 503 overloaded, got %+v", apiErr)
	}
}

func TestClientEmptyTruncatedBodyKeepsReasonEmpty(t *testing.T) {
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
		_, _ = buf.WriteString("HTTP/1.1 401 Unauthorized\r\nContent-Type: application/json\r\nContent-Length: 50\r\n\r\n")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	defer server.Close()

	errchan := make(chan error, 1)
	cli, err := NewWithConfig(WRITE_KEY, Config{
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
	if err := cli.Enqueue(Track{UserId: "u1", Event: "EmptyTruncated401"}); err != nil {
		t.Fatal(err)
	}
	if err := cli.Close(); err != nil {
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
	if apiErr.Reason != "" {
		t.Fatalf("expected empty Reason when the server sent no text, got %q", apiErr.Reason)
	}
	if apiErr.ReadErr == nil {
		t.Fatal("expected ReadErr to keep the local read error")
	}
}

func enqueueTwoNodeBatch(t *testing.T, cfg Config, users ...string) Client {
	t.Helper()
	cfg.Interval = time.Hour
	cfg.DisableGzip = true
	cli, err := NewWithConfig(WRITE_KEY, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	cli.(*client).totalNodes.Store(2)
	for _, user := range users {
		if err := cli.Enqueue(Track{UserId: user, AnonymousId: "anon", Event: "Route"}); err != nil {
			t.Fatal(err)
		}
	}
	return cli
}

func TestNodeSendsRespectRequestLimit(t *testing.T) {
	var active, requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		if active.Add(1) > 1 {
			t.Error("overlapping node requests with a limit of one")
		}
		defer active.Add(-1)
		time.Sleep(30 * time.Millisecond)
	}))
	defer server.Close()
	a, b := usersForTwoNodes(t)
	cli := enqueueTwoNodeBatch(t, Config{DataPlaneUrl: server.URL, maxConcurrentRequests: 1}, a, b)
	if err := cli.Flush(flushCtx(t)); err != nil {
		t.Fatal(err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("got %d requests, want 2", got)
	}
}

func TestRetryRegroupsMessagesAfterSiblingRefresh(t *testing.T) {
	// These users hash to different nodes with two nodes. After the resize,
	// moving1 changes from node 1 to node 2.
	const stationary, moving = "stat0", "moving1"
	started := make(chan struct{})
	moved := make(chan struct{})
	var delivered atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cluster-info" {
			fmt.Fprint(w, `{"nodeCount":3}`)
			return
		}
		var batch struct {
			Batch []struct {
				UserID string `json:"userId"`
			} `json:"batch"`
		}
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil || len(batch.Batch) != 1 {
			t.Errorf("unexpected batch: %+v, %v", batch, err)
			return
		}
		user := batch.Batch[0].UserID
		if r.Header.Get("RS-nodeCount") == "2" {
			if user == stationary {
				select {
				case <-started:
				case <-r.Context().Done():
					return
				}
				w.WriteHeader(http.StatusUnavailableForLegalReasons)
				return
			}
			close(started)
			select {
			case <-moved:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		want := strconv.FormatUint(uint64(crc32.ChecksumIEEE([]byte(user+":anon"))%3), 10)
		if got := r.Header.Get("RS-targetNode"); got != want {
			t.Errorf("target for %s: got %s, want %s", user, got, want)
		}
		delivered.Add(1)
		if user == stationary {
			close(moved)
		}
	}))
	defer server.Close()
	cli := enqueueTwoNodeBatch(t, Config{DataPlaneUrl: server.URL, RetryAfter: func(int) time.Duration { return 0 }}, stationary, moving)
	if err := cli.Flush(flushCtx(t)); err != nil {
		t.Fatal(err)
	}
	if got := delivered.Load(); got != 2 {
		t.Fatalf("delivered %d events, want 2", got)
	}
}
