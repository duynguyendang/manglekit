package testcmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/duynguyendang/manglekit/cmd/mkit/commands/exitcode"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const samplePolicy = `
Decl amount(Req, Val).
Decl manager_approval(Req, Mgr).
Decl has_approval(Req).

has_approval(Req) :- manager_approval(Req, _).

halt("Req", "high_value_refund_requires_manager", "T1") :-
    action_operation("Req", "refund"),
    amount("Req", Amount),
    :gt(Amount, 1000),
    !has_approval("Req").
`

const sampleYAMLSuite = `
policy: "policy.mg"
tests:
  - name: "disallow refund over 1000 without manager approval"
    action: "refund"
    facts:
      - 'amount("Req", 1500).'
    expect: "halt"
    expected_reason: "high_value_refund_requires_manager"
    expected_tier: "T1"

  - name: "allow refund over 1000 with manager approval"
    action: "refund"
    facts:
      - 'amount("Req", 1500).'
      - 'manager_approval("Req", "alice").'
    expect: "allow"

  - name: "allow refund under threshold without approval"
    action: "refund"
    facts:
      - 'amount("Req", 500).'
    expect: "allow"
`

const failingYAMLSuite = `
policy: "policy.mg"
tests:
  - name: "this test is expected to fail"
    action: "refund"
    facts:
      - 'amount("Req", 1500).'
    expect: "allow"
`

func setupFixture(t *testing.T, policy, suite string) string {
	t.Helper()
	dir := t.TempDir()
	policyPath := filepath.Join(dir, "policy.mg")
	suitePath := filepath.Join(dir, "tests.yaml")

	require.NoError(t, os.WriteFile(policyPath, []byte(policy), 0o600))
	require.NoError(t, os.WriteFile(suitePath, []byte(suite), 0o600))
	return suitePath
}

func TestMkitTest_AllPassing(t *testing.T) {
	suitePath := setupFixture(t, samplePolicy, sampleYAMLSuite)

	var stdout, stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	err := RunTests(context.Background(), suitePath, "", false, "text", cmd)
	require.NoError(t, err)

	outStr := stdout.String()
	assert.Contains(t, outStr, "=== RUN   disallow refund over 1000 without manager approval")
	assert.Contains(t, outStr, "--- PASS: disallow refund over 1000 without manager approval")
	assert.Contains(t, outStr, "=== RUN   allow refund over 1000 with manager approval")
	assert.Contains(t, outStr, "--- PASS: allow refund over 1000 with manager approval")
	assert.Contains(t, outStr, "PASS: 3/3 tests passed")
}

func TestMkitTest_VerboseProofTree(t *testing.T) {
	suitePath := setupFixture(t, samplePolicy, sampleYAMLSuite)

	var stdout, stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	err := RunTests(context.Background(), suitePath, "", true, "text", cmd)
	require.NoError(t, err)

	outStr := stdout.String()
	assert.Contains(t, outStr, "proof tree:")
	assert.Contains(t, outStr, "1500 > 1000")
}

func TestMkitTest_FailingAssertion(t *testing.T) {
	suitePath := setupFixture(t, samplePolicy, failingYAMLSuite)

	var stdout, stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	err := RunTests(context.Background(), suitePath, "", false, "text", cmd)
	require.Error(t, err)

	assert.Equal(t, exitcode.PolicyDeny, exitcode.CodeFor(err))

	errStr := stderr.String()
	assert.Contains(t, errStr, "--- FAIL: this test is expected to fail")
	assert.Contains(t, errStr, "expected allow, but halt rule derived")
	assert.Contains(t, errStr, "FAIL: 1/1 tests failed")
}

func TestMkitTest_JSONOutput(t *testing.T) {
	suitePath := setupFixture(t, samplePolicy, sampleYAMLSuite)

	var stdout, stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	err := RunTests(context.Background(), suitePath, "", false, "json", cmd)
	require.NoError(t, err)

	outStr := stdout.String()
	assert.Contains(t, outStr, `"total": 3`)
	assert.Contains(t, outStr, `"passed": 3`)
	assert.Contains(t, outStr, `"failed": 0`)
}

func TestMkitTest_MissingPolicyErrors(t *testing.T) {
	dir := t.TempDir()
	suitePath := filepath.Join(dir, "no_policy.yaml")
	require.NoError(t, os.WriteFile(suitePath, []byte(`tests: [{name: "test", expect: "allow"}]`), 0o600))

	cmd := &cobra.Command{}
	err := RunTests(context.Background(), suitePath, "", false, "text", cmd)
	require.Error(t, err)
	assert.Equal(t, exitcode.Usage, exitcode.CodeFor(err))
}

// README documents expect_halt / expect_tier / expect_reason_contains.
// Those fixture fields must be honored (not ignored and treated as allow).
const readmeStyleSuite = `
policy: "policy.mg"
tests:
  - name: "unapproved refund over limit is halted"
    action: "refund"
    facts:
      - 'amount("Req", 1500)'
    expect_halt: true
    expect_tier: "T1"
    expect_reason_contains: "high_value_refund_requires_manager"

  - name: "approved refund is allowed"
    action: "refund"
    facts:
      - 'amount("Req", 1500)'
      - 'manager_approval("Req", "alice")'
    expect_halt: false
`

func TestMkitTest_ReadmeFixtureSyntaxHonored(t *testing.T) {
	suitePath := setupFixture(t, samplePolicy, readmeStyleSuite)

	var stdout, stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	err := RunTests(context.Background(), suitePath, "", false, "text", cmd)
	require.NoError(t, err, "stderr: %s", stderr.String())
	assert.Contains(t, stdout.String(), "PASS: 2/2 tests passed")
}

// A README-style expect_halt: true fixture whose rule never fires must FAIL;
// previously expect_halt was ignored, expect defaulted to allow, and the
// broken fixture passed silently.
func TestMkitTest_ExpectHaltNoMatchFails(t *testing.T) {
	suite := `
policy: "policy.mg"
tests:
  - name: "expected block but no rule matched"
    action: "refund"
    facts:
      - 'amount("Req", 500)'
    expect_halt: true
    expect_tier: "T1"
`
	suitePath := setupFixture(t, samplePolicy, suite)

	var stdout, stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	err := RunTests(context.Background(), suitePath, "", false, "text", cmd)
	require.Error(t, err)
	assert.Equal(t, exitcode.PolicyDeny, exitcode.CodeFor(err))
	assert.Contains(t, stderr.String(), "expected halt rule to fire, but query produced no derivations")
	assert.Contains(t, stderr.String(), "FAIL: 1/1 tests failed")
}

func TestMkitTest_ExpectTierMismatchFails(t *testing.T) {
	suite := `
policy: "policy.mg"
tests:
  - name: "wrong tier"
    action: "refund"
    facts:
      - 'amount("Req", 1500)'
    expect_halt: true
    expect_tier: "T3"
`
	suitePath := setupFixture(t, samplePolicy, suite)

	var stdout, stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	err := RunTests(context.Background(), suitePath, "", false, "text", cmd)
	require.Error(t, err)
	assert.Contains(t, stderr.String(), `expected tier "T3" not found in derivations`)
}

func TestMkitTest_MissingOrInvalidAssertionFails(t *testing.T) {
	for name, suite := range map[string]string{
		"missing": `
policy: "policy.mg"
tests:
  - name: "no assertion"
    action: "refund"
    facts:
      - 'amount("Req", 500)'
`,
		"invalid": `
policy: "policy.mg"
tests:
  - name: "bad expect value"
    action: "refund"
    facts:
      - 'amount("Req", 500)'
    expect: "blocked"
`,
		"conflicting": `
policy: "policy.mg"
tests:
  - name: "conflict"
    action: "refund"
    facts:
      - 'amount("Req", 500)'
    expect: "allow"
    expect_halt: true
`,
	} {
		t.Run(name, func(t *testing.T) {
			suitePath := setupFixture(t, samplePolicy, suite)

			var stdout, stderr bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)

			err := RunTests(context.Background(), suitePath, "", false, "text", cmd)
			require.Error(t, err)
			assert.Equal(t, exitcode.PolicyDeny, exitcode.CodeFor(err))
			assert.Contains(t, stderr.String(), "FAIL: 1/1 tests failed")
		})
	}
}
