package domain

import (
	"strings"
	"testing"
)

func TestValidateVerificationGateInconclusivePolicy(t *testing.T) {
	valid := VerificationGate{
		ID: "pr-checks", Mode: "command", Commands: []string{"true"}, ExecutionScope: ExecutionScopeRun,
		InconclusiveExitCode: 75, OnInconclusive: "human",
	}
	if err := ValidateVerificationGate(valid); err != nil {
		t.Fatalf("valid inconclusive policy: %v", err)
	}
	invalid := valid
	invalid.OnInconclusive = "loop"
	if err := ValidateVerificationGate(invalid); err == nil || !strings.Contains(err.Error(), "onInconclusive") {
		t.Fatalf("loop would misclassify an external outage as a code failure: %v", err)
	}
	invalid = valid
	invalid.InconclusiveExitCode = 0
	if err := ValidateVerificationGate(invalid); err == nil || !strings.Contains(err.Error(), "inconclusiveExitCode") {
		t.Fatalf("policy without an exit code must be rejected: %v", err)
	}
	invalid = valid
	invalid.InconclusiveExitCode = 256
	if err := ValidateVerificationGate(invalid); err == nil {
		t.Fatal("out-of-range exit code must be rejected")
	}
}
