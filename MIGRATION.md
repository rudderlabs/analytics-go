# Migrating from v4 to v5

RudderStack Go SDK `v5` bumps the Go module path to `github.com/rudderlabs/analytics-go/v5`, requires an explicit `DataPlaneUrl`, reports structured HTTP errors through `Callback.Failure`, exposes `Flush(context.Context) error` directly on `analytics.Client`, limits the foreground Flush wait to 45 seconds, and sends batches in order by default.

## 1. Update module import path

Install v5 and update all imports from `/v4` to `/v5`:

```bash
go get github.com/rudderlabs/analytics-go/v5
```

```go
import "github.com/rudderlabs/analytics-go/v5"
```

## 2. Provide a valid `DataPlaneUrl` and handle errors from `New`

In v4, `DefaultEndpoint` (`https://hosted.rudderlabs.com`) was used when `DataPlaneUrl` (and deprecated `Endpoint`) were empty, and `analytics.New(writeKey, dataPlaneUrl)` discarded configuration errors.

In v5:

- `DefaultEndpoint` is removed.
- `Config.DataPlaneUrl` (or deprecated `Config.Endpoint`) is required and must be a valid `http://` or `https://` URL with a host, and without a query string or fragment (a trailing `?` or `#` is also rejected). Missing, blank, or invalid URLs return a `ConfigError` at setup time.
- `analytics.New(writeKey, dataPlaneUrl)` now returns `(analytics.Client, error)`.

### Before (v4)

```go
import "github.com/rudderlabs/analytics-go/v4"

client := analytics.New(writeKey, dataPlaneUrl)
defer client.Close()
```

### After (v5)

```go
import (
	"log"

	"github.com/rudderlabs/analytics-go/v5"
)

client, err := analytics.New(writeKey, dataPlaneUrl)
if err != nil {
	log.Fatal(err)
}
defer client.Close()
```

With custom configuration (including a `Callback` to inspect failed deliveries):

```go
client, err := analytics.NewWithConfig(writeKey, analytics.Config{
	DataPlaneUrl: "https://your-dataplane-url.example",
	Interval:     30 * time.Second,
	BatchSize:    100,
	Callback:     myCallback{},
})
if err != nil {
	log.Fatal(err)
}
defer client.Close()
```

## 3. Inspect the delivery outcome in `Callback.Failure`

Use `errors.As(err, &outcome)` with an `analytics.DeliveryError` variable. The wrapper preserves the original HTTP, transport, or local error. Replace direct type assertions with `errors.As`, and use `errors.Is` for sentinel errors such as `analytics.ErrMessageTooBig`.

| Outcome kind | Final | What the client does |
| --- | --- | --- |
| `DeliveryRetrying` | `false` | Retains the message. Leave retries to the client to avoid duplicate delivery. |
| `DeliveryRetryExhausted` | `true` | Stops after the last attempt or when the next attempt cannot run within the elapsed budget. |
| `DeliveryTerminal` | `true` | Stops after a terminal error such as HTTP 401, or when shutdown stops a pending retry or a batch that is still waiting. |
| `DeliveryQueueFull`, `DeliveryPayloadTooLarge` | `true` | Drops the message before sending it. |

`Attempts` counts batch requests. `Elapsed` measures time since the first request. For HTTP failures, `errors.As` also finds `analytics.APIError`, including `StatusCode`, `StatusText`, and the server's `Reason`. The client reads up to 64 KiB of the response body for diagnostics. A partial read preserves the HTTP status and wraps the read error. A timeout before headers has no HTTP status.

```go
type myCallback struct{}

func (myCallback) Success(msg analytics.Message) {}

func (myCallback) Failure(msg analytics.Message, err error) {
	var outcome analytics.DeliveryError
	if !errors.As(err, &outcome) {
		return
	}
	if !outcome.Final {
		log.Printf("SDK will retry after %d attempts: %v", outcome.Attempts, err)
		return
	}
	var apiErr analytics.APIError
	if errors.As(err, &apiErr) {
		log.Printf("delivery ended (%s): HTTP %d %s", outcome.Kind, apiErr.StatusCode, apiErr.Reason)
		return
	}
	log.Printf("delivery ended (%s): %v", outcome.Kind, err)
}
```

A retryable response can include a `Retry-After` header in seconds. The client waits for the longer of that delay and the delay from `Config.RetryAfter`. The default client backoff starts at 100 ms before jitter and has a 10 s cap. A longer server delay still applies. If the delay reaches the batch's elapsed deadline, the client reports `DeliveryRetryExhausted` after the failed attempt.

The client retries HTTP 408, 429, 5xx, and transport failures with the original message IDs. Each message has a budget of 10 batch requests and 300 seconds. Both limits carry across Flush calls and HTTP 451 cluster rediscovery. A retained message can later receive `Success` or one final `Failure`. Closing the client can stop a scheduled retry and produce a final failure with the last known cause. Delivery errors return control to the application.

## 4. Use `Client.Flush(context.Context) error`

Custom implementations of `analytics.Client`, including mocks, must implement `Flush`.

`client.Flush(ctx)` starts or joins delivery of messages accepted before the call. One 45-second deadline covers all batches. Active requests and batches ready to send keep Flush waiting. If all remaining retries are scheduled at or beyond the deadline, Flush may return early. Batches waiting behind such a retry don't keep it waiting. A caller cancellation returns `ctx.Err()`. Calling Flush on a closed client returns `analytics.ErrClosed`.

A nil result means the foreground wait finished. Observe `Success` to confirm acceptance. When Flush releases a retained batch with a newly failed attempt, it queues a `Failure` report with the latest cause and `Final == false` before returning nil. The client runs queued callbacks in order across batches. If an earlier callback is still running, the new callback can start after Flush returns. A retained message’s final callback follows its non-final reports. Background delivery continues while the client remains open.

## 5. Set `AnonymousId` yourself if you need it with a `UserId`

Up to v4.5.2, the SDK added a new random `anonymousId` to every track, page, screen and group event that had only a `UserId`. The server uses `anonymousId` to keep a user's events in order, so these events could be processed out of order.

In v5, the SDK sends these events without an `anonymousId`, and the server uses the `userId` instead. If a destination or a warehouse query needs an `anonymousId`, set `AnonymousId` to a value that stays the same for that user.

`BeforeEnqueue` hooks no longer see a generated `AnonymousId`. The SDK adds a random one after the hook, and only if both IDs are missing.

If a hook replaces one of these events with an `Identify` that has no ID, validation fails. By default, the SDK then sends the original event, including its `UserId`. If you use such a hook to remove user data, set an `AnonymousId` on the replacement, or set `BeforeEnqueueOnError` to `BeforeEnqueueOnErrorDrop` to drop the event instead.

## 6. Batches are sent in order by default

v4 sends up to 1,000 batches in parallel, so a newer batch can reach the server before an older one. In v5, the client sends one batch at a time. If a batch fails, the later ones wait until it succeeds or is dropped.

This keeps the order of `Enqueue` calls made one after another on one client. It doesn't order events across clients or processes, or between goroutines that call `Enqueue` at the same time. If the data plane has several nodes, a batch is split between them, and only events with the same `userId` and `anonymousId` are sure to stay in order within it.

Check these before you upgrade:

- **Throughput:** each batch waits for the previous response. At 100 ms per request, one client sends about 2,400 events per second with the default `BatchSize` of 250, or about 9,000 with 1,000. A batch also closes at about `MaxBatchBytes` (500 KB by default).
- **Queue limit:** if events arrive faster than that, batches wait in memory. The client keeps up to 1,000 unfinished batches. Past that, it drops the oldest waiting batch and reports it as `DeliveryQueueFull`. With `ParallelDelivery`, it drops the newest one, as in v4.
- **Callbacks:** a slow `Success` or `Failure` callback now delays the next batch. A callback must not wait for the delivery of another event.
- **`Close`:** it sends the waiting batches one after another, so it can take longer. If two batches in a row fail with a retryable error while the client is closing, the batches still waiting are reported as `DeliveryTerminal` with `Attempts == 0`.

If you send more than this, raise `BatchSize`. If order doesn't matter to you, set `ParallelDelivery` to go back to parallel sending:

```go
client, err := analytics.NewWithConfig(writeKey, analytics.Config{
	DataPlaneUrl:     "https://your-dataplane-url.example",
	ParallelDelivery: true,
})
```

In both modes, `sentAt` is now set on every attempt. Earlier versions set it once per batch, so the server calculated event times that were too late for retried batches.
