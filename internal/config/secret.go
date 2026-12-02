package config

import (
	"log/slog"
	"net/url"
	"strings"
)

const redactedMask = "[REDACTED]"

// Secret holds a sensitive configuration string that redacts itself in logs,
// formatted output, and text/JSON serialization.
type Secret string

// Value returns the underlying raw secret value.
func (s Secret) Value() string {
	return string(s)
}

// IsEmpty reports whether the secret is empty.
func (s Secret) IsEmpty() bool {
	return string(s) == ""
}

// String implements fmt.Stringer without exposing the secret value.
func (s Secret) String() string {
	if s.IsEmpty() {
		return ""
	}
	return redactedMask
}

// GoString implements fmt.GoStringer so %#v formatting cannot leak the secret.
func (s Secret) GoString() string {
	return s.String()
}

// LogValue implements slog.LogValuer so structured logs never emit the raw secret.
func (s Secret) LogValue() slog.Value {
	return slog.StringValue(s.String())
}

// MarshalText implements encoding.TextMarshaler so JSON/text encoding redacts the secret.
func (s Secret) MarshalText() ([]byte, error) {
	return []byte(s.String()), nil
}

// DSN holds a database connection string whose credentials are automatically
// redacted in logs, formatted output, and text/JSON serialization.
type DSN string

// Value returns the underlying raw connection string.
func (d DSN) Value() string {
	return string(d)
}

// IsEmpty reports whether the DSN is empty.
func (d DSN) IsEmpty() bool {
	return string(d) == ""
}

// String implements fmt.Stringer, preserving scheme/host/path while redacting
// embedded passwords and sensitive query parameters. If parsing fails, it
// fails closed by returning "[REDACTED]".
func (d DSN) String() string {
	raw := string(d)
	if raw == "" {
		return ""
	}
	return redactDSN(raw)
}

// GoString implements fmt.GoStringer without exposing credentials.
func (d DSN) GoString() string {
	return d.String()
}

// LogValue implements slog.LogValuer without exposing credentials.
func (d DSN) LogValue() slog.Value {
	return slog.StringValue(d.String())
}

// MarshalText implements encoding.TextMarshaler without exposing credentials.
func (d DSN) MarshalText() ([]byte, error) {
	return []byte(d.String()), nil
}

func redactDSN(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.Opaque != "" || u.Fragment != "" {
		return redactedMask
	}
	if strings.Contains(u.Path, "@") || strings.Contains(u.RawQuery, "@") || strings.Contains(u.Host, "@") {
		return redactedMask
	}

	const placeholder = "graft-redacted-secret-placeholder"
	hasPassword := false
	if u.User != nil {
		if _, ok := u.User.Password(); ok {
			hasPassword = true
			u.User = url.UserPassword(u.User.Username(), placeholder)
		}
	}

	redactedQuery := false
	if u.RawQuery != "" {
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			return redactedMask
		}
		for key := range q {
			switch strings.ToLower(key) {
			case "password", "pass", "sslpassword":
				q.Set(key, placeholder)
				redactedQuery = true
			}
		}
		if redactedQuery {
			u.RawQuery = q.Encode()
		}
	}

	out := u.String()
	if hasPassword || redactedQuery {
		out = strings.ReplaceAll(out, placeholder, redactedMask)
	}
	return out
}
