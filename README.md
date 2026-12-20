<img align="right" src="https://images.luminyra.dev/luminyra/github/sl/logo-v5.webp" alt="A coral log slip routed out of an organizer." width="96" height="96">

# sl

[![Go Reference](https://pkg.go.dev/badge/github.com/luminyra/sl.svg)](https://pkg.go.dev/github.com/luminyra/sl)
[![CI](https://github.com/luminyra/sl/actions/workflows/ci.yml/badge.svg)](https://github.com/luminyra/sl/actions/workflows/ci.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/luminyra/sl)](https://goreportcard.com/report/github.com/luminyra/sl)
[![Go 1.27+](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/doc/devel/release)

sl adds the pieces that production logging needs and the standard `log/slog` package leaves out: hiding secrets, sampling noisy messages, sending records to different destinations, falling back when a destination fails, and logging HTTP requests.

Every piece is an ordinary `slog.Handler` or a function that wraps one, so sl works with any handler you already use, from `slog.NewJSONHandler` to a third-party exporter.

- **Redaction and formatting.** Hide passwords and tokens at any depth, and turn errors, times or your own types into readable values.
- **Composable sampling.** A sampler is a plain function, so "keep every error, and the first ten copies of anything else per second" is one expression.
- **Routing and failover.** Send records to the handlers that match them, or try a backup when the primary destination is down.
- **HTTP request logs.** One structured record per request, with the level chosen by the response status.
- **Pay only for what you use.** Records with nothing to rewrite pass through unchanged, and HTTP requests at a disabled level cost about 55 ns.

<p align="center">
  <img src="https://images.luminyra.dev/luminyra/github/sl/cover.webp" alt="A log press processes a paper slip beside labeled log cards." width="640">
</p>

`ThresholdSampler` tracks up to 4,096 level and message pairs per interval. Set a positive limit with ThresholdSamplerWithLimit. Extra pairs pass without sampling until the interval resets.

## Contents

- [When to use it](#when-to-use-it) · [Install](#install) · [Getting started](#getting-started)
- [Common tasks](#common-tasks) · [How it works](#how-it-works) · [Performance](#performance) · [API at a glance](#api-at-a-glance)

## When to use it

Use sl when your program logs with `log/slog` and you need any of the above without adopting a different logging library.

If all you need is to send every record to several handlers, the standard library already does it: use `slog.NewMultiHandler` (Go 1.26+). For shipping logs to a backend in bulk, a log collector such as Vector or the OpenTelemetry Collector is usually a better place than your process.

## Install

```sh
go get github.com/luminyra/sl
```

sl requires Go 1.27 or later and depends on the standard library and the Luminyra collection library coll.

## Getting started

Copy the program into `main.go` and run it with `go run .`:

```go
package main

import (
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/luminyra/sl"
)

func main() {
	// The handler that finally writes the records; the time is dropped to
	// keep the output stable.
	text := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})

	// Wrap it: hide secrets, turn errors into readable groups, and keep only
	// the first two copies of a repeated message per second, but every error.
	handler := sl.Chain(text,
		sl.FormatMiddleware(sl.Redact("password"), sl.FormatErrors()),
		sl.SampleMiddleware(sl.AnyOf(
			sl.LevelAtLeast(slog.LevelError),
			sl.ThresholdSampler(time.Second, 2, nil),
		)),
	)
	logger := slog.New(handler)

	logger.Info("customer signed in", "customer", "alice", "password", "hunter2")
	for attempt := range 4 {
		logger.Warn("retrying payment", "attempt", attempt+1)
	}
	logger.Error("payment failed", "err", errors.New("gateway unavailable"))
}
```

```text
level=INFO msg="customer signed in" customer=alice password=*******
level=WARN msg="retrying payment" attempt=1
level=WARN msg="retrying payment" attempt=2
level=ERROR msg="payment failed" err.message="gateway unavailable"
```

The password was masked, the third and fourth "retrying payment" records were sampled away, and the error was kept and expanded. `Chain` applies middleware from the outside in: the first one sees each record first.

<p align="center">
  <a href="https://images.luminyra.dev/luminyra/github/sl/demo.webp"><img src="https://images.luminyra.dev/luminyra/github/sl/demo.webp" alt="The logging example masks sensitive fields, keeps the first two repeated warnings and preserves the error record." width="760"></a>
</p>

## Common tasks

### Set up a service's logger

```go
type Config struct {
	Log sl.Config `toml:"log" env:"LOG"` // log.level and log.format, or LOG_LEVEL and LOG_FORMAT
}

logger := sl.New(os.Stdout, cfg.Log)
```

`New` writes JSON or text at the configured level, and applies what a production service wants anyway: values under common credential keys (`sl.SecretKeys`, such as `password`, `token` and `authorization`) are masked at any depth, errors become `{message, type}` groups, and durations are written as `1.5ms`. Pass middleware to add to it, such as trace IDs or more keys to mask; it runs before those defaults, so they cover what it adds:

```go
logger := sl.New(os.Stdout, cfg.Log,
	addTraceIDs,
	sl.FormatMiddleware(sl.Redact("admin_token")),
)
```

### Hide secrets

```go
handler = sl.NewFormatHandler(handler, sl.Redact("password", "token", "authorization"))
```

`Redact` matches keys at any depth, including inside groups and attributes added with `Logger.With`, and without regard to case, so `authorization` also masks a header logged as `Authorization`. It looks at attributes and groups only: the fields of a struct or map logged with `slog.Any` are not searched, so log such values as groups, or give their type a `LogValue` method, when they may hold secrets.

### Format values your way

```go
handler = sl.NewFormatHandler(handler,
	sl.FormatErrors(),                          // errors become {message, type, ...}
	sl.FormatTimes(time.RFC3339, time.UTC),     // times become UTC strings
	sl.FormatDurations(),                       // durations become "1.5ms", not nanoseconds
	sl.ForType(func(c Customer) slog.Value {        // your own types
		return slog.GroupValue(slog.Int("id", c.ID))
	}),
	sl.ForKey("email", func(v slog.Value) slog.Value { return slog.StringValue(maskEmail(v.String())) }),
)
```

`ForKind` matches by `slog.Kind`, and any `func(groups []string, a slog.Attr) (slog.Value, bool)` is a `Formatter`. When an error wraps one that implements `slog.LogValuer`, such as an `errs.Error` wrapped with `fmt.Errorf`, `FormatErrors` adds the members of that error's group, so its code and stack trace survive the wrapping. The type names the first error in the chain with a type of its own: `*errors.errorString`, `*fmt.wrapError` and the other plain standard-library types are skipped, and a chain of only those has no type. A typed nil logged as an error, whose `Error` method would dereference nil, logs the message `<nil>` as the standard handlers do, and any other panic in `Error` logs `!PANIC: ` and the value instead of crashing the caller.

### Sample noisy logs without losing errors

```go
sampler := sl.AnyOf(
	sl.LevelAtLeast(slog.LevelError), // always keep errors
	sl.ThresholdSampler(time.Second, 10, sl.UniformSampler(0.01)),
	// otherwise keep the first 10 copies of each message per second, then 1%
)
handler = sl.NewSampleHandler(handler, sampler)
```

`AllOf` keeps a record only if every sampler keeps it, and a `Sampler` is any `func(context.Context, slog.Record) bool`.

### Send records to different destinations

```go
handler := sl.Router(
	sl.Route{Handler: auditHandler, Match: func(_ context.Context, r slog.Record) bool {
		return strings.HasPrefix(r.Message, "audit:")
	}},
	sl.Route{Handler: appHandler}, // a nil Match receives every record
)
```

To send every record everywhere, use `slog.NewMultiHandler(a, b)` from the standard library.

### Fall back when a destination fails

```go
handler := sl.Failover(remoteHandler, slog.NewJSONHandler(os.Stderr, nil))
```

Each record goes to the first enabled handler that accepts it without an error.

### Log HTTP requests

```go
logged := sl.HTTPMiddleware(logger, sl.HTTPConfig{
	RequestIDHeader: "X-Request-Id",
	Skip:            func(r *http.Request) bool { return r.URL.Path == "/healthz" },
})(mux)
http.ListenAndServe(":8080", logged)
```

Each request produces one record with `request.method`, `request.path`, `request.query` (when there is one, with the values of parameters named in `sl.SecretKeys`, such as `access_token`, or in `HTTPConfig.SecretKeys`, masked), `request.ip`, `request.user_agent`, `response.status`, `response.bytes` and `response.latency`. Responses below 400 log at Info, 4xx at Warn and 5xx at Error; set `HTTPConfig.Level` to change that, such as to `sl.ServerErrorLevel` for an API, where a 4xx is the service refusing a bad request rather than a warning, and only 5xx logs at Error. `HTTPConfig.Quiet` turns the access log off and keeps what matters: only the records above Info, those of requests that warn or fail, are written.

`request.ip` is the host of `RemoteAddr`, without the port. Behind a reverse proxy, either rewrite `RemoteAddr` before this middleware, as `trans.TrustProxies` and the trans `rest.Server` do, and leave `ClientIP` unset, or set `HTTPConfig.ClientIP` to the function that finds the real client among the addresses your trusted proxies report.

What the handler learns about the request, such as who the caller is, can go on the same record:

```go
func handle(w http.ResponseWriter, r *http.Request) {
	user := authenticate(r)
	sl.AddRequestAttrs(r.Context(), slog.String("user.id", user.ID))
	// ...
}
```

The attributes come first in the record, before `request` and `response`. They reach the record from any context derived from the request's, including one handed to an in-process gRPC call.

### Write your own middleware

A `Middleware` is `func(next slog.Handler) slog.Handler`, so anything that wraps a handler plugs into `Chain`:

```go
handler := sl.Chain(base, addRequestID, sl.FormatMiddleware(sl.Redact("token")))
```

## How it works

- Formatting runs on every attribute, including attributes inside groups and those added with `Logger.With` and `Logger.WithGroup`, so a secret cannot slip through a nested group.
- Where a record goes to several handlers (`Router`, `Failover`), each handler receives its own clone, so one handler's changes cannot leak into another's.
- Samplers run on the record as logged. Attributes added with `Logger.With` are already part of the handler, not the record.
- `HTTPMiddleware` writes its record after the handler returns. When the handler panics, it still writes the record, with `response.status` 500 unless a status was already sent, at the level `HTTPConfig.Level` gives 500, and with a `panic` attribute holding the panic value, then panics again with the same value. A recovering middleware outside, such as `trans.Recover`, still sees the panic, including `http.ErrAbortHandler`, and its stack still starts at the handler's frame, so put `HTTPMiddleware` inside it. With `trans.Recover` outside, the client receives the 500 that the record shows. A handler that calls `runtime.Goexit` is logged the same way, without the `panic` attribute. A panic with `http.ErrAbortHandler`, which `httputil.ReverseProxy` raises when a client goes away mid-response, is not a crash: the record keeps the status already sent, or 499 (nginx's "client closed request") when none was, takes that status's level, and has `response.aborted=true` instead of `panic`. The response writer it passes on supports `http.ResponseController`, `http.Flusher` and `io.ReaderFrom`, so `http.ServeFile` keeps its sendfile path.
- Handlers from this package are safe for concurrent use whenever the handlers they wrap are.

## Performance

Measured with the benchmarks in this repository (`make bench`; Go 1.27.4, linux/arm64, 5 CPUs, median of 6 runs). Run them on your hardware for numbers that matter to you.

| Setup | Time | Allocations |
| --- | --- | --- |
| `slog.NewJSONHandler` alone, four attributes | 433 ns | 0 |
| … wrapped in `NewFormatHandler`, nothing to rewrite | 512 ns | 1 (a group in the record) |
| … with `Redact` and `FormatErrors` rewriting values | 800 ns | 5 |
| `net/http` handler alone | 345 ns | 10 |
| … wrapped in `HTTPMiddleware`, logging | 1.05 µs | 13 |
| … wrapped in `HTTPMiddleware`, level disabled | 379 ns | 12 |
| Sampling away a record | 194 ns | 0 |

The format handler copies a record only when a formatter changes something, and the HTTP middleware checks the level before building any attribute. Per request, the middleware allocates its response writer and request context together, and the request and response groups share one array.

## API at a glance

| Task | API |
| --- | --- |
| Set up a logger | `New`, `Config`, `Format`, `JSON`, `Text`, `SecretKeys` |
| Compose handlers | `Chain`, `Middleware`, `Router`, `Route`, `Failover` |
| Format attributes | `NewFormatHandler`, `FormatMiddleware`, `Formatter`, `Redact`, `FormatErrors`, `FormatTimes`, `FormatDurations`, `ForKey`, `ForKind`, `ForType` |
| Sample records | `NewSampleHandler`, `SampleMiddleware`, `Sampler`, `UniformSampler`, `ThresholdSampler`, `LevelAtLeast`, `AllOf`, `AnyOf` |
| HTTP | `HTTPMiddleware`, `HTTPConfig`, `StatusLevel`, `ServerErrorLevel`, `AddRequestAttrs` |

The full reference with runnable examples is on [pkg.go.dev](https://pkg.go.dev/github.com/luminyra/sl). Run the [payment and HTTP request logging examples](example_test.go) with `make examples`.

## Versioning

sl follows [semantic versioning](https://semver.org). Until v1.0.0, a minor release may change the API; every change is listed in the [changelog](CHANGELOG.md). It supports the two most recent Go releases, starting with Go 1.27.

## Contributing

Questions, bug reports and pull requests are welcome. See the [contributing guide](https://github.com/luminyra/.github/blob/main/CONTRIBUTING.md), and report security issues as described in the [security policy](https://github.com/luminyra/.github/blob/main/SECURITY.md).

sl was inspired by samber's [slog-multi](https://github.com/samber/slog-multi), [slog-formatter](https://github.com/samber/slog-formatter), [slog-sampling](https://github.com/samber/slog-sampling) and [slog-http](https://github.com/samber/slog-http). It is released under the [MIT License](LICENSE).
