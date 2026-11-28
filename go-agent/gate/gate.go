// Package gate implements the Safety Gate behind POST /execute.
//
// The gate is the only path from an approved decision to a ccloud command.
// Before it runs anything it checks, in order:
//
//  1. the caller presents the shared service token (only the orchestrator has it),
//  2. the request is JSON (a browser cannot send it cross-site without a CORS preflight),
//  3. the action type is on the fixed allowlist,
//  4. the decision exists, is "approved" for exactly this action type, and has not
//     been executed yet. The check and the state change to "executing" happen in one
//     atomic UPDATE, so a decision runs at most once.
//
// Human approval is therefore enforced by the server, not only by the dashboard or CLI.
package gate

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log"
	"mime"
	"net/http"
	"strings"

	"github.com/rajsingh1301/CortexOps/go-agent/ccloud"
)

// maxBodyBytes caps the request body; an execute request is two short strings.
const maxBodyBytes = 1 << 16

// Request is the JSON body of POST /execute.
type Request struct {
	DecisionID string `json:"decisionId"`
	ActionType string `json:"actionType"`
}

// Claimer atomically moves a decision from "approved" to "executing".
// It returns true only when a row with this id, status "approved" and this
// action type existed and was claimed by this call.
type Claimer interface {
	ClaimApproved(ctx context.Context, decisionID, actionType string) (bool, error)
}

// Config wires the gate.
type Config struct {
	Token     string          // shared service token; an empty token rejects every request
	Runner    *ccloud.Wrapper // the only component that executes ccloud
	Decisions Claimer
}

// allowlist is the complete set of actions the gate will ever run.
var allowlist = map[string]bool{
	"backup":        true,
	"scale_up":      true,
	"schema_review": true,
	"no_action":     true,
}

// Handler returns the POST /execute handler.
func Handler(cfg Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}

		if !authorized(r.Header.Get("Authorization"), cfg.Token) {
			log.Printf("[Gate] rejected: missing or invalid service token from %s", r.RemoteAddr)
			writeError(w, http.StatusUnauthorized, "missing or invalid service token")
			return
		}

		if !isJSON(r.Header.Get("Content-Type")) {
			writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
			return
		}

		var req Request
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON request body")
			return
		}
		if strings.TrimSpace(req.DecisionID) == "" {
			writeError(w, http.StatusBadRequest, "decisionId is required")
			return
		}

		if !allowlist[req.ActionType] {
			log.Printf("[Rejected] Action type %q is not in the execution whitelist!", req.ActionType)
			writeError(w, http.StatusBadRequest, fmt.Sprintf("actionType '%s' rejected by safety whitelist", req.ActionType))
			return
		}

		claimed, err := cfg.Decisions.ClaimApproved(r.Context(), req.DecisionID, req.ActionType)
		if err != nil {
			log.Printf("[Gate] could not verify approval for decision %s: %v", req.DecisionID, err)
			writeError(w, http.StatusInternalServerError, "could not verify decision approval")
			return
		}
		if !claimed {
			log.Printf("[Gate] rejected: decision %s is not approved for %q or was already executed", req.DecisionID, req.ActionType)
			writeError(w, http.StatusConflict, fmt.Sprintf("decision %s is not approved for '%s', or it was already executed", req.DecisionID, req.ActionType))
			return
		}

		log.Printf("[Gate] executing approved decision %s: actionType=%s", req.DecisionID, req.ActionType)
		result, execErr := run(r.Context(), cfg.Runner, req.ActionType)
		if execErr != nil {
			log.Printf("[Error] Execution failed for actionType %s: %v", req.ActionType, execErr)
			writeError(w, http.StatusInternalServerError, execErr.Error())
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(result)
	}
}

// run maps an allowlisted action type to its fixed ccloud command builder.
func run(ctx context.Context, runner *ccloud.Wrapper, actionType string) (*ccloud.CommandResult, error) {
	switch actionType {
	case "backup":
		return runner.CreateBackup(ctx)
	case "scale_up":
		return runner.ScaleUp(ctx, 1)
	case "schema_review":
		return runner.SchemaReview(ctx)
	case "no_action":
		return runner.NoAction(ctx)
	default:
		return nil, fmt.Errorf("actionType '%s' rejected by safety whitelist", actionType)
	}
}

// authorized reports whether header is "Bearer <token>", compared in constant time.
func authorized(header, token string) bool {
	if token == "" {
		return false
	}
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	presented := header[len(prefix):]
	return subtle.ConstantTimeCompare([]byte(presented), []byte(token)) == 1
}

func isJSON(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && mediaType == "application/json"
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
