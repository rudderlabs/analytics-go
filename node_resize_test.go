package analytics

import (
	"encoding/json"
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
		t.Run(fmt.Sprintf("%d to %d nodes", oldNodes, newNodes), func(t *testing.T) {
			// Node groups are sent in random map order, so repeat to cover the orders.
			for i := 0; i < 50 && !t.Failed(); i++ {
				testNodeCountChangeMidBatch(t, oldNodes, newNodes, messages)
			}
		})
	}
}

func testNodeCountChangeMidBatch(t *testing.T, oldNodes, newNodes, messages int) {
	t.Helper()
	var mu sync.Mutex
	delivered := map[string]int{}
	succeeded := map[string]int{}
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
			// The cluster is resized after it accepts the first node group.
			if oldUploads > 1 {
				w.WriteHeader(http.StatusUnavailableForLegalReasons)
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
		Logger:       testLogger{t.Logf, t.Logf},
		Callback: testCallback{
			success: func(m Message) {
				mu.Lock()
				defer mu.Unlock()
				succeeded[m.(Track).MessageId]++
			},
			failure: func(_ Message, err error) { t.Errorf("unexpected failure: %v", err) },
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
	if err := cli.Close(); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if oldUploads != 2 {
		t.Fatalf("got %d uploads with the old node count, want one accepted and one 451", oldUploads)
	}
	for i := 0; i < messages; i++ {
		id := strconv.Itoa(i)
		if delivered[id] != 1 || succeeded[id] != 1 {
			t.Errorf("message %s: delivered %d times, reported successful %d times, want 1 and 1", id, delivered[id], succeeded[id])
		}
	}
}
