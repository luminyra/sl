package sl

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestNewDefaults(t *testing.T) {
	var out bytes.Buffer
	logger := New(&out, Config{})
	logger.Debug("hidden")
	logger.Info("signed in", "password", "hunter2", slog.Group("auth", "token", "abc"), "took", 1500*time.Microsecond, "error", errors.New("x"))
	got := out.String()
	want := `"msg":"signed in","password":"*******","auth":{"token":"*******"},"took":"1.5ms","error":{"message":"x"}}`
	if strings.Contains(got, "hidden") || !strings.HasPrefix(got, `{"time":`) || !strings.Contains(got, want) {
		t.Fatalf("output = %s", got)
	}
}

func TestNewRedactsHeaderCase(t *testing.T) {
	var out bytes.Buffer
	New(&out, Config{}).Info("x", slog.Group("header", "Authorization", "Bearer abc", "Set-Cookie", "sid=1"), "Password", "p")
	got := out.String()
	want := `"header":{"Authorization":"*******","Set-Cookie":"*******"},"Password":"*******"`
	if !strings.Contains(got, want) {
		t.Fatalf("output = %s", got)
	}
}

func TestNewTextAndLevel(t *testing.T) {
	var out bytes.Buffer
	New(&out, Config{Level: slog.LevelDebug, Format: Text}).Debug("x", "secret", "s")
	if got := out.String(); !strings.Contains(got, "level=DEBUG msg=x secret=*******") {
		t.Fatalf("output = %s", got)
	}
}

// Middleware runs before the defaults, so what it adds is redacted too.
func TestNewMiddlewareRunsFirst(t *testing.T) {
	var out bytes.Buffer
	addToken := func(next slog.Handler) slog.Handler {
		return handlerFunc{next: next, handle: func(ctx context.Context, r slog.Record) error {
			r.AddAttrs(slog.String("token", "from-middleware"), slog.String("admin_token", "a"))
			return next.Handle(ctx, r)
		}}
	}
	New(&out, Config{}, addToken, FormatMiddleware(Redact("admin_token"))).Info("x")
	if got := out.String(); strings.Contains(got, "from-middleware") || strings.Contains(got, `"a"`) {
		t.Fatalf("output = %s", got)
	}
}

func TestFormatText(t *testing.T) {
	var f Format
	for in, want := range map[string]Format{"json": JSON, "TEXT": Text} {
		if err := f.UnmarshalText([]byte(in)); err != nil || f != want {
			t.Errorf("%q: %q, %v", in, f, err)
		}
	}
	if err := f.UnmarshalText([]byte("xml")); err == nil {
		t.Error("xml was accepted")
	}
}

type handlerFunc struct {
	next   slog.Handler
	handle func(context.Context, slog.Record) error
}

func (h handlerFunc) Enabled(ctx context.Context, l slog.Level) bool  { return h.next.Enabled(ctx, l) }
func (h handlerFunc) Handle(ctx context.Context, r slog.Record) error { return h.handle(ctx, r) }
func (h handlerFunc) WithAttrs(as []slog.Attr) slog.Handler           { return h.next.WithAttrs(as) }
func (h handlerFunc) WithGroup(n string) slog.Handler                 { return h.next.WithGroup(n) }
