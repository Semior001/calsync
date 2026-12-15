package redact

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSecret(t *testing.T) {
	const value = "supersecret"
	s := Secret(value)

	t.Run("fmt", func(t *testing.T) {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
			out := fmt.Sprintf(verb, s)
			assert.NotContains(t, out, value, verb)
			out = fmt.Sprintf(verb, struct{ Token Secret }{Token: s})
			assert.NotContains(t, out, value, "struct "+verb)
		}
	})

	t.Run("String and GoString", func(t *testing.T) {
		assert.Equal(t, redacted, s.String())
		assert.Equal(t, redacted, s.GoString())
	})

	t.Run("slog", func(t *testing.T) {
		var buf bytes.Buffer
		for _, h := range []slog.Handler{slog.NewTextHandler(&buf, nil), slog.NewJSONHandler(&buf, nil)} {
			slog.New(h).Info("msg", "token", s, "any", any(s), "nested", struct{ Token Secret }{Token: s})
		}
		assert.NotContains(t, buf.String(), value)
		assert.Contains(t, buf.String(), redacted)
	})

	t.Run("text and json", func(t *testing.T) {
		b, err := s.MarshalText()
		require.NoError(t, err)
		assert.Equal(t, redacted, string(b))

		b, err = json.Marshal(struct{ Token Secret }{Token: s})
		require.NoError(t, err)
		assert.JSONEq(t, `{"Token":"****"}`, string(b))
	})

	t.Run("value is reachable by conversion", func(t *testing.T) {
		assert.Equal(t, value, string(s))
	})
}
