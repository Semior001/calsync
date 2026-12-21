package rest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"

	"github.com/samber/lo"

	"github.com/Semior001/calsync/internal/filter"
)

// transferVersion is the version of the filters file this build writes
// and reads.
const transferVersion = 1

// maxImportBytes caps the import request body, the multipart envelope
// included. The route applies it before requireUser, whose CSRF fallback
// parses the form.
const maxImportBytes = 1 << 20

// transferFile is the filters file of one mapping: its rules and event
// details, without IDs, hides or anything of the feed or calendar.
type transferFile struct {
	Version int              `json:"version"`
	Rules   []transferRule   `json:"rules"`
	Details []transferDetail `json:"details"`
}

// transferRule is a rule in the filters file.
type transferRule struct {
	Name       string             `json:"name"`
	Enabled    bool               `json:"enabled"`
	Match      filter.Match       `json:"match"`
	Conditions []filter.Condition `json:"conditions"`
}

// transferDetail is an event detail in the filters file.
type transferDetail struct {
	UID         string `json:"uid"`
	Key         string `json:"key"`
	Summary     string `json:"summary"`
	Location    string `json:"location"`
	Description string `json:"description"`
}

// newTransferFile builds the filters file of rules and details.
func newTransferFile(rules []filter.Rule, details []filter.Detail) transferFile {
	return transferFile{
		Version: transferVersion,
		Rules: lo.Map(rules, func(r filter.Rule, _ int) transferRule {
			return transferRule{Name: r.Name, Enabled: r.Enabled, Match: r.Match, Conditions: r.Conditions}
		}),
		Details: lo.Map(details, func(d filter.Detail, _ int) transferDetail {
			return transferDetail{UID: d.UID, Key: d.Key, Summary: d.Summary, Location: d.Location,
				Description: d.Description}
		}),
	}
}

// exportFilters downloads the rules and event details of a mapping as
// the filters file.
func (s *Server) exportFilters(w http.ResponseWriter, r *http.Request, sess session) {
	ctx := r.Context()
	m, ok := s.ownMapping(w, r, sess)
	if !ok {
		return
	}
	rules, err := s.Store.Rules(ctx, m.ID)
	if err != nil {
		s.internalError(w, r, "load rules", err)
		return
	}
	details, err := s.Store.Details(ctx, m.ID)
	if err != nil {
		s.internalError(w, r, "load details", err)
		return
	}

	name := "calsync-filters.json"
	if host := feedHost(m); host != "" {
		name = "calsync-filters-" + host + ".json"
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(newTransferFile(rules, details)); err != nil {
		// the status is sent, only the log is left
		slog.WarnContext(ctx, "write filters file", "mapping", m.ID, "error", err)
	}
}

// importFilters adds the rules of an uploaded filters file to the mapping
// and stores its details over the ones of the same UID and key, then
// triggers a sync and sends the browser to the filters page with the
// number of details left out. A file with one bad entry stores nothing
// and renders why. The route caps the body before requireUser.
func (s *Server) importFilters(w http.ResponseWriter, r *http.Request, sess session) {
	m, ok := s.ownMapping(w, r, sess)
	if !ok {
		return
	}
	imp, msg := s.readImport(r, m.ID)
	if msg != "" {
		s.render(w, r, http.StatusOK, "import-error", msg)
		return
	}
	if err := s.Store.Import(r.Context(), m.ID, imp.rules, imp.details); err != nil {
		s.internalError(w, r, "import filters", err)
		return
	}
	s.toFilters(w, m, imp.skipped)
}

// imported is a checked filters file: the rules and details to store and
// the number of details left out, since their events are not in the feed.
type imported struct {
	rules   []filter.Rule
	details []filter.Detail
	skipped int
}

// readImport reads and checks the uploaded filters file of mapping id.
// A file that cannot be imported comes with the message to show.
func (s *Server) readImport(r *http.Request, id string) (imp imported, msg string) {
	f, _, err := r.FormFile("file")
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return imported{}, "The file is too large: at most 1 MiB."
	case errors.Is(err, http.ErrMissingFile):
		return imported{}, "Choose a file to import."
	case err != nil:
		return imported{}, "Could not read the upload."
	}
	defer func() { _ = f.Close() }()

	const notFile = "The file is not a calsync filters file: "
	var tf transferFile
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	var typeErr *json.UnmarshalTypeError
	err = dec.Decode(&tf)
	switch {
	case errors.As(err, &typeErr):
		// the error text names Go types
		return imported{}, notFile + "wrong type of " + typeErr.Field + "."
	case err != nil:
		return imported{}, notFile + err.Error()
	}
	if _, err = dec.Token(); !errors.Is(err, io.EOF) {
		return imported{}, notFile + "text after the end."
	}
	if tf.Version != transferVersion {
		return imported{}, fmt.Sprintf("The file has version %d, calsync reads version %d.", tf.Version, transferVersion)
	}

	if imp.rules, msg = importRules(tf.Rules); msg != "" {
		return imported{}, msg
	}
	if imp.details, imp.skipped, msg = s.importDetails(r.Context(), id, tf.Details); msg != "" {
		return imported{}, msg
	}
	return imp, ""
}

// importRules checks the rules of a filters file. A rule that cannot be
// imported comes with the message to show.
func importRules(trs []transferRule) (rules []filter.Rule, msg string) {
	rules = make([]filter.Rule, 0, len(trs))
	for i, tr := range trs {
		rl, msg := checkRule(filter.Rule{Name: tr.Name, Enabled: tr.Enabled, Match: tr.Match,
			Conditions: tr.Conditions})
		switch {
		case rl.Name == "":
			return nil, fmt.Sprintf("Rule %d: %s", i+1, msgNoName)
		case msg != "":
			return nil, fmt.Sprintf("Rule %d %q: %s", i+1, rl.Name, msg)
		}
		rules = append(rules, rl)
	}
	return rules, ""
}

// importDetails checks the details of a filters file against the feed of
// mapping id and leaves out those whose events are not in it. A detail
// that cannot be imported comes with the message to show.
func (s *Server) importDetails(ctx context.Context, id string, tds []transferDetail) (
	details []filter.Detail, skipped int, msg string,
) {
	details = make([]filter.Detail, 0, len(tds))
	for i, td := range tds {
		d := normalDetail(filter.Detail{UID: td.UID, Key: td.Key, Summary: td.Summary, Location: td.Location,
			Description: td.Description})
		switch err := d.Validate(); {
		case d.UID == "":
			return nil, 0, fmt.Sprintf("Detail %d has no event UID.", i+1)
		case d.Empty():
			// the details form deletes an empty detail; a file cannot
			return nil, 0, fmt.Sprintf("Detail %d has no title, location or description.", i+1)
		case err != nil:
			return nil, 0, fmt.Sprintf("Detail %d: %s", i+1, msgCheck(err))
		}
		// an orphan could not be opened or deleted in the UI; the feed is
		// cached after the first load, and the first failure stops the import
		_, ok, err := s.Syncer.FeedEvent(ctx, id, d.UID, d.Key)
		switch {
		case err != nil:
			slog.WarnContext(ctx, "check imported details", "mapping", id, "error", err)
			return nil, 0, "Details are checked against the feed. " + feedError(err)
		case !ok:
			skipped++
			continue
		}
		details = append(details, d)
	}
	return details, skipped, ""
}
