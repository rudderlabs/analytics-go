<p align="center">
  <a href="https://rudderstack.com/">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="https://cdn.rudderlabs.com/brand/logo_watermark_dark.png">
      <img alt="RudderStack" width="512" src="https://cdn.rudderlabs.com/brand/logo_watermark_light.png">
    </picture>
  </a>
</p>

<p align="center"><b>The Customer Data Platform for Developers</b></p>

<p align="center">
  <b>
    <a href="https://rudderstack.com">Website</a>
    ·
    <a href="https://www.rudderstack.com/docs/sources/event-streams/sdks/rudderstack-go-sdk/">Documentation</a>
    ·
    <a href="https://rudderstack.com/join-rudderstack-slack-community">Community Slack</a>
  </b>
</p>

<p align="center"><a href="https://github.com/rudderlabs/analytics-go"><img src="https://img.shields.io/github/v/release/rudderlabs/analytics-go.svg?label=Version"/></a></p>

<p align="center"><a href="https://deepwiki.com/rudderlabs/analytics-go"><img src="https://deepwiki.com/badge.svg" alt="Ask DeepWiki"/></a></p>

----

# RudderStack Go SDK

The RudderStack Go SDK lets you send customer event data from your Go applications to your specified destinations.

## Releases and validation

Release Please creates the GitHub release and its `v5.x.y` tag after a release PR is merged. For this Go module (`github.com/rudderlabs/analytics-go/v5`), tagging publishes the module; there is no separate npm-style upload. The Go module proxy may take time to serve that exact version after tagging.

The `Server SDK E2E` workflow validates source candidates on trusted PRs and master pushes. PRs run the reliability suite. `Published Go SDK E2E` runs the full suite after a release and installs the exact version from the public Go module proxy. Because Go publication starts with tagging, this is post-publication acceptance, not a pre-tag gate. See [release acceptance and validation-only retry](.github/RELEASE_E2E.md).

## SDK setup requirements

- Sign up for a [RudderStack account for self-hosting](https://app.rudderstack.com/signup?type=opensource).
- Set up a Go source in the dashboard.
- Copy the write key and the data plane URL. Both are required in v5. If you are upgrading from v4, see [MIGRATION.md](MIGRATION.md). For more information, refer to the [Go SDK documentation](https://www.rudderstack.com/docs/sources/event-streams/sdks/rudderstack-go-sdk/#sdk-setup-requirements).

## Installation

You can install the Go SDK via the `go get` command:

```bash
go get github.com/rudderlabs/analytics-go/v5
```

## Using the SDK

```go
package main

import (
    "log"

    "github.com/rudderlabs/analytics-go/v5"
)

func main() {
    // Instantiates a client to send messages to the RudderStack API.
    client, err := analytics.New("<WRITE_KEY>", "<DATA_PLANE_URL>")
    if err != nil {
        log.Fatal(err)
    }

    // Enqueues a track event that will be sent asynchronously.
    client.Enqueue(analytics.Track{
        UserId: "test-user",
        Event:  "test-snippet",
    })

    // Flushes any queued messages and closes the client.
    client.Close()
}
```

Alternatively, you can run the following snippet:

```go
package main

import (
    "log"
    "time"

    "github.com/rudderlabs/analytics-go/v5"
)

func main() {
    // Instantiates a client to send messages to the RudderStack API.
    client, err := analytics.NewWithConfig("<WRITE_KEY>",
        analytics.Config{
            DataPlaneUrl: "<DATA_PLANE_URL>",
            Interval:     30 * time.Second,
            BatchSize:    100,
            Verbose:      true,
            DisableGzip:  false, // Enables Gzip compression - set true to disable Gzip.
        })
    if err != nil {
        log.Fatal(err)
    }

    // Enqueues a track event that will be sent asynchronously.
    client.Enqueue(analytics.Track{
        UserId: "test-user",
        Event:  "test-snippet",
    })

    // Flushes any queued messages and closes the client.
    client.Close()
}
```

## Flushing without closing

In serverless or short-lived processes, call `Flush` to send queued messages and keep the client open. Flush waits up to 45 seconds for messages accepted before the call. It may return early when all remaining retries are scheduled at or beyond its deadline. A nil return ends the wait. Use delivery callbacks to observe acceptance, final failure, or a retained message that the client will retry.

```go
ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
defer cancel()

if err := client.Flush(ctx); err != nil {
    // ctx.Err() on timeout, analytics.ErrClosed after Close.
}
```

## Event order

The client sends one batch at a time, in the order of your `Enqueue` calls. If a batch fails, the later ones wait until it succeeds or is dropped.

At 100 ms per request, one client sends about 2,400 events per second with the default `BatchSize` of 250. For a higher volume, raise `BatchSize`. If order doesn't matter to you, set `ParallelDelivery: true` to send up to 1,000 batches in parallel. See [the migration guide](MIGRATION.md#6-batches-are-sent-in-order-by-default) for the limits.

## Gzip support

The Go SDK supports Gzip compression from version 4.1.0 and it is enabled by default. However, you can disable this feature by setting the `DisableGzip` parameter to `true` while initializing the SDK, as shown:

```go
client, err := analytics.NewWithConfig(WRITE_KEY,
		analytics.Config{
			DataPlaneUrl: DATA_PLANE_URL,
			Interval:     30 * time.Second,
			BatchSize:    100,
			Verbose:      true,
			DisableGzip:  false, // Enables Gzip compression - set true to disable Gzip.
		})
```



| Note: Gzip requires `rudder-server` version 1.4 or later. |
| :-----|

## Editing or dropping events before enqueue

Set `BeforeEnqueue` to edit or drop events before they are queued. The hook runs once per event inside `Enqueue`, on the caller's goroutine, and receives its own copy of the message. Return the message to send it, or `nil` to drop it.

```go
client, _ := analytics.NewWithConfig(WRITE_KEY,
		analytics.Config{
			DataPlaneUrl: DATA_PLANE_URL,
			BeforeEnqueue: func(m analytics.Message) analytics.Message {
				if t, ok := m.(analytics.Track); ok {
					if strings.HasPrefix(t.Event, "debug_") {
						return nil // drop
					}
					delete(t.Properties, "email") // redact
					return t
				}
				return m
			},
			// If the hook panics or returns an invalid message, drop the event
			// instead of sending the unredacted original (the default).
			BeforeEnqueueOnError: analytics.BeforeEnqueueOnErrorDrop,
		})
```

The hook receives a deep copy of the enriched event before validation, so it can fix an invalid call. It may change the message type, IDs, properties, traits and timestamps. If a track, page, screen or group event has neither a `UserId` nor an `AnonymousId` after the hook, the SDK adds a random `anonymousId`. The SDK restores `channel` and `context.library`, logging one warning through `Logger.Logf` if either changed. A changed `messageId` is kept; an empty one is restored silently. `SentAt` equals `OriginalTimestamp` in the hook and is overwritten at send time.

Return `nil` (including a typed nil SDK message pointer) to drop the event with one debug log and no delivery callbacks. Panics, unsupported message results and normal validation or serialization failures are logged with their original error text. `BeforeEnqueueOnError` defaults to validating and sending the untouched original; `BeforeEnqueueOnErrorDrop` drops it. Hook errors do not call `Callback.Failure`; errors validating the original surface normally from `Enqueue`.

Oversized results use Go's existing size handling: they are rejected by the queue with `ErrMessageTooBig`, the usual error log and `Callback.Failure`. Oversize is not a hook error and does not trigger the send/drop policy.

Hooks run once per event, including across retries, and must be safe for concurrent calls. Go's typed hook signature prevents non-function configuration; custom `Message` implementations that are not SDK messages are rejected. Inputs must be acyclic; values in application structs' unexported fields stay shared. Results are not defensively copied or JSON round-tripped.

## Sending events

Set `UserId`, `AnonymousId` or both on every identify, track, page, screen and group event. If you set only a non-blank `UserId`, the SDK sends the event without an `anonymousId`. Earlier versions added a new random one to such track, page, screen and group events. If a destination needs an `anonymousId`, set `AnonymousId` to a value that stays the same for that user.

Refer to the [RudderStack Go SDK documentation](https://www.rudderstack.com/docs/sources/event-streams/sdks/rudderstack-go-sdk/) for more information on the supported event types.

## License

The RudderStack Go SDK is released under the [MIT license](License.md).
