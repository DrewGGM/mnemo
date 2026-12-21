//go:build integration

package httpapi_test

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestConsolidate_RouteQueuesOneJobPerDay(t *testing.T) {
	s := newServer(t, nil)
	tenant := s.tenant(t)
	key := s.key(t, tenant, "", "read", "write")
	subject := newSubject(t)
	path := "/v1/subjects/" + subject + "/consolidate"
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
	if j := s.job(t, key, ids[0]); j.Kind != "consolidate" {
		t.Errorf("job kind = %s, want consolidate", j.Kind)
	}
}

func TestConsolidate_RouteNeedsTheSubjectsCredential(t *testing.T) {
	s := newServer(t, nil)
	tenant := s.tenant(t)
	subject := newSubject(t)
	path := "/v1/subjects/" + subject + "/consolidate"
	bound := s.key(t, tenant, newSubject(t), "read", "write")
	wantStatus(t, s.do(t, bound, http.MethodPost, path, ""), "POST with a key of another subject", http.StatusForbidden, "FORBIDDEN")
	reader := s.key(t, tenant, "", "read")
	wantStatus(t, s.do(t, reader, http.MethodPost, path, ""), "POST with a read key", http.StatusForbidden, "FORBIDDEN")
}
