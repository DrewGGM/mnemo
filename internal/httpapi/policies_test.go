//go:build integration

package httpapi_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/DrewGGM/mnemo/internal/store/storetest"
)

func TestPolicies_RoutesQueueOneJobPerDay(t *testing.T) {
	for _, kind := range []string{"consolidate", "forget"} {
		t.Run(kind, func(t *testing.T) { queuesOneJobPerDay(t, kind) })
	}
}

func queuesOneJobPerDay(t *testing.T, kind string) {
	s := newServer(t, nil)
	tenant := s.tenant(t)
	key := s.key(t, tenant, "", "read", "write")
	subject := newSubject(t)
	path := "/v1/subjects/" + subject + "/" + kind
	var ids []string
	for range 2 {
		rec := s.do(t, key, http.MethodPost, path, "")
		wantStatus(t, rec, "POST "+path, http.StatusAccepted, "")
		var ref struct {
			JobID string `json:"job_id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &ref); err != nil || ref.JobID == "" {
			t.Fatalf("decode %s: %v", rec.Body, err)
		}
		ids = append(ids, ref.JobID)
	}
	if ids[0] != ids[1] {
		t.Errorf("two consolidations on one day = %v, want the same job", ids)
	}
	// A worker of the shared database may have claimed it already.
	if j := s.job(t, key, ids[0]); j.Kind != kind {
		t.Errorf("job kind = %s, want %s", j.Kind, kind)
	}
}

func TestPolicies_RoutesNeedTheSubjectsCredential(t *testing.T) {
	s := newServer(t, nil)
	tenant := s.tenant(t)
	bound := s.key(t, tenant, newSubject(t), "read", "write")
	reader := s.key(t, tenant, "", "read")
	for _, kind := range []string{"consolidate", "forget"} {
		path := "/v1/subjects/" + newSubject(t) + "/" + kind
		wantStatus(t, s.do(t, bound, http.MethodPost, path, ""), "POST "+kind+" with a key of another subject", http.StatusForbidden, "FORBIDDEN")
		wantStatus(t, s.do(t, reader, http.MethodPost, path, ""), "POST "+kind+" with a read key", http.StatusForbidden, "FORBIDDEN")
	}
}

// wantAccesses fails unless the subject's one fact counts n accesses: the
// statement divides by zero otherwise.
func (s server) wantAccesses(t *testing.T, subject string, n int) {
	t.Helper()
	storetest.AsAdminIn(t, s.adminURL, `SELECT 1 / (count(*) FILTER (WHERE access_count = $2) = 1 AND count(*) = 1)::int
		FROM facts WHERE subject_id = $1`, subject, n)
}

func TestRecall_TrackAccessByDefault(t *testing.T) {
	s := newServer(t, chatWithAnswer(oneFact))
	key := s.key(t, s.tenant(t), "", "read", "write")
	subject := newSubject(t)
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/episodes?wait=true", episodesBody(subject)), "POST /v1/episodes?wait=true", http.StatusOK, "")
	query := `{"subject":"` + subject + `","query":"Medellin"`
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/recall", query+`,"track_access":false}`), "POST /v1/recall untracked", http.StatusOK, "")
	s.wantAccesses(t, subject, 0)
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/recall", query+`}`), "POST /v1/recall", http.StatusOK, "")
	s.wantAccesses(t, subject, 1)
	wantStatus(t, s.do(t, key, http.MethodPost, "/v1/recall", query+`,"track_access":true}`), "POST /v1/recall tracked", http.StatusOK, "")
	s.wantAccesses(t, subject, 2)
}
