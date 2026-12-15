package allowlist

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEmails_Contains(t *testing.T) {
	e := Emails{"User@Example.com", "other@example.com"}
	tests := []struct {
		email string
		want  bool
	}{
		{email: "user@example.com", want: true},
		{email: "USER@EXAMPLE.COM", want: true},
		{email: "other@example.com", want: true},
		{email: "stranger@example.com", want: false},
		{email: "", want: false},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, e.Contains(tt.email), tt.email)
	}
	assert.False(t, Emails(nil).Contains("user@example.com"))
}
