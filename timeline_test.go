//go:build integration

package mnemo_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/DrewGGM/mnemo"
	"github.com/DrewGGM/mnemo/internal/httpapi"
	"github.com/DrewGGM/mnemo/internal/store"
)

var (
	march   = time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	august  = time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
	mayDay  = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	newYear = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	april   = time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
)

const (
	bogota   = "The user lives in Bogota"
	medellin = "The user lives in Medellin"
)

// datedFact is one item of a recorded extraction answer about subject,
// valid from from until to ("" is open).
func datedFact(subject, predicate, statement, from, to string) map[string]any {
	return map[string]any{
		"subject": subject, "predicate": predicate, "object": "x", "object_is_entity": false,
		"statement": statement, "valid_from": from, "valid_to": to, "confidence": 0.9, "source_seq": []int{1},
	}
}

// movedToMedellin stores the scenario of US-3 in the PRD: "lives in Bogotá"
// from 2026-03-10, then on 2026-08-02 "I moved to Medellín", which the
// scripted model supersedes, and then three facts about other entities in a
// third session: Laura at Initech from 2026-04-01 and, stored after it, at
// Acme until then, and Pedro in Cali from 2026-02-01.
func movedToMedellin(t *testing.T) (extracting, string) {
	t.Helper()
	chat := &scriptedChat{answers: []string{
		recordedAnswer(t, datedFact("user", "lives_in", bogota, "2026-03-10", "")),
		recordedAnswer(t, datedFact("user", "lives_in", medellin, "2026-08-02", "")),
		`{"verdicts":[{"candidate":0,"verdict":"supersede","targets":["F1"]}]}`,
		recordedAnswer(t,
			datedFact("Laura", "works_at", "Laura works at Initech", "2026-04-01", ""),
			datedFact("Laura", "works_at", "Laura works at Acme", "2026-01-01", "2026-04-01"),
			datedFact("Pedro", "lives_in", "Pedro lives in Cali", "2026-02-01", "")),
	}}
	mem := openMemoryWithChat(t, chat)
	subject := newSubject(t)
	s := mem.Scope(devTenant, subject)
	for i, said := range []struct {
		at   time.Time
		text string
	}{{march, "I live in Bogota"}, {august, "I moved; I live in Medellin"}, {august, "Laura and Pedro"}} {
		_, err := s.Remember(t.Context(), []mnemo.Message{{Role: "user", Content: said.text, OccurredAt: said.at}},
			mnemo.WithSession(fmt.Sprintf("s-%d", i+1)), mnemo.WaitForExtraction(time.Minute))
		if err != nil {
			t.Fatalf("Remember %q: %v", said.text, err)
		}
	}
	if chat.calls() != 4 {
		t.Fatalf("%d model calls, want 4: three extractions and one verdict", chat.calls())
	}
	return mem, subject
}

func statements(facts []mnemo.Fact) []string {
	out := make([]string, len(facts))
	for i, f := range facts {
		out[i] = f.Statement
	}
	return out
}

func TestFR8_AsOfReturnsFactValidThen(t *testing.T) {
	mem, subject := movedToMedellin(t)
	s := mem.Scope(devTenant, subject)
	recallLives := func(opts ...mnemo.RecallOption) []string {
		res, err := s.Recall(t.Context(), "where does the user live", append(opts, mnemo.Sources(mnemo.SourceFactsVector))...)
		if err != nil {
			t.Fatalf("Recall: %v", err)
		}
		return statements(res.Facts)
	}
	if got := recallLives(mnemo.AsOf(mayDay)); len(got) == 0 || got[0] != bogota || slices.Contains(got, medellin) || slices.Contains(got, "Laura works at Acme") {
		t.Errorf("as of %v = %q, want %q first, and neither %q nor Acme, which ended before", mayDay, got, bogota, medellin)
	}
	if got := recallLives(); len(got) == 0 || got[0] != medellin || slices.Contains(got, bogota) {
		t.Errorf("without as_of = %q, want %q first and no %q", got, medellin, bogota)
	}
	if got := recallLives(mnemo.IncludeHistory()); !slices.Contains(got, bogota) || !slices.Contains(got, medellin) {
		t.Errorf("with history = %q, want both cities", got)
	}
	if got := recallLives(mnemo.AsOf(mayDay), mnemo.IncludeHistory()); !slices.Contains(got, "Laura works at Acme") || slices.Contains(got, medellin) {
		t.Errorf("as of %v with history = %q, want Acme, which ended before, and not %q, which starts after", mayDay, got, medellin)
	}
	if got := recallLives(mnemo.AsOf(mayDay), mnemo.IncludeHistory()); !slices.Contains(got, "Pedro lives in Cali") {
		t.Fatalf("as of %v with history = %q, want Pedro before archiving him", mayDay, got)
	}
	archived := `WITH a AS (UPDATE facts SET status = 'archived' WHERE subject_id = $1 AND statement = 'Pedro lives in Cali' RETURNING 1)
		SELECT count(*) FROM a`
	if n := countAsAdmin(t, mem.adminURL, archived, subject); n != 1 {
		t.Fatalf("archived %d facts, want 1", n)
	}
	if got := recallLives(mnemo.AsOf(mayDay), mnemo.IncludeHistory()); slices.Contains(got, "Pedro lives in Cali") {
		t.Errorf("as of %v with history = %q, want no archived fact", mayDay, got)
	}

	body := `{"subject":"` + subject + `","query":"where does the user live","sources":["facts.vector"],"as_of":"2026-05-01T00:00:00Z"}`
	if got := postRecall(t, mem, body); len(got.Facts) == 0 || got.Facts[0].Statement != bogota || got.Facts[0].Status != "superseded" {
		t.Errorf("POST /v1/recall with as_of = %+v, want %q, superseded, first", got.Facts, bogota)
	}
	history := `{"subject":"` + subject + `","query":"where does the user live","sources":["facts.vector"],"include_history":true}`
	got := postRecall(t, mem, history)
	if !slices.ContainsFunc(got.Facts, func(f recalledFact) bool { return f.Statement == bogota }) {
		t.Errorf("POST /v1/recall with include_history = %+v, want %q", got.Facts, bogota)
	}
	rec := httptest.NewRecorder()
	noZone := `{"subject":"` + subject + `","query":"where","as_of":"2026-05-01T00:00:00"}`
	httpapi.NewServer(httpapi.Deps{Memory: mem.Memory}).ServeHTTP(rec, jsonRequest(t, mem.adminURL, "/v1/recall", noZone))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("as_of without a time zone: status %d, want 422", rec.Code)
	}
}

// get sends a GET to path with a read key of devTenant, bound to subject
// unless it is "".
func get(t *testing.T, mem extracting, path, subject string) *httptest.ResponseRecorder {
	t.Helper()
	var bound *string
	if subject != "" {
		bound = &subject
	}
	key, err := store.CreateKey(t.Context(), mem.adminURL, devTenant, []string{"read"}, bound)
	if err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1:8080"+path, nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	httpapi.NewServer(httpapi.Deps{Memory: mem.Memory}).ServeHTTP(rec, req)
	return rec
}

type factJSON struct {
	ID        string     `json:"id"`
	Statement string     `json:"statement"`
	Status    string     `json:"status"`
	ValidFrom *time.Time `json:"valid_from"`
	ValidTo   *time.Time `json:"valid_to"`
	Sources   []any      `json:"sources"`
	Chain     []factJSON `json:"chain"`
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: %s", rec.Code, rec.Body)
	}
	if err := json.NewDecoder(rec.Body).Decode(&v); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return v
}

func TestTimeline_ChainOrderedByValidityWithHistory(t *testing.T) {
	mem, subject := movedToMedellin(t)
	s := mem.Scope(devTenant, subject)
	tl, err := s.Timeline(t.Context(), "User")
	if err != nil {
		t.Fatalf("Timeline: %v", err)
	}
	if len(tl) != 2 {
		t.Fatalf("timeline = %q, want Bogotá and Medellín", statements(tl))
	}
	old, now := tl[0], tl[1]
	if old.Statement != bogota || old.Status != "superseded" || !old.ValidFrom.Equal(march) || old.ValidTo == nil || !old.ValidTo.Equal(august) {
		t.Errorf("first = %s, want Bogotá, superseded, valid %v → %v", describe(old), march, august)
	}
	if now.Statement != medellin || now.Status != "active" || !now.ValidFrom.Equal(august) || now.ValidTo != nil {
		t.Errorf("second = %s, want Medellín, active, valid from %v with no end", describe(now), august)
	}
	if len(old.Sources) != 1 || old.Sources[0].SessionID != "s-1" {
		t.Errorf("Bogotá sources = %+v, want the message of s-1", old.Sources)
	}
	// Initech was stored first, and a day earlier here, so that the order
	// can come only from validity.
	earlier := `WITH e AS (UPDATE facts SET recorded_at = recorded_at - interval '1 day'
		WHERE subject_id = $1 AND statement = 'Laura works at Initech' RETURNING 1) SELECT count(*) FROM e`
	if n := countAsAdmin(t, mem.adminURL, earlier, subject); n != 1 {
		t.Fatalf("moved %d facts a day earlier, want 1", n)
	}
	if laura, err := s.Timeline(t.Context(), "Laura"); err != nil || !slices.Equal(statements(laura), []string{"Laura works at Acme", "Laura works at Initech"}) {
		t.Errorf("Timeline(Laura) = %q, %v; want Acme, then Initech", statements(laura), err)
	}
	if none, err := s.Timeline(t.Context(), "Nobody at all"); err != nil || len(none) != 0 {
		t.Errorf("Timeline of an unknown entity = %q, %v; want none and no error", statements(none), err)
	}
	if _, err := s.Timeline(t.Context(), ""); err == nil {
		t.Error("Timeline of an empty entity: no error")
	}

	got := decode[struct {
		Entity string     `json:"entity"`
		Facts  []factJSON `json:"facts"`
	}](t, get(t, mem, "/v1/subjects/"+subject+"/timeline?entity=user", subject))
	if got.Entity != "user" || len(got.Facts) != 2 || got.Facts[0].Statement != bogota || got.Facts[1].Statement != medellin {
		t.Errorf("GET timeline = %+v, want Bogotá then Medellín", got)
	}
	if rec := get(t, mem, "/v1/subjects/"+subject+"/timeline", subject); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("GET timeline without entity: status %d, want 422", rec.Code)
	}
	if rec := get(t, mem, "/v1/subjects/"+subject+"/timeline?entity=user", "other"); rec.Code != http.StatusForbidden {
		t.Errorf("GET timeline with a key bound to another subject: status %d, want 403", rec.Code)
	}

	byID := decode[factJSON](t, get(t, mem, "/v1/facts/"+got.Facts[1].ID, subject))
	if byID.Statement != medellin || len(byID.Chain) != 1 || byID.Chain[0].Statement != bogota {
		t.Errorf("GET /v1/facts/{Medellín} = %+v, want its chain to be Bogotá", byID)
	}
}

// listAll pages through Facts with f and returns the statements of every
// page, checking that only the last page has no cursor.
func listAll(t *testing.T, s *mnemo.Scope, f mnemo.FactFilter) [][]string {
	t.Helper()
	var pages [][]string
	for {
		page, err := s.Facts(t.Context(), f)
		if err != nil {
			t.Fatalf("Facts(%+v): %v", f, err)
		}
		pages = append(pages, statements(page.Facts))
		if page.NextCursor == "" {
			return pages
		}
		if len(pages) > 10 {
			t.Fatalf("more than 10 pages: %q", pages)
		}
		f.Cursor = page.NextCursor
	}
}

func flat(pages [][]string) []string {
	out := slices.Concat(pages...)
	slices.Sort(out)
	return out
}

func TestFactsPage_CursorAndFilters(t *testing.T) {
	mem, subject := movedToMedellin(t)
	s := mem.Scope(devTenant, subject)
	all := []string{"Laura works at Acme", "Laura works at Initech", "Pedro lives in Cali", bogota, medellin}
	slices.Sort(all)

	pages := listAll(t, s, mnemo.FactFilter{Limit: 2})
	if len(pages) != 3 || len(pages[0]) != 2 || len(pages[1]) != 2 || len(pages[2]) != 1 || !slices.Equal(flat(pages), all) {
		t.Errorf("pages of 2 = %q, want 2, 2 and 1 covering %q", pages, all)
	}
	if pages := listAll(t, s, mnemo.FactFilter{Limit: 5}); len(pages) != 1 || len(pages[0]) != 5 {
		t.Errorf("a page as large as the facts = %q, want one page without cursor", pages)
	}
	for _, c := range []struct {
		name string
		f    mnemo.FactFilter
		want []string
	}{
		{"status", mnemo.FactFilter{Status: "superseded"}, []string{bogota}},
		{"entity", mnemo.FactFilter{Entity: "laura"}, []string{"Laura works at Acme", "Laura works at Initech"}},
		{"unknown entity", mnemo.FactFilter{Entity: "Nobody at all"}, nil},
		{"as_of in pages of 1", mnemo.FactFilter{AsOf: &mayDay, Limit: 1}, []string{"Laura works at Initech", "Pedro lives in Cali", bogota}},
		{"as_of in pages of 2", mnemo.FactFilter{AsOf: &mayDay, Limit: 2}, []string{"Laura works at Initech", "Pedro lives in Cali", bogota}},
		{"as_of and entity", mnemo.FactFilter{AsOf: &newYear, Entity: "Laura"}, []string{"Laura works at Acme"}},
		{"as_of at a boundary", mnemo.FactFilter{AsOf: &april, Entity: "Laura"}, []string{"Laura works at Initech"}},
	} {
		pages := listAll(t, s, c.f)
		if got := flat(pages); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
		if c.f.Limit == 1 && len(pages) != len(c.want) {
			t.Errorf("%s: %d pages, want one per fact and no empty last page", c.name, len(pages))
		}
	}
	for _, f := range []mnemo.FactFilter{{Limit: 201}, {Limit: -1}, {Status: "gone"}, {Cursor: "zz"}, {Cursor: "abcd"}} {
		if _, err := s.Facts(t.Context(), f); err == nil {
			t.Errorf("Facts(%+v): no error", f)
		}
	}
	if pages := listAll(t, s, mnemo.FactFilter{Limit: 200}); len(pages) != 1 || len(pages[0]) != 5 {
		t.Errorf("limit 200 = %q, want the five facts", pages)
	}

	page := decode[struct {
		Facts      []factJSON `json:"facts"`
		NextCursor *string    `json:"next_cursor"`
	}](t, get(t, mem, "/v1/subjects/"+subject+"/facts?limit=2&status=active", subject))
	if len(page.Facts) != 2 || page.NextCursor == nil {
		t.Fatalf("GET facts?limit=2&status=active = %+v, want two facts and a cursor", page)
	}
	last := decode[struct {
		Facts      []factJSON `json:"facts"`
		NextCursor *string    `json:"next_cursor"`
	}](t, get(t, mem, "/v1/subjects/"+subject+"/facts?limit=2&status=active&cursor="+*page.NextCursor, subject))
	if len(last.Facts) != 2 || last.NextCursor != nil {
		t.Errorf("second page = %+v, want the other two active facts and a null cursor", last)
	}
	asOf := decode[struct {
		Facts []factJSON `json:"facts"`
	}](t, get(t, mem, "/v1/subjects/"+subject+"/facts?as_of="+url.QueryEscape("2026-05-01T02:00:00+02:00"), subject))
	if len(asOf.Facts) != 3 {
		t.Errorf("GET facts?as_of = %+v, want the three facts valid on 2026-05-01", asOf.Facts)
	}
	for _, q := range []string{"limit=0", "limit=201", "limit=x", "status=gone", "cursor=zz", "as_of=2026-05-01T00:00:00"} {
		if rec := get(t, mem, "/v1/subjects/"+subject+"/facts?"+q, subject); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("GET facts?%s: status %d, want 422", q, rec.Code)
		}
	}
}
