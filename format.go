package sl

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/luminyra/coll"
)

// Formatter rewrites one attribute. groups lists the enclosing group names,
// outermost first; it is only valid during the call and must not be kept. It
// returns the new value and true, or false to leave the attribute unchanged.
type Formatter func(groups []string, a slog.Attr) (slog.Value, bool)

// NewFormatHandler returns a handler that applies formatters, then passes
// records to next.
func NewFormatHandler(next slog.Handler, formatters ...Formatter) slog.Handler {
	return &formatHandler{next: next, formatters: slices.Clone(formatters)}
}

// FormatMiddleware returns a Middleware that wraps a handler with
// NewFormatHandler.
func FormatMiddleware(formatters ...Formatter) Middleware {
	formatters = slices.Clone(formatters)
	return func(next slog.Handler) slog.Handler {
		return &formatHandler{next: next, formatters: formatters}
	}
}

type formatHandler struct {
	next       slog.Handler
	formatters []Formatter
	groups     []string
}

func (h *formatHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

// maxInlineAttrs is the number of attributes that Handle formats in a stack
// buffer before it starts to allocate.
const maxInlineAttrs = 16

func (h *formatHandler) Handle(ctx context.Context, r slog.Record) error {
	var (
		attrsBuf  [maxInlineAttrs]slog.Attr
		isChanged bool
	)
	attrs := attrsBuf[:0]
	r.Attrs(func(a slog.Attr) bool {
		formatted, changed := h.format(h.groups, a)
		attrs = append(attrs, formatted)
		isChanged = isChanged || changed
		return true
	})
	if !isChanged {
		// Nothing to rewrite: pass the record on as is, without copying it.
		return h.next.Handle(ctx, r)
	}
	out := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	out.AddAttrs(attrs...)
	return h.next.Handle(ctx, out)
}

func (h *formatHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	formatted := coll.Map(attrs, func(a slog.Attr) slog.Attr {
		a, _ = h.format(h.groups, a)
		return a
	})
	return &formatHandler{next: h.next.WithAttrs(formatted), formatters: h.formatters, groups: h.groups}
}

func (h *formatHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	// Clip the result too: append may grow the array with room to spare,
	// and format relies on h.groups having none, so that every Handle call
	// appends to a buffer of its own.
	return &formatHandler{
		next:       h.next.WithGroup(name),
		formatters: h.formatters,
		groups:     slices.Clip(append(slices.Clip(h.groups), name)),
	}
}

// format applies the formatters to a and, for a group, to its members. It
// reports whether the result differs from a, so that unchanged records can
// skip being copied.
func (h *formatHandler) format(groups []string, a slog.Attr) (slog.Attr, bool) {
	// A LogValuer is resolved once here; handing the resolved value on spares
	// the next handler from calling LogValue again.
	changed := a.Value.Kind() == slog.KindLogValuer
	a.Value = a.Value.Resolve()
	for _, f := range h.formatters {
		if v, ok := f(groups, a); ok {
			a.Value = v.Resolve()
			changed = true
		}
	}
	if a.Value.Kind() == slog.KindGroup {
		members := a.Value.Group()
		// Groups are formatted depth first, so nested levels can share one
		// buffer. It is allocated, with room to spare, only when a record
		// has a group; h.groups itself is clipped and never written to.
		inner := groups
		if len(inner) == cap(inner) {
			inner = slices.Grow(inner, 4)
		}
		inner = append(inner, a.Key)
		var formatted []slog.Attr // allocated on the first changed member
		for i, m := range members {
			fm, ok := h.format(inner, m)
			if ok && formatted == nil {
				formatted = make([]slog.Attr, len(members))
				copy(formatted, members[:i])
			}
			if formatted != nil {
				formatted[i] = fm
			}
		}
		if formatted != nil {
			a.Value = slog.GroupValue(formatted...)
			changed = true
		}
	}
	return a, changed
}

// ForKey rewrites attributes with the given key at any depth.
func ForKey(key string, fn func(slog.Value) slog.Value) Formatter {
	return func(_ []string, a slog.Attr) (slog.Value, bool) {
		if a.Key != key {
			return a.Value, false
		}
		return fn(a.Value), true
	}
}

// ForKind rewrites attributes whose value has the given kind.
func ForKind(kind slog.Kind, fn func(slog.Value) slog.Value) Formatter {
	return func(_ []string, a slog.Attr) (slog.Value, bool) {
		if a.Value.Kind() != kind {
			return a.Value, false
		}
		return fn(a.Value), true
	}
}

// ForType rewrites attributes whose value, stored with [slog.Any], is of
// type T or, when T is an interface, implements it.
func ForType[T any](fn func(T) slog.Value) Formatter {
	return func(_ []string, a slog.Attr) (slog.Value, bool) {
		if a.Value.Kind() != slog.KindAny {
			return a.Value, false
		}
		v, ok := a.Value.Any().(T)
		if !ok {
			return a.Value, false
		}
		return fn(v), true
	}
}

// Redact replaces the values of the given keys with "*******" at any depth.
// Keys match without regard to case, so "authorization" also covers
// "Authorization", the form [net/http.Header] uses. Only attributes and
// groups are searched: values logged with [slog.Any], such as structs and
// maps, are not looked into.
func Redact(keys ...string) Formatter {
	set := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		set[strings.ToLower(k)] = struct{}{}
	}
	return func(_ []string, a slog.Attr) (slog.Value, bool) {
		if !containsFold(set, a.Key) {
			return a.Value, false
		}
		return slog.StringValue("*******"), true
	}
}

// maxFoldKey is the longest key that containsFold lowercases on the stack.
const maxFoldKey = 64

// containsFold reports whether set, whose keys are lowercase, holds key in
// any case. It allocates only for keys longer than maxFoldKey or with
// non-ASCII bytes, which attribute keys rarely are.
func containsFold(set map[string]struct{}, key string) bool {
	if _, ok := set[key]; ok {
		return true
	}
	if len(key) > maxFoldKey {
		_, ok := set[strings.ToLower(key)]
		return ok
	}
	var buf [maxFoldKey]byte
	lower := buf[:len(key)]
	hasUpper := false
	for i := range len(key) {
		c := key[i]
		if c >= utf8.RuneSelf {
			_, ok := set[strings.ToLower(key)]
			return ok
		}
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
			hasUpper = true
		}
		lower[i] = c
	}
	if !hasUpper {
		return false
	}
	// The compiler looks the key up without copying the bytes to a string.
	_, ok := set[string(lower)]
	return ok
}

// FormatErrors turns error values into a group with the error message and
// its Go type. The standard library's plain errors, from errors.New,
// fmt.Errorf and errors.Join, say nothing by their type: for those the group
// names the first error wrapped inside that has a type of its own, and has
// no type when there is none. An error that is itself a [slog.LogValuer] is logged through
// LogValue and never reaches a formatter. When such an error is wrapped
// deeper in the chain, for example by fmt.Errorf with %w, the group also
// carries the members of the group it logs as, so structured details such as
// an error code or a stack trace survive the wrapping. The outer error still
// provides the message and type.
//
// Like the standard handlers, FormatErrors does not let a broken error crash
// the caller: a nil pointer whose Error method panics, such as a typed nil
// returned as an error, logs the message "<nil>", and any other panic in
// Error logs "!PANIC: " followed by the panic value.
func FormatErrors() Formatter {
	return ForType(func(err error) slog.Value {
		attrs := []slog.Attr{slog.String("message", errorMessage(err))}
		return slog.GroupValue(appendErrorDetails(attrs, err)...)
	})
}

// errorMessage returns err.Error(), recovering a panic the way slog's
// handlers do.
func errorMessage(err error) (msg string) {
	defer func() {
		if r := recover(); r != nil {
			if v := reflect.ValueOf(err); v.Kind() == reflect.Pointer && v.IsNil() {
				msg = "<nil>"
				return
			}
			msg = fmt.Sprintf("!PANIC: %v", r)
		}
	}()
	return err.Error()
}

// appendErrorDetails appends the type of err and the members of a wrapped
// LogValuer's group. An Unwrap method that panics, as on a typed nil, ends
// the details there.
func appendErrorDetails(attrs []slog.Attr, err error) (out []slog.Attr) {
	out = attrs
	defer func() {
		if recover() != nil {
			out = attrs
		}
	}()
	if t := errorType(err); t != "" {
		attrs = append(attrs, slog.String("type", t))
	}
	if lv := wrappedLogValuer(err); lv != nil {
		// AnyValue(...).Resolve recovers a panicking LogValue, as
		// slog does for top-level values.
		if v := slog.AnyValue(lv).Resolve(); v.Kind() == slog.KindGroup {
			for _, a := range v.Group() {
				if a.Key != "message" && a.Key != "type" {
					attrs = append(attrs, a)
				}
			}
		}
	}
	return attrs
}

// plainErrorTypes are the standard library's anonymous error types, taken
// from the errors that make them so that they stay right if they change.
var plainErrorTypes = func() map[reflect.Type]bool {
	inner := errors.New("")
	types := make(map[reflect.Type]bool)
	for _, err := range []error{inner, errors.Join(inner), fmt.Errorf("%w", inner), fmt.Errorf("%w%w", inner, inner)} {
		types[reflect.TypeOf(err)] = true
	}
	return types
}()

// errorType returns the Go type of the first error in the chain of err, depth
// first, that is not one of plainErrorTypes, or "" when all of them are.
func errorType(err error) string {
	for err != nil {
		if t := reflect.TypeOf(err); !plainErrorTypes[t] {
			return t.String()
		}
		switch u := err.(type) {
		case interface{ Unwrap() error }:
			err = u.Unwrap()
		case interface{ Unwrap() []error }:
			for _, e := range u.Unwrap() {
				if t := errorType(e); t != "" {
					return t
				}
			}
			return ""
		default:
			return ""
		}
	}
	return ""
}

// wrappedLogValuer returns the first error in the chain of err that is a
// [slog.LogValuer], following Unwrap depth first like [errors.As] but without
// consulting As methods. It walks the chain by hand because errors.As would
// allocate its target on every call.
func wrappedLogValuer(err error) slog.LogValuer {
	for err != nil {
		if lv, ok := err.(slog.LogValuer); ok {
			return lv
		}
		switch u := err.(type) {
		case interface{ Unwrap() error }:
			err = u.Unwrap()
		case interface{ Unwrap() []error }:
			for _, e := range u.Unwrap() {
				if lv := wrappedLogValuer(e); lv != nil {
					return lv
				}
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}

// FormatTimes formats time values with layout in loc. A nil loc keeps each
// time's own location.
func FormatTimes(layout string, loc *time.Location) Formatter {
	return ForKind(slog.KindTime, func(v slog.Value) slog.Value {
		t := v.Time()
		if loc != nil {
			t = t.In(loc)
		}
		return slog.StringValue(t.Format(layout))
	})
}

// FormatDurations writes durations as text, such as "1.5ms", in place of the
// integer nanoseconds that [slog.JSONHandler] writes.
func FormatDurations() Formatter {
	return ForKind(slog.KindDuration, func(v slog.Value) slog.Value {
		return slog.StringValue(v.Duration().String())
	})
}
