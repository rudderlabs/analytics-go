package analytics

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestNodeCountChangeMidBatchDeliversEachMessageOnce(t *testing.T) {
	const oldNodes = 3
	const messages = 30
	for _, newNodes := range []int{2, 5} {
		for _, firstGroupFails := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d to %d nodes, first group fails: %t", oldNodes, newNodes, firstGroupFails), func(t *testing.T) {
				// Node groups are sent in random map order, so repeat to cover the orders.
				for i := 0; i < 50 && !t.Failed(); i++ {
					testNodeCountChangeMidBatch(t, oldNodes, newNodes, messages, firstGroupFails)
				}
			})
		}
	}
}

func testNodeCountChangeMidBatch(t *testing.T, oldNodes, newNodes, messages int, firstGroupFails bool) {
	t.Helper()
	firstGroupUploads := 1
	if firstGroupFails {
		firstGroupUploads = 10
	}
	var mu sync.Mutex
	delivered := map[string]int{}
	succeeded := map[string]int{}
	failed := map[string]int{}
	oldUploads := 0

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cluster-info" {
			fmt.Fprintf(w, `{"nodeCount":%d}`, newNodes)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("RS-nodeCount") == strconv.Itoa(oldNodes) {
			oldUploads++
			// The cluster is resized once the first node group is finished.
			if oldUploads > firstGroupUploads {
				w.WriteHeader(http.StatusUnavailableForLegalReasons)
				return
			}
			if firstGroupFails {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		var body struct {
			Batch []struct {
				MessageId string `json:"messageId"`
			} `json:"batch"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decoding batch: %v", err)
		}
		for _, m := range body.Batch {
			delivered[m.MessageId]++
		}
	}))
	defer server.Close()

	cli, err := NewWithConfig(WRITE_KEY, Config{
		DataPlaneUrl: server.URL,
		DisableGzip:  true,
		Interval:     time.Hour,
		BatchSize:    messages,
		RetryAfter:   func(int) time.Duration { return 0 },
		Logger:       testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			success: func(m Message) {
				mu.Lock()
				defer mu.Unlock()
				succeeded[m.(Track).MessageId]++
			},
			failure: func(m Message, _ error) {
				mu.Lock()
				defer mu.Unlock()
				failed[m.(Track).MessageId]++
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cli.(*client).totalNodes.Store(int64(oldNodes))

	for i := 0; i < messages; i++ {
		id := strconv.Itoa(i)
		if err := cli.Enqueue(Track{MessageId: id, UserId: "user-" + id, AnonymousId: "anon-" + id, Event: "E"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := cli.(flusher).Flush(flushCtx(t)); err != nil {
		t.Fatal(err)
	}
	if err := cli.Close(); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if oldUploads != firstGroupUploads+1 {
		t.Fatalf("got %d uploads with the old node count, want %d", oldUploads, firstGroupUploads+1)
	}
	if firstGroupFails != (len(failed) > 0) {
		t.Errorf("got %d failed messages, first group fails: %t", len(failed), firstGroupFails)
	}
	for i := 0; i < messages; i++ {
		id := strconv.Itoa(i)
		if delivered[id] != succeeded[id] || succeeded[id]+failed[id] != 1 {
			t.Errorf("message %s: delivered %d times, reported successful %d and failed %d times", id, delivered[id], succeeded[id], failed[id])
		}
	}
}

func TestCloseDuringRetryReportsEachFailureOnce(t *testing.T) {
	const messages = 30
	for name, attempts := range map[string]int{"after the first attempt": 1, "after the last attempt": 10} {
		t.Run(name, func(t *testing.T) {
			uploads := make(chan struct{}, 100)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				uploads <- struct{}{}
			}))
			defer server.Close()

			var mu sync.Mutex
			failed := map[string]int{}
			closed := 0
			cli, err := NewWithConfig(WRITE_KEY, Config{
				DataPlaneUrl: server.URL,
				Interval:     time.Hour,
				BatchSize:    messages,
				Logger:       testLogger{t.Logf, t.Logf},
				// Only Close can end the wait after the given attempt.
				RetryAfter: func(i int) time.Duration {
					if i == attempts-1 {
						return time.Hour
					}
					return 0
				},
				Callback: testCallback{
					failure: func(m Message, err error) {
						mu.Lock()
						defer mu.Unlock()
						failed[m.(Track).MessageId]++
						if errors.Is(err, ErrClosed) {
							closed++
						}
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			cli.(*client).totalNodes.Store(3)

			for i := 0; i < messages; i++ {
				id := strconv.Itoa(i)
				if err := cli.Enqueue(Track{MessageId: id, UserId: "user-" + id, AnonymousId: "anon-" + id, Event: "E"}); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < attempts; i++ {
				select {
				case <-uploads:
				case <-time.After(10 * time.Second):
					t.Fatalf("timed out waiting for upload %d", i+1)
				}
			}
			if err := cli.Close(); err != nil {
				t.Fatal(err)
			}

			mu.Lock()
			defer mu.Unlock()
			for i := 0; i < messages; i++ {
				if id := strconv.Itoa(i); failed[id] != 1 {
					t.Errorf("message %s: reported failed %d times, want 1", id, failed[id])
				}
			}
			// ErrClosed is only for groups that were not tried.
			if attempts == 1 && (closed == 0 || closed == messages) {
				t.Errorf("%d of %d failures are ErrClosed, want only those not tried", closed, messages)
			}
		})
	}
}
