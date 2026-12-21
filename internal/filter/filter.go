// Package filter decides which feed events a mapping hides, by rules and by
// the user's manual hides, and merges the user's event details into feed
// events.
package filter

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/samber/lo"

	"github.com/Semior001/calsync/internal/ics"
)

// Match says how a rule combines its conditions.
type Match string

// Match modes.
const (
	MatchAll Match = "all"
	MatchAny Match = "any"
)

// Field is the event property a condition tests.
type Field string

// Condition fields.
const (
	FieldTitle   Field = "title"
	FieldShow    Field = "show"
	FieldKind    Field = "kind"
	FieldLength  Field = "length"
	FieldRepeats Field = "repeats"
)

// Op is the comparison of a condition.
type Op string

// Condition operators.
const (
	OpContains    Op = "contains"
	OpNotContains Op = "not_contains"
	OpIs          Op = "is"
	OpAtLeast     Op = "at_least"
	OpAtMost      Op = "at_most"
)

// Values of the fields with a fixed set of values.
const (
	ShowFree   = "free"
	ShowBusy   = "busy"
	KindTimed  = "timed"
	KindAllDay = "allday"
	RepeatsYes = "yes"
	RepeatsNo  = "no"
)

// ErrNoCondition is the error of a rule without conditions.
var ErrNoCondition = errors.New("no conditions")

var (
	errMatch = errors.New("unknown match")
	errField = errors.New("unknown field")
	errOp    = errors.New("unknown operator")
	errValue = errors.New("bad value")

	errDetailEmpty   = errors.New("no title, location or description")
	errDetailLong    = errors.New("too long")
	errDetailNewline = errors.New("has a line break")
)

// Limits of the detail fields, in runes.
const (
	maxSummary     = 1024
	maxLocation    = 1024
	maxDescription = 8192
)

// Condition tests one property of an event. Length values are minutes,
// as ics.Event.Minutes counts them.
type Condition struct {
	Field Field  `json:"field"`
	Op    Op     `json:"op"`
	Value string `json:"value"`
}

// Rule hides the events it matches while it is enabled.
type Rule struct {
	ID         string
	MappingID  string
	Name       string
	Enabled    bool
	Match      Match
	Conditions []Condition
	CreatedAt  time.Time
}

// Hide is a manual hide of a feed event. An empty Key hides the whole
// series or single event; otherwise Key is the original start of one
// occurrence, as gcal.OriginalStart renders it.
type Hide struct {
	UID string
	Key string
}

// Detail is the user's title, location and description for a feed event.
// Key works as in Hide: empty for the whole series or single event,
// otherwise the original start of one occurrence.
type Detail struct {
	UID         string
	Key         string
	Summary     string
	Description string
	Location    string
}

// Set is what a mapping changes about its feed: the filters and the
// event details.
type Set struct {
	Rules   []Rule
	Hides   []Hide
	Details []Detail
}

// Over returns the occurrence detail d merged over the series detail:
// each non-empty field of d wins. UID and Key stay those of d.
func (d Detail) Over(series Detail) Detail {
	pick := func(occ, ser string) string {
		if occ != "" {
			return occ
		}
		return ser
	}
	d.Summary = pick(d.Summary, series.Summary)
	d.Description = pick(d.Description, series.Description)
	d.Location = pick(d.Location, series.Location)
	return d
}

// Apply returns ev with the detail filled in. The feed wins where it has
// real data: the title is replaced only when the feed title is generic,
// the location only fills an empty one, and the description is appended
// below the feed description. Apply must run once on the raw feed event:
// a second call would see the user title as real and append twice.
func (d Detail) Apply(ev ics.Event) ics.Event {
	if d.Summary != "" && genericTitle(ev.Summary) {
		ev.Summary = d.Summary
	}
	if d.Location != "" && strings.TrimSpace(ev.Location) == "" {
		ev.Location = d.Location
	}
	if d.Description == "" {
		return ev
	}
	if strings.TrimSpace(ev.Description) == "" {
		ev.Description = d.Description
		return ev
	}
	ev.Description += "\n\n" + d.Description
	return ev
}

// genericTitle reports whether a feed title carries no meaning, like the
// free/busy words Outlook publishes in a busy-only calendar.
func genericTitle(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "busy", "tentative", "free", "out of office", "working elsewhere":
		return true
	default:
		return false
	}
}

// Empty reports that every field of d is blank.
func (d Detail) Empty() bool {
	return strings.TrimSpace(d.Summary) == "" && strings.TrimSpace(d.Description) == "" &&
		strings.TrimSpace(d.Location) == ""
}

// Validate checks the trimmed fields: at least one is set, none is over
// its limit, and the title and the location are single lines.
func (d Detail) Validate() error {
	if d.Empty() {
		return errDetailEmpty
	}
	summary, desc, loc := strings.TrimSpace(d.Summary), strings.TrimSpace(d.Description), strings.TrimSpace(d.Location)
	fields := []struct {
		name, value string
		limit       int
		line        bool
	}{
		{"title", summary, maxSummary, true},
		{"location", loc, maxLocation, true},
		{"description", desc, maxDescription, false},
	}
	for _, f := range fields {
		if n := utf8.RuneCountInString(f.value); n > f.limit {
			return fmt.Errorf("%s: %w: %d characters, at most %d", f.name, errDetailLong, n, f.limit)
		}
		if f.line && strings.ContainsAny(f.value, "\r\n") {
			return fmt.Errorf("%s: %w", f.name, errDetailNewline)
		}
	}
	return nil
}

// Matches reports whether ev meets the rule's conditions. It ignores
// Enabled and assumes the rule is valid: an invalid condition never matches.
func (r Rule) Matches(ev ics.Event) bool {
	if len(r.Conditions) == 0 {
		return false
	}
	test := func(c Condition) bool { return c.matches(ev) }
	if r.Match == MatchAny {
		return lo.SomeBy(r.Conditions, test)
	}
	return lo.EveryBy(r.Conditions, test)
}

func (c Condition) matches(ev ics.Event) bool {
	switch c.Field {
	case FieldTitle:
		if c.Value == "" {
			return false
		}
		has := strings.Contains(strings.ToLower(ev.Summary), strings.ToLower(c.Value))
		return has == (c.Op == OpContains)
	case FieldShow:
		return (ev.Transparent && c.Value == ShowFree) || (!ev.Transparent && c.Value == ShowBusy)
	case FieldKind:
		allDay := ev.Start.Date != ""
		return (allDay && c.Value == KindAllDay) || (!allDay && c.Value == KindTimed)
	case FieldLength:
		limit, err := strconv.Atoi(c.Value)
		if err != nil {
			return false
		}
		mins, err := ev.Minutes()
		if err != nil {
			return false
		}
		if c.Op == OpAtLeast {
			return mins >= limit
		}
		return mins <= limit
	case FieldRepeats:
		repeats := len(ev.RRules) > 0 || ev.RecurrenceID != nil
		return (repeats && c.Value == RepeatsYes) || (!repeats && c.Value == RepeatsNo)
	default:
		return false
	}
}

// Validate checks every rule, disabled ones included, and names the first
// invalid rule by ID.
func (s Set) Validate() error {
	for _, r := range s.Rules {
		if err := r.Validate(); err != nil {
			return fmt.Errorf("rule %s: %w", r.ID, err)
		}
	}
	for _, d := range s.Details {
		if err := d.Validate(); err != nil {
			return fmt.Errorf("detail %q %q: %w", d.UID, d.Key, err)
		}
	}
	return nil
}

// Validate checks the match and the conditions of the rule.
func (r Rule) Validate() error {
	if r.Match != MatchAll && r.Match != MatchAny {
		return fmt.Errorf("%w %q", errMatch, r.Match)
	}
	// a rule with no conditions would hide every event under "all"
	if len(r.Conditions) == 0 {
		return ErrNoCondition
	}
	for i, c := range r.Conditions {
		if err := c.validate(); err != nil {
			return fmt.Errorf("condition %d: %w", i, err)
		}
	}
	return nil
}

func (c Condition) validate() error {
	ops := func(allowed ...Op) error {
		if !slices.Contains(allowed, c.Op) {
			return fmt.Errorf("%w %q for %s", errOp, c.Op, c.Field)
		}
		return nil
	}
	values := func(allowed ...string) error {
		if err := ops(OpIs); err != nil {
			return err
		}
		if !slices.Contains(allowed, c.Value) {
			return fmt.Errorf("%w %q for %s", errValue, c.Value, c.Field)
		}
		return nil
	}

	switch c.Field {
	case FieldTitle:
		return ops(OpContains, OpNotContains)
	case FieldShow:
		return values(ShowFree, ShowBusy)
	case FieldKind:
		return values(KindTimed, KindAllDay)
	case FieldRepeats:
		return values(RepeatsYes, RepeatsNo)
	case FieldLength:
		if err := ops(OpAtLeast, OpAtMost); err != nil {
			return err
		}
		if n, err := strconv.Atoi(c.Value); err != nil || n < 0 {
			return fmt.Errorf("%w %q for %s: want minutes", errValue, c.Value, c.Field)
		}
		return nil
	default:
		return fmt.Errorf("%w %q", errField, c.Field)
	}
}

// Fingerprint returns the hex sha256 of what the set hides and fills in,
// independent of order, or "" for no enabled rules, no hides and no
// details. Names, IDs and disabled rules are left out: changing them does
// not change the imported events.
func (s Set) Fingerprint() string {
	lines := make([]string, 0, len(s.Rules)+len(s.Hides)+len(s.Details))
	for _, r := range s.Rules {
		if !r.Enabled {
			continue
		}
		// quoting escapes newlines and spaces, so each line is unambiguous
		parts := make([]string, 0, 2+3*len(r.Conditions))
		parts = append(parts, "rule", strconv.Quote(string(r.Match)))
		for _, c := range r.Conditions {
			parts = append(parts, strconv.Quote(string(c.Field)), strconv.Quote(string(c.Op)), strconv.Quote(c.Value))
		}
		lines = append(lines, strings.Join(parts, " "))
	}
	for _, h := range s.Hides {
		lines = append(lines, "hide "+strconv.Quote(h.UID)+" "+strconv.Quote(h.Key))
	}
	for _, d := range s.Details {
		lines = append(lines, strings.Join([]string{"detail", strconv.Quote(d.UID), strconv.Quote(d.Key),
			strconv.Quote(d.Summary), strconv.Quote(d.Description), strconv.Quote(d.Location)}, " "))
	}
	if len(lines) == 0 {
		return ""
	}
	slices.Sort(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}
