package engine

import (
	"agentflow/internal/domain"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
	"path/filepath"
	"testing"
)

func startAgentLoopTest(t *testing.T, agent domain.AgentDefinition) (*Engine, *repo.Store, domain.Run) {
	t.Helper()
	store, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if err := store.PutAgent(agent); err != nil {
		t.Fatal(err)
	}
	workflow := domain.WorkflowDefinition{
		ID: "loop-" + agent.ID, Name: "loop test", SandboxProfileID: repo.TestNativeSandboxID,
		Nodes: []domain.WorkflowNode{{ID: "fix", Name: "fix", Type: "agent", AgentID: agent.ID, ExecutorID: "mock", MaxAttempts: 1}},
	}
	if err := store.PutWorkflow(workflow); err != nil {
		t.Fatal(err)
	}
	engine := New(store, runtime.NewManager(filepath.Join(t.TempDir(), "workspaces")))
	run, err := engine.Start(workflow.ID, "offline mock repair")
	if err != nil {
		t.Fatal(err)
	}
	return engine, store, run
}

func TestAgentLoopStopsAfterThirdSuccessfulRepairIteration(t *testing.T) {
	t.Parallel()
	agent := domain.AgentDefinition{
		ID: "three-iteration-fix", Name: "three iteration fix", ExecutorID: "mock",
		Loop: domain.AgentLoopPolicy{Enabled: true, MaxIterations: 3, ExitCondition: "all_gates_pass", OnExhausted: "fail"},
		Verification: []domain.VerificationGate{{
			ID: "pr-checks", Mode: "command", Required: true, ExecutionScope: domain.ExecutionScopeRun, OnFailure: "loop",
			Commands: []string{`n=$(cat .repair-iteration 2>/dev/null || printf 0); n=$((n+1)); printf '%s' "$n" > .repair-iteration; test "$n" -ge 3`},
		}},
	}
	_, store, run := startAgentLoopTest(t, agent)
	waitFor(t, store, run.ID, "succeeded")
	current, _ := store.Run(run.ID)
	if got := current.Nodes["fix"].Attempt; got != 1 {
		t.Fatalf("node attempts = %d; agent loop must stay in one node attempt", got)
	}
	loops := 0
	for _, event := range current.Telemetry {
		if event.Name == "agent.loop" && event.Phase == "progress" {
			loops++
		}
	}
	if loops != 2 {
		t.Fatalf("self-correction count = %d, want 2 before the third iteration passes", loops)
	}
}

func TestAgentLoopDoesNotRepairOnInconclusiveExternalSignal(t *testing.T) {
	t.Parallel()
	agent := domain.AgentDefinition{
		ID: "inconclusive-checks", Name: "inconclusive checks", ExecutorID: "mock",
		Loop: domain.AgentLoopPolicy{Enabled: true, MaxIterations: 3, ExitCondition: "all_gates_pass", OnExhausted: "fail"},
		Verification: []domain.VerificationGate{{
			ID: "pr-checks", Mode: "command", Required: true, ExecutionScope: domain.ExecutionScopeRun, OnFailure: "loop",
			InconclusiveExitCode: 75, OnInconclusive: "human",
			Commands: []string{`printf monitor-timeout; exit 75`},
		}},
	}
	_, store, run := startAgentLoopTest(t, agent)
	waitFor(t, store, run.ID, "waiting")
	current, _ := store.Run(run.ID)
	node := current.Nodes["fix"]
	if node.Status != "waiting_approval" || node.Attempt != 1 {
		t.Fatalf("node = %+v; external monitor failure must wait after the first check", node)
	}
	for _, event := range current.Telemetry {
		if event.Name == "agent.loop" && event.Phase == "progress" {
			t.Fatalf("inconclusive external signal entered code self-correction: %+v", event)
		}
	}
}
