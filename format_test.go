package sl

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func newFormatLogger(buf *bytes.Buffer, formatters ...Formatter) *slog.Logger {
	text := slog.NewTextHandler(buf, &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})
	return slog.New(NewFormatHandler(text, formatters...))
}

func TestRedactAtAnyDepth(t *testing.T) {
	var buf bytes.Buffer
	logger := newFormatLogger(&buf, Redact("password", "token"))
	logger.With("token", "abc").WithGroup("user").Info("login",
		"name", "ann",
		"password", "secret",
		slog.Group("auth", "token", "xyz"),
	)
	got := buf.String()
	if strings.Contains(got, "secret") || strings.Contains(got, "abc") || strings.Contains(got, "xyz") {
		t.Fatalf("secret leaked: %q", got)
	}
	for _, want := range []string{"token=*******", "user.name=ann", "user.password=*******", "user.auth.token=*******"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
}

func TestRedactIgnoresCase(t *testing.T) {
	var buf bytes.Buffer
	logger := newFormatLogger(&buf, Redact("authorization", "Set-Cookie", "café_key"))
	long := strings.Repeat("x", maxFoldKey) + "_Authorization"
	logger.Info("x",
		slog.Group("header", "Authorization", "Bearer abc", "SET-COOKIE", "sid=1", "Accept", "*/*"),
		"CAFÉ_KEY", "k1", "authorization", "lower", "user", "ann", long, "kept",
	)
	got := buf.String()
	for _, leak := range []string{"Bearer", "sid=1", "k1", "lower"} {
		if strings.Contains(got, leak) {
			t.Errorf("%q leaked: %q", leak, got)
		}
	}
	for _, want := range []string{"header.Authorization=*******", "header.SET-COOKIE=*******", "header.Accept=*/*", "CAFÉ_KEY=*******", "user=ann", long + "=kept"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
}

func TestRedactIgnoresCaseWithoutAllocating(t *testing.T) {
	redact := Redact(SecretKeys...)
	attrs := []slog.Attr{slog.String("Authorization", "a"), slog.String("User-Agent", "b"), slog.String("password", "c")}
	allocs := testing.AllocsPerRun(100, func() {
		for _, a := range attrs {
			redact(nil, a)
		}
	})
	if allocs != 0 {
		t.Fatalf("allocs = %v, expected 0", allocs)
	}
}

func TestRedactLongKey(t *testing.T) {
	long := strings.Repeat("k", maxFoldKey+1)
	var buf bytes.Buffer
	newFormatLogger(&buf, Redact(long)).Info("x", strings.ToUpper(long), "v")
	if got := buf.String(); !strings.Contains(got, "=*******") {
		t.Fatalf("output = %q", got)
	}
}

func TestFormatErrors(t *testing.T) {
	var buf bytes.Buffer
	newFormatLogger(&buf, FormatErrors()).Error("failed", "err", fs.ErrNotExist, "other", errors.New("x"))
	got := buf.String()
	if !strings.Contains(got, `err.message="file does not exist" other.message=x`) || strings.Contains(got, "type=") {
		t.Fatalf("output = %q", got)
	}
}

// structuredError stands in for an error type, such as errs.Error, that logs
// itself as a group.
type structuredError struct{ code string }

func (e structuredError) Error() string { return "not found" }

func (e structuredError) LogValue() slog.Value {
	return slog.GroupValue(slog.String("message", e.Error()), slog.String("code", e.code))
}

type scalarError struct{}

func (scalarError) Error() string        { return "scalar" }
func (scalarError) LogValue() slog.Value { return slog.StringValue("ignored") }

type emptyWrapper struct{}

func (emptyWrapper) Error() string { return "empty" }
func (emptyWrapper) Unwrap() error { return nil }

type panickingError struct{}

func (panickingError) Error() string        { return "panicking" }
func (panickingError) LogValue() slog.Value { panic("boom") }

func TestFormatErrorsKeepsWrappedLogValuer(t *testing.T) {
	inner := structuredError{code: "USER_NOT_FOUND"}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"direct", inner, `err.message="not found" err.code=USER_NOT_FOUND`},
		{"wrapped", fmt.Errorf("handler: %w", inner), `err.message="handler: not found" err.type=sl.structuredError err.code=USER_NOT_FOUND`},
		{"joined", errors.Join(errors.New("first"), inner), `err.type=sl.structuredError err.code=USER_NOT_FOUND`},
		{"scalar", fmt.Errorf("w: %w", scalarError{}), `err.message="w: scalar" err.type=sl.scalarError`},
		{"panicking", fmt.Errorf("w: %w", panickingError{}), `err.message="w: panicking" err.type=sl.panickingError`},
		{"joined plain", errors.Join(errors.New("a"), errors.New("b")), `err.message="a\nb"`},
		{"nil unwrap", emptyWrapper{}, `err.message=empty err.type=sl.emptyWrapper`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			newFormatLogger(&buf, FormatErrors()).Error("failed", "err", tc.err)
			got := buf.String()
			if !strings.Contains(got, tc.want) {
				t.Fatalf("output = %q, want it to contain %q", got, tc.want)
			}
			if strings.Count(got, "err.message=") != 1 || strings.Contains(got, "ignored") {
				t.Fatalf("output = %q, want one message and no scalar LogValue", got)
			}
		})
	}
}

// fieldError reads a field in Error and Unwrap, so a nil *fieldError panics.
type fieldError struct{ msg string }

func (e *fieldError) Error() string { return e.msg }
func (e *fieldError) Unwrap() error { return errors.New(e.msg) }

type brokenError struct{}

func (brokenError) Error() string { panic("broken") }

func TestFormatErrorsSurvivesPanickingError(t *testing.T) {
	var typedNil *fieldError
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"typed nil", typedNil, `err.message=<nil> err.type=*sl.fieldError`},
		{"panicking Error", brokenError{}, `err.message="!PANIC: broken" err.type=sl.brokenError`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			newFormatLogger(&buf, FormatErrors()).Error("failed", "err", tc.err)
			if got := buf.String(); !strings.Contains(got, tc.want) {
				t.Fatalf("output = %q, want it to contain %q", got, tc.want)
			}
		})
	}
}

func TestFormatErrorsOmitsPlainType(t *testing.T) {
	var buf bytes.Buffer
	newFormatLogger(&buf, FormatErrors()).Error("failed", "err", errors.Join(errors.New("a"), fmt.Errorf("b: %w", errors.New("c"))))
	if got := buf.String(); strings.Contains(got, "err.type") {
		t.Fatalf("output = %q, want no type for plain errors", got)
	}
}

func TestFormatDurations(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(NewFormatHandler(slog.NewJSONHandler(&buf, nil), FormatDurations()))
	logger.Info("x", "took", 1500*time.Microsecond, slog.Group("g", "ttl", time.Hour))
	if got := buf.String(); !strings.Contains(got, `"took":"1.5ms","g":{"ttl":"1h0m0s"}`) {
		t.Fatalf("output = %q", got)
	}
}

func TestTimeAndKeyFormatters(t *testing.T) {
	var buf bytes.Buffer
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	logger := newFormatLogger(&buf,
		FormatTimes(time.DateOnly, time.UTC),
		ForKey("n", func(v slog.Value) slog.Value { return slog.Int64Value(v.Int64() * 2) }),
	)
	logger.Info("x", "at", at, "n", 21)
	if got := buf.String(); !strings.Contains(got, "at=2026-01-02 n=42") {
		t.Fatalf("output = %q", got)
	}
}

type secret string

func TestForTypeAndMiddleware(t *testing.T) {
	var buf bytes.Buffer
	text := slog.NewTextHandler(&buf, nil)
	h := FormatMiddleware(ForType(func(secret) slog.Value { return slog.StringValue("hidden") }))(text)
	slog.New(h).Info("x", "key", secret("k-123"), "plain", "k-123")
	got := buf.String()
	if !strings.Contains(got, "key=hidden") || !strings.Contains(got, "plain=k-123") {
		t.Fatalf("output = %q", got)
	}
}

func TestForTypeIgnoresOtherKindsAndEmptyGroup(t *testing.T) {
	var buf bytes.Buffer
	logger := newFormatLogger(&buf, ForType(func(int) slog.Value { return slog.StringValue("never") }))
	logger.WithGroup("").Info("x", "n", 1, "s", "text")
	if got := buf.String(); !strings.Contains(got, "n=1 s=text") {
		t.Fatalf("output = %q", got)
	}
}

func BenchmarkFormatHandler(b *testing.B) {
	attrs := []any{"user", "alice", "password", "secret", "err", errors.New("boom"), slog.Group("req", "id", 7, "token", "t")}
	b.Run("bare", func(b *testing.B) {
		logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
		for b.Loop() {
			logger.Info("login", attrs...)
		}
	})
	b.Run("nothing to rewrite", func(b *testing.B) {
		plain := []any{"user", "alice", "n", 3, slog.Group("req", "id", 7, "path", "/")}
		logger := slog.New(NewFormatHandler(slog.NewJSONHandler(io.Discard, nil), Redact("password", "token"), FormatErrors()))
		for b.Loop() {
			logger.Info("login", plain...)
		}
	})
	b.Run("Redact+FormatErrors", func(b *testing.B) {
		logger := slog.New(NewFormatHandler(slog.NewJSONHandler(io.Discard, nil), Redact("password", "token"), FormatErrors()))
		for b.Loop() {
			logger.Info("login", attrs...)
		}
	})
	b.Run("New", func(b *testing.B) {
		// The defaults of New match keys against all of SecretKeys, in
		// any case.
		headers := []any{"user", "alice", "password", "secret", slog.Group("header", "Authorization", "Bearer t", "User-Agent", "curl", "Accept", "*/*")}
		logger := New(io.Discard, Config{})
		for b.Loop() {
			logger.Info("login", headers...)
		}
	})
}

// TestFormatterSeesGroupPaths checks the group paths passed to formatters for
// nested and sibling groups, which share one buffer while formatting.
func TestFormatterSeesGroupPaths(t *testing.T) {
	var seen []string
	record := func(groups []string, a slog.Attr) (slog.Value, bool) {
		if a.Value.Kind() != slog.KindGroup {
			seen = append(seen, strings.Join(append(slices.Clone(groups), a.Key), "."))
		}
		return a.Value, false
	}
	logger := slog.New(NewFormatHandler(slog.NewTextHandler(io.Discard, nil), record)).WithGroup("req")
	logger.Info("x",
		slog.Group("a", slog.Group("b", "k1", 1), "k2", 2),
		slog.Group("c", "k3", 3),
		"k4", 4,
	)
	expected := []string{"req.a.b.k1", "req.a.k2", "req.c.k3", "req.k4"}
	if !slices.Equal(seen, expected) {
		t.Fatalf("paths = %v, expected %v", seen, expected)
	}
}

type lazyValue struct{}

func (lazyValue) LogValue() slog.Value { return slog.StringValue("resolved") }

func TestUnchangedRecordsPassThrough(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(NewFormatHandler(slog.NewTextHandler(&buf, nil), Redact("password")))
	logger.Info("plain", "user", "alice", slog.Group("g", "n", 1), "lazy", lazyValue{})
	got := buf.String()
	for _, want := range []string{"user=alice", "g.n=1", "lazy=resolved"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
}

// TestDeepGroupsConcurrentHandle logs from many goroutines through a handler
// with three groups, where growing the group path from two to three names
// used to leave spare capacity that format then appended to in place. Run
// it with -race.
func TestDeepGroupsConcurrentHandle(t *testing.T) {
	var mu sync.Mutex
	paths := make(map[string]bool)
	record := func(groups []string, a slog.Attr) (slog.Value, bool) {
		if a.Value.Kind() != slog.KindGroup {
			path := strings.Join(append(slices.Clone(groups), a.Key), ".")
			mu.Lock()
			paths[path] = true
			mu.Unlock()
		}
		return a.Value, false
	}
	logger := slog.New(NewFormatHandler(slog.NewJSONHandler(io.Discard, nil), record)).
		WithGroup("a").WithGroup("b").WithGroup("c")
	var wg sync.WaitGroup
	for i := range 8 {
		key := fmt.Sprintf("g%d", i)
		wg.Go(func() {
			for range 200 {
				logger.Info("x", slog.Group(key, "k", 1))
			}
		})
	}
	wg.Wait()
	for i := range 8 {
		if want := fmt.Sprintf("a.b.c.g%d.k", i); !paths[want] {
			t.Errorf("missing path %q in %v", want, paths)
		}
	}
	if len(paths) != 8 {
		t.Errorf("paths = %v, expected 8", paths)
	}
}
