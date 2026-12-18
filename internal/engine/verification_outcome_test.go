package engine

import (
	"agentflow/internal/domain"
	"errors"
	"os/exec"
	"testing"
)

func TestVerificationExitCode(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 75")
	_, err := cmd.Output()
	code, ok := verificationExitCode(err)
	if !ok || code != 75 {
		t.Fatalf("local exit code = %d, %v; err=%v", code, ok, err)
	}
	for _, tc := range []struct {
		message string
		want    int
	}{
		{"docker exec failed: exit status 75", 75},
		{"runner task failed (exit 75)", 75},
	} {
		code, ok = verificationExitCode(errors.New(tc.message))
		if !ok || code != tc.want {
			t.Errorf("%q: code=%d ok=%v, want %d", tc.message, code, ok, tc.want)
		}
	}
	if _, ok := verificationExitCode(errors.New("network unavailable")); ok {
		t.Fatal("ordinary errors must not acquire an exit code")
	}
}

func TestVerificationFailureActionSeparatesInconclusiveSignal(t *testing.T) {
	gate := domain.VerificationGate{InconclusiveExitCode: 75, OnInconclusive: "human"}
	if got := verificationFailureAction(gate, "loop", errors.New("checks failed (exit 1)")); got != "loop" {
		t.Fatalf("CI failure action = %q, want loop", got)
	}
	if got := verificationFailureAction(gate, "loop", errors.New("monitor timed out (exit 75)")); got != "human" {
		t.Fatalf("inconclusive action = %q, want human", got)
	}
	gate.OnInconclusive = "fail"
	if got := verificationFailureAction(gate, "loop", errors.New("monitor timed out (exit 75)")); got != "fail" {
		t.Fatalf("configured inconclusive action = %q, want fail", got)
	}
}
