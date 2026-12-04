# Migrating from v4 to v5

RudderStack Go SDK `v5` bumps the Go module path to `github.com/rudderlabs/analytics-go/v5`, requires an explicit `DataPlaneUrl`, reports structured HTTP errors through `Callback.Failure`, exposes `Flush(context.Context) error` directly on `analytics.Client`, and bounds each batch retry cycle under one minute.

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

## 3. Failed send reporting (`Callback.Failure` and `APIError`)

- Non-2xx HTTP responses pass an `analytics.APIError` to `Callback.Failure(msg, err)` with `StatusCode`, `StatusText`, and `Reason` (extracted from JSON `error`/`message`/`detail`/`reason` fields or raw body text). If reading the error body fails after the HTTP status is received, `APIError` still preserves `StatusCode` and `StatusText`, and wraps the body read error in `ReadErr` (via `Unwrap`).
- Terminal client errors (such as `400`, `401`, `403`, `404`, `413`, `422`) fail immediately without retrying.
- Retryable errors (`408`, `429`, `5xx`, and network/transport errors) retry within a bounded foreground cycle (45 seconds by default, covering HTTP requests, response reads, HTTP 451 cluster-info refreshes, and backoff delays). If the foreground cycle expires while retries remain, `Callback.Failure` reports the cycle failure, `Flush` returns control, and remaining retries continue in the background while the client stays open.
- One message can receive more than one callback. The possible sequences are:
  - `Success` only: the batch was accepted inside the foreground cycle.
  - `Failure` only: the error is not retryable, the last retry attempt failed, or `Close` stopped a retry that had not started.
  - `Failure`, then `Success`: the foreground cycle ended, and a background retry delivered the message later.
  - `Failure`, then another `Failure`: the foreground cycle ended, and the background retries also failed.
- If `Close` stops a retry before it starts, the foreground `Failure` is the last callback. A background request already in flight can still report success or failure during `Close`, including a cancellation error on its final attempt.
- Do not resend a message from `Callback.Failure` unless that failure is final. Otherwise the server can receive the message twice.
- The SDK never exits the process.

```go
type myCallback struct{}

func (myCallback) Success(msg analytics.Message) {}

func (myCallback) Failure(msg analytics.Message, err error) {
	var apiErr analytics.APIError
	if errors.As(err, &apiErr) {
		log.Printf("delivery failed: HTTP %d %s (%s)", apiErr.StatusCode, apiErr.StatusText, apiErr.Reason)
		return
	}
	log.Printf("delivery failed: %v", err)
}
```

## 4. `Client.Flush(context.Context) error`

- `Flush(context.Context) error` is now part of the `analytics.Client` interface (custom mock implementations of `analytics.Client` must implement `Flush`).
- Calling `client.Flush(ctx)` flushes queued messages and returns `nil` once their foreground retry cycle finishes, or `ctx.Err()` if `ctx` expires first (while in-flight sends continue in the background).
- A `nil` return from `Flush` means the flush cycle completed—it does not guarantee every event was accepted by the server. Register a `Config.Callback` to observe delivery failures.
