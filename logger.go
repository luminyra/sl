package sl

import (
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
)

// Format is how a logger from [New] writes records.
type Format string

const (
	// JSON writes one JSON object per record, for log collectors.
	JSON Format = "json"
	// Text writes key=value pairs, for reading in a terminal.
	Text Format = "text"
)

// UnmarshalText accepts "json" and "text", in any case, so that a Format
// can be read from a configuration file or the environment.
func (f *Format) UnmarshalText(b []byte) error {
	switch v := Format(strings.ToLower(string(b))); v {
	case JSON, Text:
		*f = v
		return nil
	}
	return fmt.Errorf("sl: unknown log format %q, want json or text", b)
}

// Config selects the level and format of a logger from [New]. Its tags let
// github.com/luminyra/conf and YAML decoders fill it; nest it in a
// service's configuration under env:"LOG" to read LOG_LEVEL and
// LOG_FORMAT. The zero Config logs JSON at Info.
type Config struct {
	Level  slog.Level `yaml:"level" json:"level" env:"LEVEL" default:"info" usage:"lowest level logged: debug, info, warn or error"`
	Format Format     `yaml:"format" json:"format" env:"FORMAT" default:"json" usage:"json or text"`
}

// SecretKeys are attribute keys that commonly hold credentials. [New]
// redacts them at any depth and in any case, and [HTTPMiddleware] masks
// query parameters with these names.
var SecretKeys = []string{
	"password", "new_password", "passwd", "secret", "client_secret",
	"token", "access_token", "refresh_token", "id_token",
	"api_key", "apikey", "private_key", "authorization", "cookie", "set-cookie",
}

// New returns a logger that writes to w as cfg says, with the defaults a
// service wants: values under [SecretKeys] are redacted at any depth,
// errors become groups with their message and type ([FormatErrors]), and
// durations become text such as "1.5ms" ([FormatDurations]).
//
// middleware wraps the handler, the first outermost, as in [Chain]. The
// defaults run after it, so they also cover the attributes it adds. Add
// redaction for more keys with another middleware:
//
//	logger := sl.New(os.Stdout, cfg.Log, sl.FormatMiddleware(sl.Redact("admin_token")))
func New(w io.Writer, cfg Config, middleware ...Middleware) *slog.Logger {
	opts := &slog.HandlerOptions{Level: cfg.Level}
	var h slog.Handler
	if cfg.Format == Text {
		h = slog.NewTextHandler(w, opts)
	} else {
		h = slog.NewJSONHandler(w, opts)
	}
	defaults := FormatMiddleware(Redact(SecretKeys...), FormatErrors(), FormatDurations())
	return slog.New(Chain(h, append(slices.Clip(middleware), defaults)...))
}
