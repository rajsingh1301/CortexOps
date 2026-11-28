package gate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rajsingh1301/CortexOps/go-agent/ccloud"
)

const testToken = "test-token-0123456789abcdef"

// fakeDecisions simulates the decisions table: each approved decision can be
// claimed exactly once, mirroring the atomic UPDATE in decisions.Store.
type fakeDecisions struct {
	approved map[string]string // decisionID -> approved actionType
	calls    int
	err      error
}

func (f *fakeDecisions) ClaimApproved(_ context.Context, id, actionType string) (bool, error) {
	f.calls++
	if f.err != nil {
		return false, f.err
	}
	if f.approved[id] != actionType {
		return false, nil
	}
	delete(f.approved, id) // now "executing": a second claim fails
	return true, nil
}

func newGate(d *fakeDecisions) http.HandlerFunc {
	return Handler(Config{
		Token:     testToken,
		Runner:    ccloud.NewWrapper("test-cluster", true), // dry-run: nothing is executed
		Decisions: d,
	})
}

func post(t *testing.T, h http.HandlerFunc, auth, contentType string, body any) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/execute", bytes.NewReader(b))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

const bearer = "Bearer " + testToken

func TestRejectsMissingOrWrongToken(t *testing.T) {
	d := &fakeDecisions{approved: map[string]string{"d1": "scale_up"}}
	h := newGate(d)
	body := Request{DecisionID: "d1", ActionType: "scale_up"}

	for name, auth := range map[string]string{
		"no header":    "",
		"wrong token":  "Bearer not-the-token",
		"no scheme":    testToken,
		"basic scheme": "Basic " + testToken,
	} {
		t.Run(name, func(t *testing.T) {
			rec := post(t, h, auth, "application/json", body)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401, got %d (%s)", rec.Code, rec.Body.String())
			}
		})
	}
	if d.calls != 0 {
		t.Fatalf("unauthenticated requests must not reach the decisions table, got %d calls", d.calls)
	}
}

func TestEmptyConfiguredTokenFailsClosed(t *testing.T) {
	d := &fakeDecisions{approved: map[string]string{"d1": "backup"}}
	h := Handler(Config{Token: "", Runner: ccloud.NewWrapper("c", true), Decisions: d})
	rec := post(t, h, "Bearer ", "application/json", Request{DecisionID: "d1", ActionType: "backup"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when no token is configured, got %d", rec.Code)
	}
}

func TestRejectsNonJSONContentType(t *testing.T) {
	// text/plain is what a cross-site form or fetch can send without a CORS preflight.
	d := &fakeDecisions{approved: map[string]string{"d1": "scale_up"}}
	rec := post(t, newGate(d), bearer, "text/plain", Request{DecisionID: "d1", ActionType: "scale_up"})
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415, got %d", rec.Code)
	}
}

func TestAllowsJSONWithCharset(t *testing.T) {
	d := &fakeDecisions{approved: map[string]string{"d1": "backup"}}
	rec := post(t, newGate(d), bearer, "application/json; charset=utf-8", Request{DecisionID: "d1", ActionType: "backup"})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestRejectsActionsOutsideAllowlist(t *testing.T) {
	for _, action := range []string{"drop_database", "rm -rf /", "python -c 'import os'", ""} {
		t.Run(action, func(t *testing.T) {
			d := &fakeDecisions{approved: map[string]string{"d1": action}}
			rec := post(t, newGate(d), bearer, "application/json", Request{DecisionID: "d1", ActionType: action})
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d", rec.Code)
			}
			if d.calls != 0 {
				t.Fatalf("a non-allowlisted action must not claim a decision")
			}
		})
	}
}

func TestRejectsMissingDecisionID(t *testing.T) {
	rec := post(t, newGate(&fakeDecisions{}), bearer, "application/json", Request{ActionType: "backup"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestRejectsDecisionThatIsNotApproved(t *testing.T) {
	// The decision is still "proposed", so it is not in the approved set.
	rec := post(t, newGate(&fakeDecisions{approved: map[string]string{}}), bearer, "application/json",
		Request{DecisionID: "proposed-1", ActionType: "scale_up"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", rec.Code)
	}
}

func TestRejectsActionTypeThatDiffersFromApproval(t *testing.T) {
	// The human approved a backup; the caller asks for a scale-up.
	d := &fakeDecisions{approved: map[string]string{"d1": "backup"}}
	rec := post(t, newGate(d), bearer, "application/json", Request{DecisionID: "d1", ActionType: "scale_up"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", rec.Code)
	}
}

func TestRunsEachApprovedActionOnce(t *testing.T) {
	for _, action := range []string{"backup", "scale_up", "schema_review", "no_action"} {
		t.Run(action, func(t *testing.T) {
			d := &fakeDecisions{approved: map[string]string{"d1": action}}
			h := newGate(d)
			body := Request{DecisionID: "d1", ActionType: action}

			first := post(t, h, bearer, "application/json", body)
			if first.Code != http.StatusOK {
				t.Fatalf("expected 200 for approved %s, got %d (%s)", action, first.Code, first.Body.String())
			}
			var result ccloud.CommandResult
			if err := json.Unmarshal(first.Body.Bytes(), &result); err != nil || result.Command == "" {
				t.Fatalf("expected a command result, got %s", first.Body.String())
			}

			replay := post(t, h, bearer, "application/json", body)
			if replay.Code != http.StatusConflict {
				t.Fatalf("expected 409 on replay, got %d", replay.Code)
			}
		})
	}
}

func TestApprovalLookupErrorIsAServerError(t *testing.T) {
	d := &fakeDecisions{err: errors.New("db down")}
	rec := post(t, newGate(d), bearer, "application/json", Request{DecisionID: "d1", ActionType: "backup"})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rec.Code)
	}
}

func TestRejectsNonPostMethods(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/execute", nil)
	req.Header.Set("Authorization", bearer)
	rec := httptest.NewRecorder()
	newGate(&fakeDecisions{}).ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", rec.Code)
	}
}
