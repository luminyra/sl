# Changelog

All notable changes to this project are documented in this file. The format
is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this
project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.7.2] - 2026-12-30

Released as `v0.7.2`.

### Fixed

- Isolate attributes passed to individual log handlers so one handler cannot change the attributes seen by another.

## [0.7.1] - 2026-12-20

Released as `v0.7.1`.

### Fixed

- `FormatErrors`, which `sl.New` enables by default, no longer panics on a typed-nil error such as `(*MyError)(nil)`: it logs the message `<nil>`, as the standard handlers do, and a panic in any other `Error` method logs `!PANIC: ` and the value. A panicking `Unwrap` ends the type and group details instead of crashing.
- The `HTTPMiddleware` response writer implements `io.ReaderFrom`, so `http.ServeFile` and `http.FileServer` keep their sendfile path while the bytes are still counted.

## [0.7.0] - 2026-12-16

Released as `v0.7.0`.

### Changed

- Configuration structs carry `toml` tags instead of `yaml` tags, so services load them from TOML files with `github.com/luminyra/codec/toml` and `conf`. YAML configuration files no longer fill them. The README examples use TOML.

## [0.6.0] - 2026-12-15

Released as `v0.6.0`.

- Bound threshold sampler counters per interval to 4,096 by default. Configure ThresholdSamplerWithLimit to change the cap. Untracked messages pass through.

## [0.5.0] - 2026-12-15

Released as `v0.5.0`.

### Added

- `HTTPConfig.SecretKeys` masks the values of more query parameters in one middleware's records, such as an OpenID Provider's `login_hint`, without appending to the package-wide `SecretKeys`, which every logger of the program shares.

## [0.4.0] - 2026-12-15

Released as `v0.4.0`.

### Added

- `HTTPConfig.Quiet` writes only the records above Info, for a program that keeps no access log.

## [0.3.0] - 2026-12-14

Released as `v0.3.0`.

### Changed

- **Behavior change:** `HTTPMiddleware` logs a request whose handler panics, with `response.status` 500 unless a status was already sent, at the level for 500, and with a `panic` attribute, then re-panics with the same value so a recovering middleware outside, such as `trans.Recover`, still handles it with the original stack. A handler that calls `runtime.Goexit` is logged too. A panic with `http.ErrAbortHandler`, which `httputil.ReverseProxy` raises when a client disconnects mid-response, is logged with the status already sent, or 499 when none was, at that status's level and with `response.aborted=true` instead of `panic`. Before, such requests were not logged.
- `HTTPMiddleware` makes two fewer allocations per logged request and one fewer at a disabled level: the response writer and the request context share one allocation, and the request and response groups share one attribute array. The output is unchanged.

## [0.2.0] - 2026-12-14

Released as `v0.2.0`.

### Added

- `New` builds a service's logger from a `Config` (level and JSON or text format, with tags for conf and YAML), masking `SecretKeys`, formatting errors and writing durations as text.
- `FormatDurations` writes durations as text, such as `1.5ms`, instead of the integer nanoseconds of `slog.JSONHandler`.
- `HTTPConfig.ClientIP` chooses the address logged as `request.ip`, for services behind a reverse proxy.
- `ServerErrorLevel` logs APIs' requests at Info and only 5xx responses at Error, for `HTTPConfig.Level`.
- `AddRequestAttrs` lets a handler add attributes, such as the caller's ID, to the record `HTTPMiddleware` writes for its request.

### Changed

- `HTTPMiddleware` logs `request.ip` without the port, and leaves `request.query` out when the URL has none.
- `FormatErrors` names the first error in the chain with a type of its own, skipping the standard library's plain `*errors.errorString`, `*fmt.wrapError`, `*fmt.wrapErrors` and `*errors.joinError`; a chain of only those has no `type`.
- `HTTPMiddleware` makes two more allocations per request, for the request copy and the context that carries request attributes.
- **Behavior change:** `Redact` matches keys without regard to case, so the `authorization`, `cookie` and `set-cookie` entries of `SecretKeys` also mask `http.Header` names such as `Authorization` and `Set-Cookie`. Lookups use a set built once, without allocating for ASCII keys.
- **Behavior change:** `HTTPMiddleware` logs the values of query parameters named in `SecretKeys`, such as `access_token`, as `*******` in `request.query`.

### Fixed

- A format handler under three or more `WithGroup` calls no longer races when records are logged concurrently: the group path could keep spare capacity, so concurrent `Handle` calls appended to one shared array and a `Formatter` could see another goroutine's group names.

## [0.1.1] - 2026-12-09

### Changed

- Use coll internally to map bound attributes and deduplicate redaction keys. The public API is unchanged.

## [0.1.0] - 2026-11-26

### Added

- slog extensions: `Failover`, `Router`, `Chain`, attribute formatters, composable samplers and HTTP request logging.
- The format handler passes records through unchanged when no formatter applies, and `HTTPMiddleware` skips work when the level is disabled.
- `FormatErrors` keeps the structured details of a wrapped error that implements `slog.LogValuer`, such as an `errs.Error` wrapped with `fmt.Errorf`, by adding the members of the group it logs as.
- Benchmarks (`make bench`).
- A Makefile with the development tasks (`make help`).
- Requires Go 1.27 or later.
