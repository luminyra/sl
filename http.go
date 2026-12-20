package sl

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// HTTPConfig controls what HTTPMiddleware logs. The zero HTTPConfig is ready
// to use: it logs every request at StatusLevel and no request ID.
type HTTPConfig struct {
	// Level returns the level for a response status. Nil means StatusLevel.
	Level func(status int) slog.Level
	// Quiet writes only the records whose level is above Info, those of
	// requests that warn or fail, for a program that keeps no access log.
	Quiet bool
	// RequestIDHeader names the request header logged as request.id, such as
	// "X-Request-Id". Empty disables it.
	RequestIDHeader string
	// Skip, when set, reports requests that must not be logged, such as
	// health checks.
	Skip func(r *http.Request) bool
	// ClientIP returns the address logged as request.ip, such as the one a
	// trusted proxy reports. Nil means the host of RemoteAddr, without the
	// port.
	ClientIP func(r *http.Request) string
	// SecretKeys names more query parameters whose values are masked, in
	// any case, besides those in [SecretKeys], such as the login_hint of an
	// OpenID Provider. Set it rather than appending to the package variable,
	// which every logger of the program shares.
	SecretKeys []string
}

// StatusLevel is the default [HTTPConfig.Level]: Info below 400, Warn for 4xx
// and Error for 5xx and above.
func StatusLevel(status int) slog.Level {
	switch {
	case status >= http.StatusInternalServerError:
		return slog.LevelError
	case status >= http.StatusBadRequest:
		return slog.LevelWarn
	default:
		return slog.LevelInfo
	}
}

// ServerErrorLevel is an [HTTPConfig.Level] for APIs, where a 4xx answer is
// the service working, such as refusing a wrong password: Info below 500
// and Error for 5xx and above.
func ServerErrorLevel(status int) slog.Level {
	if status >= http.StatusInternalServerError {
		return slog.LevelError
	}
	return slog.LevelInfo
}

// HTTPMiddleware returns net/http middleware that logs one record per request
// to logger with cfg. Query parameters named in [SecretKeys], such as
// access_token, or in cfg.SecretKeys, in any case, are logged with "*******"
// as their value; the keys are read when HTTPMiddleware is called. The record is written after
// the handler returns. When the handler panics, the record is written with
// status 500, unless a status was already sent, at the level cfg.Level gives
// 500, and with a "panic" attribute holding the panic value; then the panic
// continues, so a recovering middleware outside still sees it with the
// original stack. A handler that panics with [http.ErrAbortHandler], as
// httputil.ReverseProxy does when a client disconnects mid-response, is
// not a crash: its record has the status already sent, or 499 when none
// was, the level for that status, and an "aborted" attribute instead of
// "panic". The pattern that a ServeMux inside matched is set on the
// request too, for middleware outside to read. The response writer passed to
// the handler supports [http.ResponseController] through Unwrap.
func HTTPMiddleware(logger *slog.Logger, cfg HTTPConfig) func(http.Handler) http.Handler {
	l := &httpLogger{logger: logger, levelOf: cfg.Level, quiet: cfg.Quiet, clientIP: cfg.ClientIP, requestID: cfg.RequestIDHeader}
	if l.levelOf == nil {
		l.levelOf = StatusLevel
	}
	if l.clientIP == nil {
		l.clientIP = remoteHost
	}
	l.secrets = make(map[string]struct{}, len(SecretKeys)+len(cfg.SecretKeys))
	for _, k := range slices.Concat(SecretKeys, cfg.SecretKeys) {
		l.secrets[strings.ToLower(k)] = struct{}{}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if cfg.Skip != nil && cfg.Skip(r) {
				next.ServeHTTP(w, r)
				return
			}
			start := time.Now()
			// One allocation holds the response writer and the request's
			// context, which carries the attributes AddRequestAttrs collects.
			st := &requestState{ResponseWriter: w}
			st.attrs.Context = r.Context()
			inner := r.WithContext(&st.attrs)
			returned := false
			defer func() {
				if returned {
					return
				}
				// The handler panicked or called runtime.Goexit. Recovering
				// and panicking again inside this deferred call keeps the
				// original frames on the stack for a recoverer outside.
				v := recover()
				r.Pattern = inner.Pattern
				l.log(r, st, start, true, v)
				if v != nil {
					panic(v)
				}
			}()
			next.ServeHTTP(&st.responseWriter, inner)
			returned = true
			// A ServeMux inside sets the pattern on the copy; hand it back
			// to the middleware outside, such as tracing that names spans
			// after it.
			r.Pattern = inner.Pattern
			l.log(r, st, start, false, nil)
		})
	}
}

// httpLogger holds the settings of one HTTPMiddleware.
type httpLogger struct {
	logger    *slog.Logger
	levelOf   func(status int) slog.Level
	quiet     bool
	clientIP  func(r *http.Request) string
	requestID string
	secrets   map[string]struct{}
}

// requestState is the per-request state of HTTPMiddleware, allocated once.
type requestState struct {
	responseWriter
	attrs requestAttrs
}

// Room for the attributes of the request and response groups, which share
// one backing array.
const (
	requestAttrCap  = 6
	responseAttrCap = 3
)

// log writes the record for a finished request. panicked reports a handler
// that did not return; v is what it panicked with, or nil after
// runtime.Goexit.
// statusClientClosed is nginx's status for a request the client abandoned.
const statusClientClosed = 499

func (l *httpLogger) log(r *http.Request, st *requestState, start time.Time, panicked bool, v any) {
	status := st.statusCode()
	level := l.levelOf(status)
	aborted := panicked && v == http.ErrAbortHandler
	switch {
	case aborted:
		// The handler gave up on the response on purpose, as
		// httputil.ReverseProxy does when the client or the upstream goes
		// away mid-body. Log it as the status that was sent, or as 499,
		// nginx's "client closed request", when none was, not as a crash.
		if st.status == 0 {
			status = statusClientClosed
		}
		level = l.levelOf(status)
		panicked, v = false, nil
	case panicked:
		if st.status == 0 {
			status = http.StatusInternalServerError
		}
		level = l.levelOf(http.StatusInternalServerError)
	}
	ctx := r.Context()
	if l.quiet && level <= slog.LevelInfo || !l.logger.Enabled(ctx, level) {
		return // skip building attributes for a record nobody keeps
	}
	all := make([]slog.Attr, 0, requestAttrCap+responseAttrCap)
	reqAttrs := all[:0:requestAttrCap]
	reqAttrs = append(reqAttrs, slog.String("method", r.Method), slog.String("path", r.URL.Path))
	if r.URL.RawQuery != "" {
		reqAttrs = append(reqAttrs, slog.String("query", redactQuery(l.secrets, r.URL.RawQuery)))
	}
	reqAttrs = append(reqAttrs, slog.String("ip", l.clientIP(r)), slog.String("user_agent", r.UserAgent()))
	if l.requestID != "" {
		if id := r.Header.Get(l.requestID); id != "" {
			reqAttrs = append(reqAttrs, slog.String("id", id))
		}
	}
	respAttrs := append(all[requestAttrCap:requestAttrCap],
		slog.Int("status", status),
		slog.Int64("bytes", st.bytes),
		slog.Duration("latency", time.Since(start)),
	)
	if aborted {
		respAttrs = append(respAttrs, slog.Bool("aborted", true))
	}
	request := slog.GroupAttrs("request", reqAttrs...)
	response := slog.GroupAttrs("response", respAttrs...)
	added := st.attrs.take()
	switch {
	case panicked && v != nil && len(added) > 0:
		l.logger.LogAttrs(ctx, level, "http request", append(added, request, response, slog.Any("panic", v))...)
	case panicked && v != nil:
		l.logger.LogAttrs(ctx, level, "http request", request, response, slog.Any("panic", v))
	case len(added) > 0:
		l.logger.LogAttrs(ctx, level, "http request", append(added, request, response)...)
	default:
		l.logger.LogAttrs(ctx, level, "http request", request, response)
	}
}

// redactQuery returns the raw query with the values of the parameters in
// secrets replaced by "*******", keeping everything else as it was. It
// allocates only when it replaces a value.
func redactQuery(secrets map[string]struct{}, query string) string {
	var b strings.Builder
	start := 0 // query[start:] is not yet in b
	for rest, offset := query, 0; rest != ""; {
		pair, next, _ := strings.Cut(rest, "&")
		end := offset + len(pair)
		if key, value, ok := strings.Cut(pair, "="); ok && value != "" && containsFold(secrets, unescapeKey(key)) {
			b.WriteString(query[start : end-len(value)])
			b.WriteString("*******")
			start = end
		}
		rest, offset = next, end+1
	}
	if start == 0 {
		return query
	}
	b.WriteString(query[start:])
	return b.String()
}

// unescapeKey decodes a query parameter name, or returns it as is when it
// has nothing to decode or is malformed.
func unescapeKey(key string) string {
	if !strings.ContainsAny(key, "%+") {
		return key
	}
	if k, err := url.QueryUnescape(key); err == nil {
		return k
	}
	return key
}

// remoteHost is the default [HTTPConfig.ClientIP].
func remoteHost(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// AddRequestAttrs adds attributes to the record that HTTPMiddleware writes
// for the request whose context ctx descends from, such as the caller that
// an inner handler identified. It reports false, and does nothing, when ctx
// belongs to no logged request. It is safe for concurrent use.
func AddRequestAttrs(ctx context.Context, attrs ...slog.Attr) bool {
	bag, ok := ctx.Value(requestAttrsKey{}).(*requestAttrs)
	if !ok {
		return false
	}
	bag.mu.Lock()
	bag.attrs = append(bag.attrs, attrs...)
	bag.mu.Unlock()
	return true
}

type requestAttrsKey struct{}

// requestAttrs collects the attributes added during one request. It is also
// the request's context, which saves allocating a separate one. A handler
// may hand its context to a goroutine that outlives it, hence the mutex.
type requestAttrs struct {
	context.Context
	mu    sync.Mutex
	attrs []slog.Attr
}

func (b *requestAttrs) Value(key any) any {
	if key == (requestAttrsKey{}) {
		return b
	}
	return b.Context.Value(key)
}

// take returns a copy of the attributes added so far, with room for three
// more, or nil when there are none.
func (b *requestAttrs) take() []slog.Attr {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.attrs) == 0 {
		return nil
	}
	out := make([]slog.Attr, len(b.attrs), len(b.attrs)+3)
	copy(out, b.attrs)
	return out
}

// responseWriter records the status code and the number of body bytes.
type responseWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *responseWriter) WriteHeader(code int) {
	// Informational 1xx responses may precede the final status.
	if w.status == 0 && code >= http.StatusOK {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *responseWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// ReadFrom keeps the underlying writer's [io.ReaderFrom], such as the
// sendfile path that [http.ServeFile] and [http.FileServer] take, while
// counting the bytes.
func (w *responseWriter) ReadFrom(r io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := io.Copy(w.ResponseWriter, r)
	w.bytes += n
	return n, err
}

// Unwrap lets [http.ResponseController] reach the underlying writer.
func (w *responseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// Flush keeps streaming handlers working when they assert [http.Flusher].
func (w *responseWriter) Flush() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *responseWriter) statusCode() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}
