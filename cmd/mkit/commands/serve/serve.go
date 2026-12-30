package serve

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/duynguyendang/manglekit/adapters/mcp"
	"github.com/duynguyendang/manglekit/config"
	"github.com/duynguyendang/manglekit/core"
	"github.com/duynguyendang/manglekit/sdk"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

var (
	port       string
	host       string
	policyPath string
	mcpConfig  string
	authToken  string
)

// maxRequestBodyBytes caps sidecar request bodies at 1 MiB. Oversized
// requests are rejected with HTTP 413 before JSON decoding.
const maxRequestBodyBytes = 1 << 20

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start the Manglekit HTTP Sidecar Server",
	Long: `Exposes the Manglekit SDK via an HTTP API, enforcing governance policies on every request.

Endpoints:
  POST /v1/assess        Evaluate action, facts, and payload against the policy gate
  POST /v1/explain       Render policy derivation tree for an explain query
  GET  /v1/health        Health check and policy status
  GET  /v1/policy        Loaded policy fingerprint (SHA-256)
  GET  /v1/openapi.json  OpenAPI 3.1 wire specification

Exit codes follow the mkit contract: runtime failures return exit 3
(serve never exits 1 — policy denies are answered as HTTP 403).

The server binds to 127.0.0.1 by default (--host), caps request bodies
at 1 MiB (HTTP 413), and when --auth-token / MKIT_AUTH_TOKEN is set,
requires a constant-time-compared Bearer token on every endpoint except
GET /v1/health (401 otherwise).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runServer(cmd.Context())
	},
}

func AddCommands(root *cobra.Command) {
	serveCmd.Flags().StringVarP(&port, "port", "p", "8080", "Port to listen on")
	serveCmd.Flags().StringVar(&host, "host", "127.0.0.1", "Host/interface to bind (default loopback only)")
	serveCmd.Flags().StringVar(&authToken, "auth-token", "", "Bearer token required on all endpoints except /v1/health (or set MKIT_AUTH_TOKEN)")
	serveCmd.Flags().StringVarP(&policyPath, "policy", "f", "", "Path to the Datalog policy file")
	serveCmd.Flags().StringVarP(&mcpConfig, "mcp", "m", "", "Path to MCP configuration file (JSON array of MCP servers; discovered tools are registered as policy-supervised actions)")
	root.AddCommand(serveCmd)
}

func computeFileHash(path string) string {
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// ServerState tracks the active client, policy path, and cryptographic policy fingerprint.
type ServerState struct {
	Client     *sdk.Client
	PolicyPath string
	PolicyHash atomic.Value // string
	// AuthToken, when non-empty, requires a matching Bearer token on
	// every endpoint except GET /v1/health. Empty falls back to the
	// --auth-token flag value, then MKIT_AUTH_TOKEN.
	AuthToken string
}

// resolveAuthToken returns the effective Bearer token: explicit state,
// then the --auth-token flag, then the MKIT_AUTH_TOKEN environment variable.
func (s *ServerState) resolveAuthToken() string {
	if s.AuthToken != "" {
		return s.AuthToken
	}
	if authToken != "" {
		return authToken
	}
	return os.Getenv("MKIT_AUTH_TOKEN")
}

// newHTTPServer builds the sidecar HTTP server with conservative timeouts
// so slow-loris / hung clients cannot pin connections indefinitely.
func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

// bearerAuthMiddleware requires a constant-time-compared Bearer token.
// GET /v1/health is exempt (liveness probe); every other endpoint,
// including /v1/openapi.json and the legacy root POST /, is protected.
func bearerAuthMiddleware(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/health" && r.Method == http.MethodGet {
			next.ServeHTTP(w, r)
			return
		}
		got := ""
		if h := r.Header.Get("Authorization"); len(h) > len("Bearer ") && strings.EqualFold(h[:len("Bearer ")], "Bearer ") {
			got = h[len("Bearer "):]
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="manglekit"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// readLimitedBody reads the full request body under the 1 MiB cap.
// It writes the HTTP error response itself and reports the status
// (0 = ok, 413 = too large, 400 = read failure).
func readLimitedBody(w http.ResponseWriter, r *http.Request) ([]byte, int) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	defer r.Body.Close()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
			return nil, http.StatusRequestEntityTooLarge
		}
		http.Error(w, "Failed to read request body", http.StatusBadRequest)
		return nil, http.StatusBadRequest
	}
	return body, 0
}

func (s *ServerState) GetPolicyHash() string {
	if val := s.PolicyHash.Load(); val != nil {
		return val.(string)
	}
	return ""
}

func (s *ServerState) SetPolicyHash(h string) {
	s.PolicyHash.Store(h)
}

func loadMCPActions(ctx context.Context, path string) ([]core.Action, error) {
	return loadMCPActionsWithFactory(ctx, path, &mcp.DefaultFactory{})
}

func loadMCPActionsWithFactory(ctx context.Context, path string, factory mcp.ClientFactory) ([]core.Action, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read MCP config %q: %w", path, err)
	}
	var servers []config.MCPServerConfig
	if err := json.Unmarshal(data, &servers); err != nil {
		return nil, fmt.Errorf("failed to parse MCP config %q (expecting a JSON array of MCP servers): %w", path, err)
	}
	var actions []core.Action
	for _, srv := range servers {
		loaded, err := mcp.NewLoader(srv).WithFactory(factory).Load(ctx)
		if err != nil {
			return nil, fmt.Errorf("MCP server %q: %w", srv.Name, err)
		}
		actions = append(actions, loaded...)
	}
	return actions, nil
}

func runServer(ctx context.Context) error {
	opts := []sdk.ClientOption{}
	if policyPath != "" {
		opts = append(opts, sdk.WithPolicyPath(policyPath))
	}

	client, err := sdk.NewClient(ctx, opts...)
	if err != nil {
		return fmt.Errorf("failed to initialize client: %w", err)
	}

	state := &ServerState{
		Client:     client,
		PolicyPath: policyPath,
	}
	state.SetPolicyHash(computeFileHash(policyPath))

	if mcpConfig != "" {
		mcpActions, err := loadMCPActions(ctx, mcpConfig)
		if err != nil {
			return err
		}
		for _, act := range mcpActions {
			client.RegisterSupervised(act.Metadata().Name, act)
		}
		fmt.Printf("Registered %d MCP tool action(s) from %s\n", len(mcpActions), mcpConfig)
	}

	// Hot policy reload: SIGHUP re-reads the policy file and atomically swaps it in.
	if policyPath != "" {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGHUP)
		go func() {
			for range sigCh {
				if err := client.ReloadPolicy(ctx, policyPath); err != nil {
					fmt.Fprintf(os.Stderr, "Policy reload failed (keeping old policy): %v\n", err)
				} else {
					newHash := computeFileHash(policyPath)
					state.SetPolicyHash(newHash)
					fmt.Printf("Policy reloaded from %s (hash: %s)\n", policyPath, newHash)
				}
			}
		}()
	}

	srv := newHTTPServer(net.JoinHostPort(host, port), createHandlerWithState(state))

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	fmt.Printf("Manglekit HTTP Sidecar listening on %s (policy_hash: %s)\n", srv.Addr, state.GetPolicyHash())
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("server failed: %w", err)
	}
	return nil
}

// Wire request/response types

type AssessRequest struct {
	Action         string         `json:"action"`
	Facts          []string       `json:"facts,omitempty"`
	SecurityLabels []string       `json:"security_labels,omitempty"`
	Metadata       map[string]any `json:"metadata,omitempty"`
	Payload        any            `json:"payload,omitempty"`
}

type AssessResponse struct {
	Decision   string         `json:"decision"` // "ALLOW" or "HALT"
	DecisionID string         `json:"decision_id"`
	PolicyHash string         `json:"policy_hash,omitempty"`
	Action     string         `json:"action,omitempty"`
	Payload    any            `json:"payload,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

type DenyResponse struct {
	Decision   string   `json:"decision"` // "HALT"
	DecisionID string   `json:"decision_id"`
	PolicyHash string   `json:"policy_hash,omitempty"`
	RuleID     string   `json:"rule_id,omitempty"`
	Tier       string   `json:"tier,omitempty"`
	Reasons    []string `json:"reasons"`
	ProofTree  string   `json:"proof_tree,omitempty"`
}

type ExplainRequest struct {
	Query string   `json:"query"`
	Facts []string `json:"facts"`
}

type ExplainResponse struct {
	Outcome    bool   `json:"outcome"`
	PolicyHash string `json:"policy_hash,omitempty"`
	ProofTree  string `json:"proof_tree"`
}

type HealthResponse struct {
	Status       string `json:"status"`
	PolicyLoaded bool   `json:"policy_loaded"`
	PolicyHash   string `json:"policy_hash,omitempty"`
}

type PolicyResponse struct {
	PolicyPath string `json:"policy_path"`
	PolicyHash string `json:"policy_hash"`
}

// createHandler maintains backward-compatibility for tests.
func createHandler(client *sdk.Client) http.HandlerFunc {
	state := &ServerState{
		Client: client,
	}
	state.SetPolicyHash("")
	h := createHandlerWithState(state)
	return func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r)
	}
}

// pureDecisionTier resolves the blocking tier of a pure-assess HALT
// decision from its audit trail. Advisory (true) only when every matched
// rule carries an explicit T2/T3 tier; unknown/empty tiers and missing
// trails block fail-closed as T1.
func pureDecisionTier(decision core.Decision) (string, bool) {
	if decision.AuditTrail == nil || len(decision.AuditTrail.MatchedRules) == 0 {
		return "T1", false
	}
	worstRank := 99
	worstTier := "T1"
	advisory := true
	for _, rule := range decision.AuditTrail.MatchedRules {
		rank := 1
		tierName := string(rule.Tier)
		switch rule.Tier {
		case core.TierT0_Axiom:
			rank = 0
		case core.TierT1_Governance:
			rank = 1
		case core.TierT2_Playbook:
			rank = 2
		case core.TierT3_User:
			rank = 3
		default:
			// Unknown/empty tier: fail closed, reported as T1.
			rank = 1
			tierName = "T1"
		}
		if rank < worstRank {
			worstRank = rank
			worstTier = tierName
		}
		if rank < 2 {
			advisory = false
		}
	}
	return worstTier, advisory
}

// emitPureAudit records a pure-assess outcome on the client's AuditSink
// (if any) without ever altering the gate outcome.
func emitPureAudit(ctx context.Context, state *ServerState, envelope core.Envelope, actionName, policyHash, outcome, tier, ruleID string, reasons []string, trail *core.AuditTrail) {
	if state == nil || state.Client == nil {
		return
	}
	sink := state.Client.AuditSink()
	if sink == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil && state.Client.Logger() != nil {
			state.Client.Logger().Warn("audit sink panicked", "panic", r)
		}
	}()
	var expl *core.Explanation
	if trail != nil {
		expl = trail.ToExplanation()
	}
	var proofBundle *core.ProofBundle
	if expl != nil || outcome == core.AuditOutcomeHalt {
		proofBundle = &core.ProofBundle{
			DecisionID:  envelope.ID.String(),
			PolicyHash:  policyHash,
			Timestamp:   time.Now().UTC(),
			ActionName:  actionName,
			Outcome:     outcome,
			Tier:        tier,
			Explanation: expl,
		}
	}
	rec := core.AuditRecord{
		Phase:       core.PhasePreCheck,
		ActionName:  actionName,
		Outcome:     outcome,
		DecisionID:  envelope.ID.String(),
		PolicyHash:  policyHash,
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
		Tier:        tier,
		RuleID:      ruleID,
		Reasons:     reasons,
		ProofBundle: proofBundle,
	}
	if err := sink.Record(ctx, rec); err != nil && state.Client.Logger() != nil {
		state.Client.Logger().Warn("audit sink record failed", "error", err)
	}
}

// assessPurePolicy evaluates an envelope directly against the policy
// engine (no Go action execution, no steering/routing required) for
// pure sidecar deployments. It returns exactly one of:
//   - (allowResult, nil, nil)  — proceed or advisory T2/T3 halt
//   - (zero, deny, nil)         — blocking halt; deny is ready to encode as 403
//   - (zero, nil, err)          — engine failure; caller logs + 500 generic
func assessPurePolicy(ctx context.Context, state *ServerState, envelope core.Envelope, actionName, policyHash string) (core.Envelope, *DenyResponse, error) {
	if state == nil || state.Client == nil || state.Client.Engine() == nil {
		return core.Envelope{}, nil, fmt.Errorf("policy engine not initialized")
	}

	allowResult := func() core.Envelope {
		result := envelope
		result.Metadata = make(map[string]any, len(envelope.Metadata)+1)
		for k, v := range envelope.Metadata {
			result.Metadata[k] = v
		}
		result.SetMeta(core.KeyDecision, core.DecisionProceed)
		return result
	}

	decision, err := state.Client.Engine().AssessPlan(ctx, envelope)
	if err != nil {
		return core.Envelope{}, nil, err
	}

	if decision.Outcome != core.DecisionHalt {
		emitPureAudit(ctx, state, envelope, actionName, policyHash, core.AuditOutcomeAllow, "", "", nil, decision.AuditTrail)
		return allowResult(), nil, nil
	}

	tier, advisory := pureDecisionTier(decision)
	reasons := append([]string{}, decision.Reasons...)
	if len(reasons) == 0 {
		reasons = []string{"Execution halted by policy"}
	}
	ruleID := ""
	if decision.Meta != nil {
		ruleID = decision.Meta["rule_id"]
	}
	proofTree := ""
	if decision.AuditTrail != nil && len(decision.AuditTrail.MatchedRules) > 0 {
		if ruleID == "" {
			ruleID = decision.AuditTrail.MatchedRules[0].Definition
		}
		if expl := decision.AuditTrail.ToExplanation(); expl != nil {
			proofTree = expl.String()
		}
	}

	emitPureAudit(ctx, state, envelope, actionName, policyHash, core.AuditOutcomeHalt, tier, ruleID, reasons, decision.AuditTrail)

	if advisory {
		if lg := state.Client.Logger(); lg != nil {
			lg.Warn("pure-assess advisory halt (T2/T3)", "tier", tier, "action", actionName)
		}
		return allowResult(), nil, nil
	}

	if proofTree == "" {
		// Fall back to Explain with the full request facts (including
		// the injected action_operation fact), never a partial set.
		if expl, explErr := state.Client.Explain(ctx, `halt("Req", Reason, Tier)`, envelope.Facts); explErr == nil {
			proofTree = expl.String()
		}
	}

	deny := &DenyResponse{
		Decision:   core.DecisionHalt,
		DecisionID: envelope.ID.String(),
		PolicyHash: policyHash,
		RuleID:     ruleID,
		Tier:       tier,
		Reasons:    reasons,
		ProofTree:  proofTree,
	}
	return core.Envelope{}, deny, nil
}

func createHandlerWithState(state *ServerState) http.Handler {
	mux := http.NewServeMux()

	// GET /v1/health
	mux.HandleFunc("/v1/health", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(HealthResponse{
			Status:       "ok",
			PolicyLoaded: state.GetPolicyHash() != "" || state.PolicyPath != "",
			PolicyHash:   state.GetPolicyHash(),
		})
	})

	// GET /v1/policy — basename only: never leak the absolute server path.
	mux.HandleFunc("/v1/policy", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		policyName := ""
		if state.PolicyPath != "" {
			// Normalize both separators so Windows-style absolute
			// paths cannot leak their directory on any host OS.
			policyName = path.Base(strings.ReplaceAll(state.PolicyPath, `\`, "/"))
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(PolicyResponse{
			PolicyPath: policyName,
			PolicyHash: state.GetPolicyHash(),
		})
	})

	// GET /v1/openapi.json
	mux.HandleFunc("/v1/openapi.json", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(openAPISpecJSON))
	})

	// POST /v1/explain
	mux.HandleFunc("/v1/explain", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, status := readLimitedBody(w, r)
		if status != 0 {
			return
		}
		var req ExplainRequest
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "Invalid JSON body", http.StatusBadRequest)
			return
		}
		if req.Query == "" {
			req.Query = `halt("Req", Reason, Tier)`
		}
		expl, err := state.Client.Explain(r.Context(), req.Query, req.Facts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "explain failed: %v\n", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(ExplainResponse{
			Outcome:    expl.Outcome,
			PolicyHash: state.GetPolicyHash(),
			ProofTree:  expl.String(),
		})
	})

	// POST /v1/assess and fallback root POST /
	assessHandler := func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		body, status := readLimitedBody(w, r)
		if status != 0 {
			return
		}

		// Wire contracts, disambiguated by top-level JSON keys:
		//   - AssessRequest {action, payload, facts, security_labels,
		//     metadata}: key "action" or "payload" present (and no
		//     legacy "data"). "action" is required — a payload without
		//     it is a client bug, never a silent legacy decode (which
		//     would drop "payload" because core.Envelope tags it "data").
		//   - Legacy raw core.Envelope JSON {"data": ..., "id": ...}:
		//     key "data" or "id" present.
		var envelope core.Envelope
		var actionName string
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(body, &keys); err != nil {
			http.Error(w, "Invalid JSON body", http.StatusBadRequest)
			return
		}
		_, hasAction := keys["action"]
		_, hasPayload := keys["payload"]
		_, hasData := keys["data"]
		_, hasID := keys["id"]
		switch {
		case (hasAction || hasPayload) && !hasData:
			var areq AssessRequest
			if err := json.Unmarshal(body, &areq); err != nil {
				http.Error(w, "Invalid JSON body", http.StatusBadRequest)
				return
			}
			if strings.TrimSpace(areq.Action) == "" {
				http.Error(w, "action is required", http.StatusBadRequest)
				return
			}
			actionName = areq.Action
			envelope = core.Envelope{
				ID:             uuid.New(),
				Payload:        areq.Payload,
				Metadata:       areq.Metadata,
				SecurityLabels: areq.SecurityLabels,
				Facts:          append([]string{}, areq.Facts...),
			}
			if areq.Payload != nil {
				// JSON payloads flatten via json_* predicates
				// (Flatten), matching std.mg declarations.
				envelope.ContentType = core.TypeJSON
			}
			// Surface the requested action as action_operation/2 so
			// policies gated on it fire on every dispatch path.
			envelope.Facts = append(envelope.Facts,
				fmt.Sprintf("action_operation(%q, %q).", core.EntityInput, actionName))
		case hasData || hasID:
			if err := json.Unmarshal(body, &envelope); err != nil {
				http.Error(w, "Invalid JSON body", http.StatusBadRequest)
				return
			}
			if envelope.Payload == nil && len(envelope.Facts) == 0 && len(envelope.Metadata) == 0 {
				http.Error(w, "action is required", http.StatusBadRequest)
				return
			}
		default:
			http.Error(w, "action is required", http.StatusBadRequest)
			return
		}

		if envelope.Metadata == nil {
			envelope.Metadata = make(map[string]any)
		}
		if envelope.ID == uuid.Nil {
			envelope.ID = uuid.New()
		}

		policyHash := state.GetPolicyHash()

		// Three-way dispatch:
		//   - Registered action     -> ExecuteByName (supervised execution)
		//   - Pure policy sidecar   -> AssessPlan direct engine evaluation
		//   - Legacy steering       -> Client.Execute (steering-routed)
		// A pure sidecar deployment (no Go actions registered, no route
		// rules) must never reach Client.Execute: runServer does not
		// enable steering, and Execute would 500 even if it did.
		var result core.Envelope
		var err error
		var pureDeny *DenyResponse
		switch {
		case actionName != "" && state.Client.HasAction(actionName):
			result, err = state.Client.ExecuteByName(r.Context(), actionName, envelope)
		case actionName != "" || !state.Client.SteeringEnabled():
			result, pureDeny, err = assessPurePolicy(r.Context(), state, envelope, actionName, policyHash)
		default:
			result, err = state.Client.Execute(r.Context(), envelope)
		}

		if pureDeny != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(pureDeny)
			return
		}

		if err != nil {
			if core.IsPolicyViolationError(err) || core.IsAlignmentError(err) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)

				var alignErr *core.AlignmentError
				var pve *core.PolicyViolationError

				ruleID := ""
				tier := "T1"
				reasons := []string{}

				if errors.As(err, &pve) {
					ruleID = pve.MatchedRule
					tier = pve.Tier
					if pve.MatchedRule != "" {
						reasons = append(reasons, pve.MatchedRule)
					}
					if pve.Violation != "" && pve.Violation != pve.MatchedRule {
						reasons = append(reasons, pve.Violation)
					}
				} else if errors.As(err, &alignErr) {
					ruleID = alignErr.RuleID
					reasons = append(reasons, alignErr.Message)
				} else {
					reasons = append(reasons, err.Error())
				}

				// Reuse the derivation already captured on the deny
				// error (matched rule text) instead of re-evaluating.
				// Only fall back to Explain — with the full request
				// facts (including the injected action_operation fact),
				// never a partial set — when no trail text is available.
				proofTree := ""
				if errors.As(err, &pve) && pve.MatchedRule != "" {
					proofTree = pve.MatchedRule
				} else if errors.As(err, &alignErr) && alignErr.MatchedRule != "" {
					proofTree = alignErr.MatchedRule
				}
				if proofTree == "" {
					explFacts := append([]string{}, envelope.Facts...)
					if expl, explErr := state.Client.Explain(r.Context(), `halt("Req", Reason, Tier)`, explFacts); explErr == nil {
						proofTree = expl.String()
					}
				}

				resp := DenyResponse{
					Decision:   core.DecisionHalt,
					DecisionID: envelope.ID.String(),
					PolicyHash: policyHash,
					RuleID:     ruleID,
					Tier:       tier,
					Reasons:    reasons,
					ProofTree:  proofTree,
				}
				json.NewEncoder(w).Encode(resp)
				return
			}

			fmt.Fprintf(os.Stderr, "assess failed: %v\n", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}

		// Check decision in metadata
		if d, ok := result.Metadata[core.KeyDecision]; ok && d == core.DecisionHalt {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			resp := DenyResponse{
				Decision:   core.DecisionHalt,
				DecisionID: envelope.ID.String(),
				PolicyHash: policyHash,
				Reasons:    []string{"Execution halted by policy"},
			}
			json.NewEncoder(w).Encode(resp)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)

		// For backward compatibility on root path, return envelope if requested
		if r.URL.Path == "/" {
			json.NewEncoder(w).Encode(result)
			return
		}

		resp := AssessResponse{
			Decision:   "ALLOW",
			DecisionID: envelope.ID.String(),
			PolicyHash: policyHash,
			Action:     actionName,
			Payload:    result.Payload,
			Metadata:   result.Metadata,
		}
		json.NewEncoder(w).Encode(resp)
	}

	mux.HandleFunc("/v1/assess", assessHandler)
	mux.HandleFunc("/", assessHandler)

	if token := state.resolveAuthToken(); token != "" {
		return bearerAuthMiddleware(token, mux)
	}
	return mux
}

const openAPISpecJSON = `{
  "openapi": "3.1.0",
  "info": {
    "title": "MangleKit Zero-Trust Policy Gate Sidecar",
    "version": "1.0.0",
    "description": "Deterministic Datalog policy enforcement sidecar for AI agent actions."
  },
  "paths": {
    "/v1/health": {
      "get": {
        "summary": "Health check and policy status",
        "responses": {
          "200": { "description": "Server healthy" }
        }
      }
    },
    "/v1/policy": {
      "get": {
        "summary": "Current loaded policy metadata and cryptographic fingerprint",
        "responses": {
          "200": { "description": "Policy metadata" }
        }
      }
    },
    "/v1/assess": {
      "post": {
        "summary": "Evaluate action request against policy gate",
        "responses": {
          "200": { "description": "Action allowed" },
          "403": { "description": "Action blocked by policy with derivation proof" }
        }
      }
    },
    "/v1/explain": {
      "post": {
        "summary": "Query derivation tree for a set of facts",
        "responses": {
          "200": { "description": "Proof tree explanation" }
        }
      }
    }
  }
}`
