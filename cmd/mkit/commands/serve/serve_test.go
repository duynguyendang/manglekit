package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/duynguyendang/manglekit/adapters/mcp"
	"github.com/duynguyendang/manglekit/config"
	"github.com/duynguyendang/manglekit/core"
	"github.com/duynguyendang/manglekit/sdk"
	"github.com/firebase/genkit/go/ai"
	"github.com/firebase/genkit/go/genkit"
	"github.com/spf13/cobra"
)

// DummyAction is a mock action for testing
type DummyAction struct{}

func (d *DummyAction) Execute(ctx context.Context, input core.Envelope) (core.Envelope, error) {
	input.SetMeta(core.KeyDecision, core.DecisionProceed)
	// Change state to stop routing loop
	input.SetMeta("state", "done")
	return input, nil
}

func (d *DummyAction) Metadata() core.ActionMetadata {
	return core.ActionMetadata{
		Name: "dummy_action",
		Type: "test",
	}
}

func TestServe_Success(t *testing.T) {
	ctx := context.Background()
	// Create client with dummy action and steering enabled so
	// EvaluateSteering can route requests via Datalog.
	client, err := sdk.NewClient(ctx, sdk.WithSteeringEnabled())
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	// Register dummy action, MUST be supervised for governance
	client.RegisterAction("dummy_action", client.Supervise(&DummyAction{}))

	// Policy: Route ONLY if state is 'init'
	// Note: route and meta are already declared in StdLib
	policy := `
	route("dummy_action") :- meta("state", "init").
	`

	err = client.Engine().LoadPolicy(ctx, policy)
	if err != nil {
		t.Fatalf("Failed to load policy: %v", err)
	}

	handler := createHandler(client)
	server := httptest.NewServer(handler)
	defer server.Close()

	// Create request with initial state
	payload := map[string]string{"foo": "bar"}
	envelope := core.NewEnvelope(payload)
	envelope.SetMeta("state", "init")

	body, _ := json.Marshal(envelope)

	resp, err := http.Post(server.URL, "application/json", bytes.NewBuffer(body))
	if err != nil {
		t.Fatalf("Failed to send request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Expected status 200, got %d", resp.StatusCode)
	}
}

func TestServe_V1Endpoints(t *testing.T) {
	ctx := context.Background()
	client, err := sdk.NewClient(ctx, sdk.WithSteeringEnabled())
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	client.RegisterAction("dummy_action", client.Supervise(&DummyAction{}))

	policy := `
	route("dummy_action") :- meta("state", "init").
	halt("Req", "blocked_in_test", "T1") :- meta("block", "true").
	`
	if err := client.Engine().LoadPolicy(ctx, policy); err != nil {
		t.Fatalf("load policy: %v", err)
	}

	state := &ServerState{
		Client:     client,
		PolicyPath: "test.mg",
	}
	state.SetPolicyHash("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")

	handler := createHandlerWithState(state)
	server := httptest.NewServer(handler)
	defer server.Close()

	// 1. GET /v1/health
	t.Run("health", func(t *testing.T) {
		resp, err := http.Get(server.URL + "/v1/health")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("want 200, got %d", resp.StatusCode)
		}
		var h HealthResponse
		if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
			t.Fatal(err)
		}
		if h.Status != "ok" || !h.PolicyLoaded {
			t.Fatalf("unexpected health resp: %+v", h)
		}
	})

	// 2. GET /v1/policy
	t.Run("policy", func(t *testing.T) {
		resp, err := http.Get(server.URL + "/v1/policy")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("want 200, got %d", resp.StatusCode)
		}
		var p PolicyResponse
		if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
			t.Fatal(err)
		}
		if p.PolicyHash != state.GetPolicyHash() {
			t.Fatalf("hash mismatch: want %s got %s", state.GetPolicyHash(), p.PolicyHash)
		}
	})

	// 3. GET /v1/openapi.json
	t.Run("openapi", func(t *testing.T) {
		resp, err := http.Get(server.URL + "/v1/openapi.json")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("want 200, got %d", resp.StatusCode)
		}
	})

	// 4. POST /v1/assess - allowed
	t.Run("assess_allow", func(t *testing.T) {
		env := core.NewEnvelope(map[string]string{"foo": "bar"})
		env.SetMeta("state", "init")
		body, _ := json.Marshal(env)

		resp, err := http.Post(server.URL+"/v1/assess", "application/json", bytes.NewBuffer(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("want 200, got %d", resp.StatusCode)
		}
		var a AssessResponse
		if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
			t.Fatal(err)
		}
		if a.Decision != "ALLOW" {
			t.Fatalf("want ALLOW, got %s", a.Decision)
		}
	})

	// 5. POST /v1/assess - deny
	t.Run("assess_deny", func(t *testing.T) {
		env := core.NewEnvelope(map[string]string{"foo": "bar"})
		env.SetMeta("state", "init")
		env.SetMeta("block", "true")
		body, _ := json.Marshal(env)

		resp, err := http.Post(server.URL+"/v1/assess", "application/json", bytes.NewBuffer(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("want 403, got %d", resp.StatusCode)
		}
		var d DenyResponse
		if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
			t.Fatal(err)
		}
		if d.Decision != core.DecisionHalt {
			t.Fatalf("want HALT, got %s", d.Decision)
		}
		if d.PolicyHash == "" {
			t.Fatal("expected non-empty policy hash in deny response")
		}
	})

	// 6. POST /v1/explain
	t.Run("explain", func(t *testing.T) {
		req := ExplainRequest{
			Query: `route("dummy_action")`,
			Facts: []string{`meta("state", "init").`},
		}
		body, _ := json.Marshal(req)
		resp, err := http.Post(server.URL+"/v1/explain", "application/json", bytes.NewBuffer(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("want 200, got %d", resp.StatusCode)
		}
		var expl ExplainResponse
		if err := json.NewDecoder(resp.Body).Decode(&expl); err != nil {
			t.Fatal(err)
		}
		if !expl.Outcome {
			t.Fatalf("expected explain outcome true, got false")
		}
		if expl.ProofTree == "" {
			t.Fatal("expected non-empty proof tree")
		}
	})
}

func TestServe_PolicyViolation(t *testing.T) {
	ctx := context.Background()

	client, err := sdk.NewClient(ctx, sdk.WithSteeringEnabled())
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	client.RegisterAction("dummy_action", client.Supervise(&DummyAction{}))

	fullPolicy := `
	Decl sensitive_data(Flag).

	route("dummy_action") :- meta("state", "init").
	halt("Req", "Blocked by Test Policy", "T1") :- sensitive_data("true").
	`

	err = client.Engine().LoadPolicy(ctx, fullPolicy)
	if err != nil {
		t.Fatalf("Failed to load policy: %v", err)
	}

	handler := createHandler(client)
	server := httptest.NewServer(handler)
	defer server.Close()

	rawJSON := `{"data": {"foo": "bar"}, "metadata": {"state": "init"}, "facts": ["sensitive_data(\"true\")."]}`

	resp, err := http.Post(server.URL, "application/json", bytes.NewBufferString(rawJSON))
	if err != nil {
		t.Fatalf("Failed to send request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("Expected status 403, got %d", resp.StatusCode)
	}

	var result map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	reasons, ok := result["reasons"].([]any)
	if !ok {
		t.Fatalf("Response missing 'reasons' field: %v", result)
	}

	found := false
	for _, r := range reasons {
		if rStr, ok := r.(string); ok && strings.Contains(rStr, "Blocked by Test Policy") {
			found = true
			break
		}
	}

	if !found {
		t.Errorf("Expected reason 'Blocked by Test Policy', got %v", reasons)
	}
}

func TestLoadMCPActions_MissingFile(t *testing.T) {
	if _, err := loadMCPActions(context.Background(), filepath.Join(t.TempDir(), "absent.json")); err == nil {
		t.Fatal("expected error for missing config file")
	}
}

func TestLoadMCPActions_BadJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, []byte(`{"not": "an array"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadMCPActions(context.Background(), path); err == nil {
		t.Fatal("expected parse error for non-array config")
	}
}

// A server whose client fails, with FailOnStartup=false: the loader returns
// unhealthy stub actions (one per expected tool) instead of failing.
type failFactory struct{}

func (failFactory) CreateClient(context.Context, config.MCPServerConfig) (mcp.Client, error) {
	return failClient{}, nil
}

type failClient struct{}

func (failClient) GetActiveTools(context.Context, *genkit.Genkit) ([]ai.Tool, error) {
	return nil, errors.New("connection refused")
}

func TestLoadMCPActions_UnhealthyStubs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	cfg := `[{"name":"todo","transport":"stdio","command":"echo","tools":["create","list"]}]`
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	actions, err := loadMCPActionsWithFactory(context.Background(), path, failFactory{})
	if err != nil {
		t.Fatalf("expected degraded start with unhealthy stubs, got %v", err)
	}
	if len(actions) != 2 {
		t.Fatalf("want 2 unhealthy actions, got %d", len(actions))
	}
}

func TestLoadMCPActions_FailOnStartup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	cfg := `[{"name":"todo","transport":"stdio","command":"echo","fail_on_startup":true}]`
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadMCPActionsWithFactory(context.Background(), path, failFactory{}); err == nil {
		t.Fatal("expected error when FailOnStartup is set")
	}
}

// newServeTestServer builds a steering-enabled server with the shared
// dummy action and the refund policy used by the contract tests.
func newServeTestServer(t *testing.T, token string) *httptest.Server {
	t.Helper()
	ctx := context.Background()
	client, err := sdk.NewClient(ctx, sdk.WithSteeringEnabled())
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}
	client.RegisterAction("dummy_action", client.Supervise(&DummyAction{}))

	policy := `
	Decl amount_cents(S, V).
	route("dummy_action") :- meta("state", "init").
	halt("Req", "refund exceeds limit", "T1") :- action_operation("Req", "process_refund"), amount_cents("Req", A), :gt(A, 100000).
	`
	if err := client.Engine().LoadPolicy(ctx, policy); err != nil {
		t.Fatalf("load policy: %v", err)
	}

	state := &ServerState{Client: client, AuthToken: token}
	state.SetPolicyHash("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")
	server := httptest.NewServer(createHandlerWithState(state))
	t.Cleanup(server.Close)
	return server
}

func TestAssessHandler_DecodesAssessRequestContract(t *testing.T) {
	server := newServeTestServer(t, "")

	t.Run("deny on action_operation + payload fact", func(t *testing.T) {
		raw := `{"action":"process_refund","payload":{"amount_cents":150000},"facts":["amount_cents(\"Req\", 150000)."],"metadata":{"state":"init"}}`
		resp, err := http.Post(server.URL+"/v1/assess", "application/json", strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("want 403, got %d", resp.StatusCode)
		}
		var d DenyResponse
		if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
			t.Fatal(err)
		}
		if d.Decision != core.DecisionHalt {
			t.Fatalf("want HALT, got %s", d.Decision)
		}
		joined := strings.Join(d.Reasons, " ") + " " + d.ProofTree
		if !strings.Contains(joined, "refund exceeds limit") {
			t.Fatalf("expected deny reason/proof to mention refund limit, got reasons=%v proof=%q", d.Reasons, d.ProofTree)
		}
	})

	t.Run("allow under limit", func(t *testing.T) {
		raw := `{"action":"process_refund","payload":{"amount_cents":500},"facts":["amount_cents(\"Req\", 500)."],"metadata":{"state":"init"}}`
		resp, err := http.Post(server.URL+"/v1/assess", "application/json", strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("want 200, got %d", resp.StatusCode)
		}
		var a AssessResponse
		if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
			t.Fatal(err)
		}
		if a.Decision != "ALLOW" || a.Action != "process_refund" {
			t.Fatalf("want ALLOW/process_refund, got %+v", a)
		}
	})
}

func TestServe_OversizedBodyRejected(t *testing.T) {
	server := newServeTestServer(t, "")
	body := bytes.Repeat([]byte("x"), (1<<20)+1024)
	resp, err := http.Post(server.URL+"/v1/assess", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("want 413 for >1MiB body, got %d", resp.StatusCode)
	}
}

// JSON keys in the config file map via the config struct's json tags.
func TestLoadMCPActions_ParsesLowercaseKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	cfg := `[{"name":"s1","transport":"unknown-transport","command":"x","tools":["t"]}]`
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	// An unknown transport yields an unhealthy stub (no real client) rather
	// than a hard failure: proves the entry parsed and reached the loader.
	actions, err := loadMCPActionsWithFactory(context.Background(), path, failFactory{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(actions) != 1 {
		t.Fatalf("want 1 action, got %d", len(actions))
	}
}

func TestServe_AuthTokenRequired(t *testing.T) {
	server := newServeTestServer(t, "s3cr3t-token")
	raw := `{"action":"process_refund","payload":{"amount_cents":500},"facts":["amount_cents(\"Req\", 500)."],"metadata":{"state":"init"}}`

	doAssess := func(auth string) int {
		req, err := http.NewRequest(http.MethodPost, server.URL+"/v1/assess", strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	if got := doAssess(""); got != http.StatusUnauthorized {
		t.Errorf("missing token: want 401, got %d", got)
	}
	if got := doAssess("Bearer wrong-token"); got != http.StatusUnauthorized {
		t.Errorf("wrong token: want 401, got %d", got)
	}
	if got := doAssess("Bearer s3cr3t-token"); got != http.StatusOK {
		t.Errorf("valid token: want 200, got %d", got)
	}

	// /v1/health stays exempt for liveness probes.
	resp, err := http.Get(server.URL + "/v1/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("health without token: want 200, got %d", resp.StatusCode)
	}
}

func TestServe_PolicyEndpointDoesNotLeakAbsPath(t *testing.T) {
	ctx := context.Background()
	client, err := sdk.NewClient(ctx, sdk.WithSteeringEnabled())
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}
	for _, tc := range []struct{ name, path string }{
		{"posix absolute path", "/home/tester/.config/manglekit/policy.mg"},
		{"windows absolute path", `C:\secrets\policy.mg`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &ServerState{Client: client, PolicyPath: tc.path}
			state.SetPolicyHash("abc123")
			server := httptest.NewServer(createHandlerWithState(state))
			defer server.Close()

			body, err := http.Get(server.URL + "/v1/policy")
			if err != nil {
				t.Fatal(err)
			}
			defer body.Body.Close()
			var p PolicyResponse
			if err := json.NewDecoder(body.Body).Decode(&p); err != nil {
				t.Fatal(err)
			}
			if p.PolicyPath != "policy.mg" {
				t.Errorf("want basename policy.mg, got %q", p.PolicyPath)
			}
			if strings.HasPrefix(p.PolicyPath, "/") || strings.Contains(p.PolicyPath, "tester") || strings.Contains(p.PolicyPath, "secrets") {
				t.Errorf("policy path leaked absolute location: %q", p.PolicyPath)
			}
		})
	}
}

func TestServe_ExplainSanitizesInternalErrors(t *testing.T) {
	ctx := context.Background()
	client, err := sdk.NewClient(ctx, sdk.WithSteeringEnabled())
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}
	server := httptest.NewServer(createHandlerWithState(&ServerState{Client: client}))
	defer server.Close()

	// Malformed query forces an engine error whose text must not leak.
	resp, err := http.Post(server.URL+"/v1/explain", "application/json", strings.NewReader(`{"query":"(((not valid","facts":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d", resp.StatusCode)
	}
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(buf.String()); got != "Internal Server Error" {
		t.Fatalf("want sanitized generic error body, got %q", got)
	}
}

func TestServe_DefaultHostIsLoopback(t *testing.T) {
	AddCommands(&cobra.Command{Use: "mkit"})
	f := serveCmd.Flags().Lookup("host")
	if f == nil {
		t.Fatal("--host flag not registered")
	}
	if f.DefValue != "127.0.0.1" {
		t.Errorf("default --host: want 127.0.0.1, got %q", f.DefValue)
	}
	if serveCmd.Flags().Lookup("auth-token") == nil {
		t.Error("--auth-token flag not registered")
	}

	srv := newHTTPServer("127.0.0.1:8080", http.NotFoundHandler())
	if srv.Addr != "127.0.0.1:8080" {
		t.Errorf("server addr: got %q", srv.Addr)
	}
	if srv.ReadHeaderTimeout != 5*time.Second || srv.ReadTimeout != 15*time.Second ||
		srv.WriteTimeout != 30*time.Second || srv.IdleTimeout != 60*time.Second {
		t.Errorf("timeouts must be configured (5s/15s/30s/60s), got header=%v read=%v write=%v idle=%v",
			srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout)
	}
}
