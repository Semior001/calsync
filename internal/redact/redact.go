// Package redact provides types that hide their value from fmt, slog and encoders.
package redact

import (
	"fmt"
	"log/slog"
)

const redacted = "****"

// Secret is a string option that never reveals its value when printed,
// logged or marshaled. Read the value with an explicit string(s) conversion.
type Secret string

// String returns a redacted placeholder.
func (s Secret) String() string { return redacted }

// GoString returns a redacted placeholder for %#v.
func (s Secret) GoString() string { return redacted }

// LogValue returns a redacted placeholder for slog.
func (s Secret) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalText returns a redacted placeholder for text and JSON encoders.
func (s Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// Format writes a redacted placeholder for every verb, including the ones
// fmt reports as bad verbs by printing the raw value (%d on a string).
func (s Secret) Format(f fmt.State, _ rune) { _, _ = fmt.Fprint(f, redacted) }
