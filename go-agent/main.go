// Infrastructure Historian — Go agent service (HTTP server mode).
// For Lambda mode, see cmd/lambda/main.go.
package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/rajsingh1301/CortexOps/go-agent/ccloud"
	"github.com/rajsingh1301/CortexOps/go-agent/core"
	"github.com/rajsingh1301/CortexOps/go-agent/decisions"
	"github.com/rajsingh1301/CortexOps/go-agent/gate"
	"github.com/rajsingh1301/CortexOps/go-agent/mcp"
	"github.com/rajsingh1301/CortexOps/go-agent/skills"
)

func main() {
	ctx := context.Background()

	connString := core.MustEnv("COCKROACH_CONN_STRING")
	mcpEndpoint := core.MustEnv("COCKROACH_MCP_ENDPOINT")
	mcpAPIKey := core.MustEnv("COCKROACH_MCP_API_KEY")
	clusterName := core.MustEnv("CCLOUD_CLUSTER_NAME")
	skillsRepoPath := core.EnvOr("SKILLS_REPO_PATH", "./skills-repo")
	orchestratorURL := core.EnvOr("NODE_ORCHESTRATOR_URL", "http://localhost:4000")
	port := core.EnvOr("GO_AGENT_PORT", "5005")
	// Loopback by default: only processes on this machine can reach the gate.
	// Set GO_AGENT_HOST=0.0.0.0 only behind a network boundary (e.g. a private subnet).
	host := core.EnvOr("GO_AGENT_HOST", "127.0.0.1")
	// Shared secret the orchestrator must send to POST /execute. Required: the
	// agent refuses to start without it rather than run an open gate.
	executeToken := core.MustEnv("CORTEXOPS_AGENT_TOKEN")
	if len(executeToken) < 32 || strings.HasPrefix(executeToken, "replace-with") {
		log.Fatalf("CORTEXOPS_AGENT_TOKEN must be a random value of at least 32 characters (generate one with: openssl rand -hex 32)")
	}

	store, err := decisions.NewStore(ctx, connString)
	if err != nil {
		log.Fatalf("Store connection error: %v", err)
	}
	defer store.Close()

	mcpClient := mcp.NewClient(mcpEndpoint, mcpAPIKey)

	skillLoader := skills.NewLoader(skillsRepoPath)
	if err := skillLoader.LoadAll(); err != nil {
		log.Printf("Warning loading skills from %s: %v", skillsRepoPath, err)
	}

	dryRun := core.EnvOr("CCLOUD_DRY_RUN", "true") == "true"
	ccloudWrapper := ccloud.NewWrapper(clusterName, dryRun)

	// Trigger initial cycle immediately, then repeat every 5 minutes
	observeInterval := core.EnvOr("OBSERVE_INTERVAL_SECONDS", "300")
	intervalSec := 300
	if parsed, err := time.ParseDuration(observeInterval + "s"); err == nil {
		intervalSec = int(parsed.Seconds())
	}
	go func() {
		// Run immediately on startup
		core.RunObserveReasonCycle(ctx, mcpClient, skillLoader, store, orchestratorURL, nil)

		ticker := time.NewTicker(time.Duration(intervalSec) * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				log.Printf("--- Periodic re-observe tick (every %ds) ---", intervalSec)
				core.RunObserveReasonCycle(ctx, mcpClient, skillLoader, store, orchestratorURL, nil)
			case <-ctx.Done():
				return
			}
		}
	}()

	// Setup HTTP server for execution triggers
	mux := http.NewServeMux()

	// POST /execute — safety-critical gated endpoint (see gate/gate.go).
	// It runs only decisions a human approved, each at most once, and only
	// for callers that present the shared service token.
	mux.HandleFunc("/execute", gate.Handler(gate.Config{
		Token:     executeToken,
		Runner:    ccloudWrapper,
		Decisions: store,
	}))

	addr := net.JoinHostPort(host, port)
	log.Printf("go-agent server listening on %s (ccloud dryRun=%v)...", addr, dryRun)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatalf("HTTP server failed: %v", err)
	}
}
