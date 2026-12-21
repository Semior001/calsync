package rest

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/samber/lo"

	"github.com/Semior001/calsync/internal/filter"
	"github.com/Semior001/calsync/internal/ics"
	"github.com/Semior001/calsync/internal/store"
)

// ruleSummary tells what the rule matches in plain words, like "Title
// contains "standup" and length is at least 1 h".
func ruleSummary(r filter.Rule) string {
	if len(r.Conditions) == 0 {
		return "No conditions"
	}
	s := conditionsText(r)
	return strings.ToUpper(s[:1]) + s[1:]
}

// conditionsText joins the conditions of r in words by its match.
func conditionsText(r filter.Rule) string {
	sep := " and "
	if r.Match == filter.MatchAny {
		sep = " or "
	}
	return strings.Join(lo.Map(r.Conditions, func(c filter.Condition, _ int) string { return conditionText(c) }), sep)
}

// conditionText is one condition in words; an invalid one is shown raw.
func conditionText(c filter.Condition) string {
	raw := fmt.Sprintf("%s %s %q", c.Field, c.Op, c.Value)
	switch c.Field {
	case filter.FieldTitle:
		switch c.Op {
		case filter.OpContains:
			return fmt.Sprintf("title contains %q", c.Value)
		case filter.OpNotContains:
			return fmt.Sprintf("title does not contain %q", c.Value)
		}
	case filter.FieldShow:
		if c.Value == filter.ShowFree || c.Value == filter.ShowBusy {
			return "shown as " + c.Value
		}
	case filter.FieldKind:
		switch c.Value {
		case filter.KindTimed:
			return "kind is timed"
		case filter.KindAllDay:
			return "kind is all-day"
		}
	case filter.FieldLength:
		mins, err := strconv.Atoi(c.Value)
		if err != nil {
			return raw
		}
		switch c.Op {
		case filter.OpAtLeast:
			return "length is at least " + duration(mins)
		case filter.OpAtMost:
			return "length is at most " + duration(mins)
		}
	case filter.FieldRepeats:
		switch c.Value {
		case filter.RepeatsYes:
			return "repeats"
		case filter.RepeatsNo:
			return "does not repeat"
		}
	}
	return raw
}

// duration renders minutes in the largest unit that divides them.
func duration(mins int) string {
	if mins == ics.MinutesADay {
		return "1 day"
	}
	n, u := splitLength(mins)
	return fmt.Sprintf("%d %s", n, u.short)
}

// lengthUnit is a unit of a length amount in the rule builder.
type lengthUnit struct {
	value, label string // form value and label of the unit select
	short        string // label in a rule summary
	minutes      int
}

// lengthUnits in the order of the unit select, the smallest first.
var lengthUnits = []lengthUnit{
	{value: "min", label: "minutes", short: "min", minutes: 1},
	{value: "h", label: "hours", short: "h", minutes: 60},
	{value: "d", label: "days", short: "days", minutes: ics.MinutesADay},
}

// splitLength returns mins as an amount of the largest unit that divides
// it; zero is in minutes.
func splitLength(mins int) (int, lengthUnit) {
	for _, u := range slices.Backward(lengthUnits) {
		if mins != 0 && mins%u.minutes == 0 {
			return mins / u.minutes, u
		}
	}
	return mins, lengthUnits[0]
}

// form names of the parts of a condition row, as rule.html names them
const (
	condPrefix = "cond-"
	condField  = "field"
	condOp     = "op"
	condValue  = "value"
	condUnit   = "unit"
)

// condName is the form name of a part of condition i: "cond-0-field".
func condName(i int, part string) string { return condPrefix + strconv.Itoa(i) + "-" + part }

// maxMinutes caps a length condition at 10 years, far below an int
// overflow of an amount times its unit.
const maxMinutes = 10 * 366 * ics.MinutesADay

// messages of a rule that cannot be saved, shared by the form and import
const (
	msgNoName     = "Enter a name for the rule."
	msgLongLength = "Enter a length of at most 10 years."
)

// defaultLength is the value a new length condition starts with: an hour.
const defaultLength = "60"

const previewDays = 7 // days from today the rule preview covers

// rulePage is the data of the rule builder.
type rulePage struct {
	ID, Host     string // of the mapping
	RuleID, Name string // RuleID is empty for a new rule
	Match        filter.Match
	Conditions   []condRow
	Add          addButton
	Sentence     string
}

// condRow is one condition row of the rule builder.
type condRow struct {
	ID     string // of the mapping
	I      int    // index in the form names, "cond-I-field"
	Field  filter.Field
	Fields []option
	Ops    []option
	Values []option // the value choices of show, kind and repeats
	Units  []option // the length units
	Value  string   // title text or length amount
	Add    *addButton
}

// addButton is the Add condition button; it asks for the row of index
// Next. A row added by it carries the next button out of band.
type addButton struct {
	ID   string
	Next int
	OOB  bool
}

type option struct {
	Value, Label string
	Selected     bool
}

// rulePreview is the preview fragment of the rule builder.
type rulePreview struct {
	ID, Week     string // Week is the first day of the preview, YYYY-MM-DD
	Sentence     string
	Message      string // why the rule cannot be previewed yet
	Error        string // why the feed could not be loaded
	Items        []previewItem
	Count, Total int
	More         int // matches not listed
}

type previewItem struct{ Title, When, Meta string }

// newRule renders the builder of a new rule with one empty title condition.
func (s *Server) newRule(w http.ResponseWriter, r *http.Request, sess session) {
	m, ok := s.ownMapping(w, r, sess)
	if !ok {
		return
	}
	s.renderRule(w, r, sess, newRulePage(m, filter.Rule{Match: filter.MatchAll,
		Conditions: []filter.Condition{defaultCondition(filter.FieldTitle)}}))
}

// editRule renders the builder of a stored rule.
func (s *Server) editRule(w http.ResponseWriter, r *http.Request, sess session) {
	m, ok := s.ownMapping(w, r, sess)
	if !ok {
		return
	}
	rl, ok := s.ownRule(w, r, m)
	if !ok {
		return
	}
	s.renderRule(w, r, sess, newRulePage(m, rl))
}

// newRulePage is the builder of rule rl of mapping m.
func newRulePage(m store.Mapping, rl filter.Rule) rulePage {
	rp := rulePage{ID: m.ID, Host: feedHost(m), RuleID: rl.ID, Name: rl.Name, Match: rl.Match,
		Add: addButton{ID: m.ID, Next: len(rl.Conditions)}, Sentence: ruleSentence(rl)}
	rp.Conditions = lo.Map(rl.Conditions, func(c filter.Condition, i int) condRow { return newCondRow(m.ID, i, c) })
	return rp
}

func (s *Server) renderRule(w http.ResponseWriter, r *http.Request, sess session, rp rulePage) {
	s.render(w, r, http.StatusOK, "layout", page{
		User: sess.Email, CSRF: s.csrfToken(sess), Version: s.Version, Rule: &rp,
	})
}

// ownRule loads the rule of the path's rule ID within mapping m; a rule
// of another mapping is answered with 404.
func (s *Server) ownRule(w http.ResponseWriter, r *http.Request, m store.Mapping) (filter.Rule, bool) {
	rl, err := s.Store.Rule(r.Context(), m.ID, r.PathValue("rid"))
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return filter.Rule{}, false
	}
	if err != nil {
		s.internalError(w, r, "load rule", err)
		return filter.Rule{}, false
	}
	return rl, true
}

// conditionRow renders the condition row of index i with the defaults of
// the chosen field. Asked by the Add condition button, it also renders
// the next button out of band.
func (s *Server) conditionRow(w http.ResponseWriter, r *http.Request, sess session) {
	m, ok := s.ownMapping(w, r, sess)
	if !ok {
		return
	}
	q := r.URL.Query()
	i, err := strconv.Atoi(q.Get("i"))
	if err != nil || i < 0 {
		http.Error(w, "bad condition index", http.StatusBadRequest)
		return
	}
	// the field select sends its own value under its form name
	field := q.Get("field")
	if field == "" {
		field = q.Get(condName(i, condField))
	}
	row := newCondRow(m.ID, i, defaultCondition(filter.Field(field)))
	if q.Has("add") {
		row.Add = &addButton{ID: m.ID, Next: i + 1, OOB: true}
	}
	// the preview listens for it; after the settle, so the preview posts
	// the new row and not the one it replaces
	w.Header().Set("HX-Trigger-After-Settle", "rule-changed")
	s.render(w, r, http.StatusOK, "rule-condition", row)
}

// previewRule renders what the rule of the form hides from today on.
func (s *Server) previewRule(w http.ResponseWriter, r *http.Request, sess session) {
	ctx := r.Context()
	m, ok := s.ownMapping(w, r, sess)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	rl, msg := parseRule(r.PostForm)
	now := time.Now().UTC()
	from := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	p := rulePreview{ID: m.ID, Week: from.Format(time.DateOnly), Sentence: ruleSentence(rl), Message: msg}
	if msg != "" {
		s.render(w, r, http.StatusOK, "rule-preview", p)
		return
	}

	pv, err := s.Syncer.Preview(ctx, m.ID, rl, from, from.AddDate(0, 0, previewDays))
	if err != nil {
		slog.WarnContext(ctx, "preview rule", "mapping", m.ID, "error", err)
		p.Error = feedError(err)
		s.render(w, r, http.StatusOK, "rule-preview", p)
		return
	}
	const listed = 5
	p.Count, p.Total, p.More = len(pv.Matches), pv.Total, max(len(pv.Matches)-listed, 0)
	p.Items = lo.Map(pv.Matches[:min(len(pv.Matches), listed)], func(in ics.Instance, _ int) previewItem {
		return newPreviewItem(in)
	})
	s.render(w, r, http.StatusOK, "rule-preview", p)
}

// createRule stores the rule of the form, enabled.
func (s *Server) createRule(w http.ResponseWriter, r *http.Request, sess session) {
	m, ok := s.ownMapping(w, r, sess)
	if !ok {
		return
	}
	s.saveRule(w, r, m, filter.Rule{MappingID: m.ID, Enabled: true})
}

// updateRule replaces the name, match and conditions of a stored rule.
func (s *Server) updateRule(w http.ResponseWriter, r *http.Request, sess session) {
	m, ok := s.ownMapping(w, r, sess)
	if !ok {
		return
	}
	rl, ok := s.ownRule(w, r, m)
	if !ok {
		return
	}
	s.saveRule(w, r, m, rl)
}

// saveRule stores the form over base, triggers a sync and sends the
// browser to the filters page. An invalid form renders its message.
func (s *Server) saveRule(w http.ResponseWriter, r *http.Request, m store.Mapping, base filter.Rule) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	rl, msg := parseRule(r.PostForm)
	if rl.Name == "" {
		msg = msgNoName
	}
	if msg != "" {
		s.render(w, r, http.StatusOK, "rule-error", msg)
		return
	}

	base.Name, base.Match, base.Conditions = rl.Name, rl.Match, rl.Conditions
	_, err := s.Store.SaveRule(r.Context(), base)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r) // deleted since the form was loaded
		return
	}
	if err != nil {
		s.internalError(w, r, "save rule", err)
		return
	}
	s.toFilters(w, m, 0)
}

// deleteRule deletes a rule of the mapping and sends the browser to the
// filters page.
func (s *Server) deleteRule(w http.ResponseWriter, r *http.Request, sess session) {
	m, ok := s.ownMapping(w, r, sess)
	if !ok {
		return
	}
	err := s.Store.DeleteRule(r.Context(), m.ID, r.PathValue("rid"))
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.internalError(w, r, "delete rule", err)
		return
	}
	s.toFilters(w, m, 0)
}

// ruleEnabled turns a rule on or off by the "enabled" checkbox of the
// filters page, which swaps nothing. It writes only the flag, so an edit
// in another tab is kept.
func (s *Server) ruleEnabled(w http.ResponseWriter, r *http.Request, sess session) {
	m, ok := s.ownMapping(w, r, sess)
	if !ok {
		return
	}
	err := s.Store.SetRuleEnabled(r.Context(), m.ID, r.PathValue("rid"), r.PostFormValue("enabled") == "true")
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r) // deleted, or a rule of another mapping
		return
	}
	if err != nil {
		s.internalError(w, r, "set rule enabled", err)
		return
	}
	s.Syncer.Trigger(m.ID) // a full queue leaves the change to the next tick
	w.WriteHeader(http.StatusNoContent)
}

// toFilters triggers a sync of m and has htmx load its filters page,
// which tells when the sync queue was full and how many imported details
// were left out.
func (s *Server) toFilters(w http.ResponseWriter, m store.Mapping, skipped int) {
	target := "/mappings/" + m.ID + "/filters"
	q := url.Values{}
	if skipped > 0 {
		q.Set("skipped", strconv.Itoa(skipped))
	}
	if !s.Syncer.Trigger(m.ID) {
		q.Set("busy", "1")
	}
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	w.Header().Set("HX-Redirect", target)
	w.WriteHeader(http.StatusOK)
}

// parseRule reads the name, match and conditions of the rule builder
// form, in the order of their indexes. A rule that cannot be saved comes
// with the message to show.
func parseRule(form url.Values) (rl filter.Rule, msg string) {
	rl = filter.Rule{Name: strings.TrimSpace(form.Get("name")), Match: filter.Match(form.Get("match"))}
	var idx []int
	for k := range form {
		n, pre := strings.CutPrefix(k, condPrefix)
		n, suf := strings.CutSuffix(n, "-"+condField)
		if !pre || !suf {
			continue
		}
		if i, err := strconv.Atoi(n); err == nil {
			idx = append(idx, i)
		}
	}
	slices.Sort(idx)

	for _, i := range idx {
		get := func(part string) string { return form.Get(condName(i, part)) }
		c := filter.Condition{Field: filter.Field(get(condField)), Op: filter.Op(get(condOp)), Value: get(condValue)}
		if c.Field == filter.FieldLength {
			amount, err := strconv.Atoi(strings.TrimSpace(c.Value))
			unit, ok := lo.Find(lengthUnits, func(u lengthUnit) bool { return u.value == get(condUnit) })
			// before the multiplication, so amount * unit.minutes cannot overflow
			switch {
			case err != nil || amount < 0 || !ok:
				msg = cmp.Or(msg, "Enter the length as a whole number of minutes, hours or days.")
			case amount > maxMinutes/unit.minutes:
				msg = cmp.Or(msg, msgLongLength)
			default:
				c.Value = strconv.Itoa(amount * unit.minutes)
			}
		}
		rl.Conditions = append(rl.Conditions, c)
	}

	if msg != "" {
		return rl, msg
	}
	return checkRule(rl)
}

// checkRule trims the name of the built rule in and returns it with why
// it cannot be saved: an empty title text, a length over maxMinutes or a
// rule that does not validate. The name is not required here, since the
// preview runs without one; savers check it against msgNoName.
func checkRule(in filter.Rule) (rl filter.Rule, msg string) {
	rl = in
	rl.Name = strings.TrimSpace(rl.Name)
	for _, c := range rl.Conditions {
		switch c.Field {
		case filter.FieldTitle:
			if strings.TrimSpace(c.Value) == "" {
				return rl, "Enter the text of the title condition."
			}
		case filter.FieldLength:
			// a value that is not a number is left to Validate
			if mins, err := strconv.Atoi(c.Value); err == nil && mins > maxMinutes {
				return rl, msgLongLength
			}
		}
	}
	switch err := rl.Validate(); {
	case errors.Is(err, filter.ErrNoCondition):
		return rl, "Add a condition."
	case err != nil:
		return rl, "Check the conditions: " + err.Error()
	}
	return rl, ""
}

// defaultCondition is the condition a row starts with when its field is
// chosen; an unknown field starts a title condition.
func defaultCondition(f filter.Field) filter.Condition {
	switch f {
	case filter.FieldShow:
		return filter.Condition{Field: f, Op: filter.OpIs, Value: filter.ShowFree}
	case filter.FieldKind:
		return filter.Condition{Field: f, Op: filter.OpIs, Value: filter.KindTimed}
	case filter.FieldLength:
		return filter.Condition{Field: f, Op: filter.OpAtLeast, Value: defaultLength}
	case filter.FieldRepeats:
		return filter.Condition{Field: f, Op: filter.OpIs, Value: filter.RepeatsYes}
	default:
		return filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains}
	}
}

// newCondRow makes the row of condition c at index i, with a length shown
// in the largest unit that divides it.
func newCondRow(mappingID string, i int, c filter.Condition) condRow {
	// options makes the choices of a select from value, label pairs
	options := func(selected string, pairs ...string) []option {
		opts := make([]option, 0, len(pairs)/2)
		for j := 0; j+1 < len(pairs); j += 2 {
			opts = append(opts, option{Value: pairs[j], Label: pairs[j+1], Selected: pairs[j] == selected})
		}
		return opts
	}
	switch c.Field {
	case filter.FieldShow, filter.FieldKind, filter.FieldLength, filter.FieldRepeats:
	default:
		c.Field = filter.FieldTitle
	}
	row := condRow{ID: mappingID, I: i, Field: c.Field, Value: c.Value,
		Fields: options(string(c.Field), string(filter.FieldTitle), "Title", string(filter.FieldShow), "Shown as",
			string(filter.FieldKind), "Kind", string(filter.FieldLength), "Length", string(filter.FieldRepeats), "Repeats")}
	op := string(c.Op)
	switch c.Field {
	case filter.FieldShow:
		row.Ops = options(op, string(filter.OpIs), "is")
		row.Values = options(c.Value, filter.ShowFree, "Free", filter.ShowBusy, "Busy")
	case filter.FieldKind:
		row.Ops = options(op, string(filter.OpIs), "is")
		row.Values = options(c.Value, filter.KindTimed, "Timed", filter.KindAllDay, "All-day")
	case filter.FieldRepeats:
		row.Ops = options(op, string(filter.OpIs), "is")
		row.Values = options(c.Value, filter.RepeatsYes, "Yes", filter.RepeatsNo, "No")
	case filter.FieldLength:
		row.Ops = options(op, string(filter.OpAtLeast), "is at least", string(filter.OpAtMost), "is at most")
		unit := lengthUnits[0]
		if mins, err := strconv.Atoi(c.Value); err == nil && mins > 0 {
			var n int
			n, unit = splitLength(mins)
			row.Value = strconv.Itoa(n)
		}
		row.Units = lo.Map(lengthUnits, func(u lengthUnit, _ int) option {
			return option{Value: u.value, Label: u.label, Selected: u == unit}
		})
	default:
		row.Ops = options(op, string(filter.OpContains), "contains", string(filter.OpNotContains), "does not contain")
	}
	return row
}

// ruleSentence tells what the rule hides, for the builder.
func ruleSentence(rl filter.Rule) string {
	if len(rl.Conditions) == 0 {
		return "Add a condition to start."
	}
	return "Hide events where " + conditionsText(rl) + "."
}

// newPreviewItem describes an instance: "Mon 21 Dec 09:00" or
// "Thu 24 Dec, all day", with its length and free or busy.
func newPreviewItem(in ics.Instance) previewItem {
	it := previewItem{Title: in.Event.Summary, When: in.Start.Format("Mon 2 Jan 15:04")}
	if in.AllDay {
		it.When = in.Start.Format("Mon 2 Jan") + ", all day"
		if last := in.End.AddDate(0, 0, -1); last.After(in.Start) {
			it.When = in.Start.Format("Mon 2 Jan") + " - " + last.Format("Mon 2 Jan") + ", all day"
		}
	}
	show := filter.ShowBusy
	if in.Event.Transparent {
		show = filter.ShowFree
	}
	it.Meta = duration(in.Minutes()) + ", " + show
	return it
}
