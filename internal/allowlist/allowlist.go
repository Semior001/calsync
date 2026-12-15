// Package allowlist holds the accounts allowed to use calsync.
package allowlist

import (
	"strings"

	"github.com/samber/lo"
)

// Emails is a list of allowed account emails.
type Emails []string

// Contains reports whether email is in the list, ignoring case.
func (e Emails) Contains(email string) bool {
	return lo.ContainsBy(e, func(a string) bool { return strings.EqualFold(a, email) })
}
