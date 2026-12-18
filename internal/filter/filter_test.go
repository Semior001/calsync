package filter

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Semior001/calsync/internal/ics"
)

func TestRule_Matches(t *testing.T) {
	at := func(h, m int) ics.Time {
		return ics.Time{Time: time.Date(2026, 12, 18, h, m, 0, 0, time.UTC), TZID: "UTC"}
	}
	timed := ics.Event{UID: "a", Summary: "Team Standup", Start: at(10, 0), End: at(10, 30)}
	free := timed
	free.Transparent = true
	allDay := ics.Event{UID: "b", Summary: "Offsite", Start: ics.Time{Date: "2026-12-18"}, End: ics.Time{Date: "2026-12-20"}}
	series := timed
	series.RRules = []string{"RRULE:FREQ=WEEKLY"}
	badDate := allDay
	badDate.End = ics.Time{Date: "2026-13-01"}
	override := timed
	override.RecurrenceID = &ics.Time{Time: at(10, 0).Time, TZID: "UTC"}

	cond := func(f Field, op Op, v string) Condition { return Condition{Field: f, Op: op, Value: v} }
	tests := []struct {
		name  string
		match Match
		conds []Condition
		ev    ics.Event
		want  bool
	}{
		{"title contains, other case", MatchAll, []Condition{cond(FieldTitle, OpContains, "standup")}, timed, true},
		{"title contains, absent", MatchAll, []Condition{cond(FieldTitle, OpContains, "lunch")}, timed, false},
		{"title not contains, absent", MatchAll, []Condition{cond(FieldTitle, OpNotContains, "lunch")}, timed, true},
		{"title not contains, present", MatchAll, []Condition{cond(FieldTitle, OpNotContains, "TEAM")}, timed, false},
		{"title contains, empty value", MatchAll, []Condition{cond(FieldTitle, OpContains, "")}, timed, false},
		{"title not contains, empty value", MatchAll, []Condition{cond(FieldTitle, OpNotContains, "")}, timed, false},
		{"show free on free", MatchAll, []Condition{cond(FieldShow, OpIs, ShowFree)}, free, true},
		{"show free on busy", MatchAll, []Condition{cond(FieldShow, OpIs, ShowFree)}, timed, false},
		{"show busy on busy", MatchAll, []Condition{cond(FieldShow, OpIs, ShowBusy)}, timed, true},
		{"show busy on free", MatchAll, []Condition{cond(FieldShow, OpIs, ShowBusy)}, free, false},
		{"kind timed on timed", MatchAll, []Condition{cond(FieldKind, OpIs, KindTimed)}, timed, true},
		{"kind timed on all-day", MatchAll, []Condition{cond(FieldKind, OpIs, KindTimed)}, allDay, false},
		{"kind allday on all-day", MatchAll, []Condition{cond(FieldKind, OpIs, KindAllDay)}, allDay, true},
		{"kind allday on timed", MatchAll, []Condition{cond(FieldKind, OpIs, KindAllDay)}, timed, false},
		{"length at least, equal", MatchAll, []Condition{cond(FieldLength, OpAtLeast, "30")}, timed, true},
		{"length at least, longer limit", MatchAll, []Condition{cond(FieldLength, OpAtLeast, "31")}, timed, false},
		{"length at most, equal", MatchAll, []Condition{cond(FieldLength, OpAtMost, "30")}, timed, true},
		{"length at most, shorter limit", MatchAll, []Condition{cond(FieldLength, OpAtMost, "29")}, timed, false},
		{"length all-day counts days", MatchAll, []Condition{cond(FieldLength, OpAtLeast, "2880")}, allDay, true},
		{"length all-day under limit", MatchAll, []Condition{cond(FieldLength, OpAtLeast, "2881")}, allDay, false},
		{"length not a number", MatchAll, []Condition{cond(FieldLength, OpAtMost, "long")}, timed, false},
		{"length at most, all-day with a bad date", MatchAll, []Condition{cond(FieldLength, OpAtMost, "100000")}, badDate, false},
		{"repeats yes on series", MatchAll, []Condition{cond(FieldRepeats, OpIs, RepeatsYes)}, series, true},
		{"repeats yes on override", MatchAll, []Condition{cond(FieldRepeats, OpIs, RepeatsYes)}, override, true},
		{"repeats yes on single", MatchAll, []Condition{cond(FieldRepeats, OpIs, RepeatsYes)}, timed, false},
		{"repeats no on single", MatchAll, []Condition{cond(FieldRepeats, OpIs, RepeatsNo)}, timed, true},
		{"repeats no on override", MatchAll, []Condition{cond(FieldRepeats, OpIs, RepeatsNo)}, override, false},
		{"all, every condition met", MatchAll,
			[]Condition{cond(FieldShow, OpIs, ShowFree), cond(FieldLength, OpAtLeast, "30")}, free, true},
		{"all, one condition missed", MatchAll,
			[]Condition{cond(FieldShow, OpIs, ShowFree), cond(FieldLength, OpAtLeast, "60")}, free, false},
		{"any, one condition met", MatchAny,
			[]Condition{cond(FieldShow, OpIs, ShowFree), cond(FieldLength, OpAtLeast, "60")}, free, true},
		{"any, no condition met", MatchAny,
			[]Condition{cond(FieldShow, OpIs, ShowFree), cond(FieldLength, OpAtLeast, "60")}, timed, false},
		{"no conditions", MatchAll, nil, timed, false},
		{"unknown field", MatchAll, []Condition{cond("color", OpIs, "red")}, timed, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := Rule{Match: tt.match, Conditions: tt.conds}
			assert.Equal(t, tt.want, r.Matches(tt.ev))
		})
	}
}

func TestSet_Validate(t *testing.T) {
	cond := func(f Field, op Op, v string) []Condition { return []Condition{{Field: f, Op: op, Value: v}} }
	tests := []struct {
		name    string
		match   Match
		conds   []Condition
		wantErr error
	}{
		{"title contains", MatchAll, cond(FieldTitle, OpContains, "x"), nil},
		{"title not contains empty", MatchAny, cond(FieldTitle, OpNotContains, ""), nil},
		{"show free", MatchAll, cond(FieldShow, OpIs, ShowFree), nil},
		{"kind allday", MatchAll, cond(FieldKind, OpIs, KindAllDay), nil},
		{"length at most", MatchAll, cond(FieldLength, OpAtMost, "0"), nil},
		{"repeats no", MatchAll, cond(FieldRepeats, OpIs, RepeatsNo), nil},
		{"unknown match", "some", cond(FieldShow, OpIs, ShowFree), errMatch},
		{"no conditions", MatchAll, nil, ErrNoCondition},
		{"unknown field", MatchAll, cond("color", OpIs, "red"), errField},
		{"title with is", MatchAll, cond(FieldTitle, OpIs, "x"), errOp},
		{"show with contains", MatchAll, cond(FieldShow, OpContains, ShowFree), errOp},
		{"show bad value", MatchAll, cond(FieldShow, OpIs, "tentative"), errValue},
		{"kind bad value", MatchAll, cond(FieldKind, OpIs, "all-day"), errValue},
		{"repeats bad value", MatchAll, cond(FieldRepeats, OpIs, "true"), errValue},
		{"length with is", MatchAll, cond(FieldLength, OpIs, "30"), errOp},
		{"length not a number", MatchAll, cond(FieldLength, OpAtLeast, "1h"), errValue},
		{"length negative", MatchAll, cond(FieldLength, OpAtLeast, "-5"), errValue},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := Set{Rules: []Rule{
				{ID: "ok", Match: MatchAll, Conditions: cond(FieldShow, OpIs, ShowBusy)},
				{ID: "r7", Match: tt.match, Conditions: tt.conds},
			}}
			err := s.Validate()
			if tt.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tt.wantErr)
			assert.Contains(t, err.Error(), "rule r7")
		})
	}

	t.Run("disabled rule is validated", func(t *testing.T) {
		s := Set{Rules: []Rule{{ID: "off", Enabled: false, Match: MatchAll, Conditions: cond("color", OpIs, "red")}}}
		require.ErrorIs(t, s.Validate(), errField)
	})

	t.Run("empty set", func(t *testing.T) {
		require.NoError(t, Set{}.Validate())
	})
}

func TestSet_Fingerprint(t *testing.T) {
	free := Rule{ID: "r1", Name: "free", Enabled: true, Match: MatchAll,
		Conditions: []Condition{{Field: FieldShow, Op: OpIs, Value: ShowFree}}}
	long := Rule{ID: "r2", Name: "long", Enabled: true, Match: MatchAny,
		Conditions: []Condition{{Field: FieldLength, Op: OpAtLeast, Value: "60"}}}
	off := Rule{ID: "r3", Name: "off", Enabled: false, Match: MatchAll,
		Conditions: []Condition{{Field: FieldTitle, Op: OpContains, Value: "x"}}}
	hides := []Hide{{UID: "u1"}, {UID: "u2", Key: "2026-12-18"}}
	base := Set{Rules: []Rule{free, long}, Hides: hides}.Fingerprint()
	require.NotEmpty(t, base)

	t.Run("empty is blank", func(t *testing.T) {
		assert.Empty(t, Set{}.Fingerprint())
		assert.Empty(t, Set{Rules: []Rule{off}}.Fingerprint(), "only disabled rules")
	})

	t.Run("order does not matter", func(t *testing.T) {
		s := Set{Rules: []Rule{long, free}, Hides: []Hide{hides[1], hides[0]}}
		assert.Equal(t, base, s.Fingerprint())
	})

	t.Run("rename and ID do not matter", func(t *testing.T) {
		renamed := free
		renamed.Name, renamed.ID = "free time", "r9"
		assert.Equal(t, base, Set{Rules: []Rule{renamed, long}, Hides: hides}.Fingerprint())
	})

	t.Run("disabled rule does not matter", func(t *testing.T) {
		assert.Equal(t, base, Set{Rules: []Rule{free, long, off}, Hides: hides}.Fingerprint())
	})

	t.Run("changes change it", func(t *testing.T) {
		disabled := free
		disabled.Enabled = false
		value := long
		value.Conditions = []Condition{{Field: FieldLength, Op: OpAtLeast, Value: "90"}}
		match := long
		match.Match = MatchAll
		for name, s := range map[string]Set{
			"rule disabled":   {Rules: []Rule{disabled, long}, Hides: hides},
			"value changed":   {Rules: []Rule{free, value}, Hides: hides},
			"match changed":   {Rules: []Rule{free, match}, Hides: hides},
			"hide removed":    {Rules: []Rule{free, long}, Hides: hides[:1]},
			"hide key change": {Rules: []Rule{free, long}, Hides: []Hide{hides[0], {UID: "u2", Key: "2026-12-19"}}},
		} {
			assert.NotEqual(t, base, s.Fingerprint(), name)
		}
	})

	t.Run("hide fields are not ambiguous", func(t *testing.T) {
		a := Set{Hides: []Hide{{UID: "a b", Key: ""}}}.Fingerprint()
		b := Set{Hides: []Hide{{UID: "a", Key: "b"}}}.Fingerprint()
		assert.NotEqual(t, a, b)
	})
}
