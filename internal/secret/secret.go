// Package secret holds a string that cannot be printed, logged or serialised by accident.
package secret

import (
	"fmt"
	"log/slog"
)

const redacted = "[redacted]"

// Value wraps a credential. Every formatting route yields "[redacted]"; only
// Reveal returns the text. Keep Values in exported fields: fmt cannot call
// methods on unexported ones.
type Value struct{ s string }

func New(s string) Value { return Value{s} }

// Reveal returns the secret. Call it only where the value leaves for its one
// intended reader: GitHub, the credential file or a job's VM.
func (v Value) Reveal() string { return v.s }

func (v Value) Empty() bool                  { return v.s == "" }
func (v Value) String() string               { return redacted }
func (v Value) GoString() string             { return redacted }
func (v Value) Format(f fmt.State, _ rune)   { _, _ = f.Write([]byte(redacted)) }
func (v Value) LogValue() slog.Value         { return slog.StringValue(redacted) }
func (v Value) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }
