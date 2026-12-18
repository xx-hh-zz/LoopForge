package engine

import (
	"agentflow/internal/domain"
	"agentflow/internal/repo"
	"testing"
)

func TestFinalizerRunsAfterFailureAndUnreachablePending(t *testing.T) {
	t.Parallel()
	workflow := domain.WorkflowDefinition{ID: "always-after-failure", Name: "always after failure", SandboxProfileID: repo.TestNativeSandboxID,
		Nodes: []domain.WorkflowNode{
			scriptNode("start", "exit 1"),
			scriptNode("ordinary", "true"),
			{ID: "notify", Name: "notify", Type: "script", ScriptLanguage: "shell", Script: "printf notified > final.txt", MaxAttempts: 1, RunPolicy: "always"},
		},
		Edges: []domain.WorkflowEdge{edge("start", "ordinary"), edge("ordinary", "notify")},
	}
	engine, store := parallelTestEngine(t, workflow)
	run, err := engine.Start(workflow.ID, "offline finalizer test")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, store, run.ID, "failed")
	current, _ := store.Run(run.ID)
	if current.Nodes["notify"].Status != "succeeded" {
		t.Fatalf("finalizer did not run after failure: %+v", current.Nodes["notify"])
	}
	if current.Nodes["ordinary"].Status != "pending" {
		t.Fatalf("unreachable ordinary node must stay pending: %+v", current.Nodes["ordinary"])
	}
	if current.Status != "failed" {
		t.Fatalf("successful notification must not hide the original failure: %s", current.Status)
	}
}

func TestFinalizerSuccessPathAndApprovalBarrier(t *testing.T) {
	t.Parallel()
	workflow := domain.WorkflowDefinition{ID: "always-after-approval", Name: "always after approval", SandboxProfileID: repo.TestNativeSandboxID,
		Nodes: []domain.WorkflowNode{
			scriptNode("start", "true"),
			{ID: "gate", Name: "gate", Type: "approval", MaxAttempts: 1},
			{ID: "notify", Name: "notify", Type: "script", ScriptLanguage: "shell", Script: "true", MaxAttempts: 1, RunPolicy: "always"},
		},
		Edges: []domain.WorkflowEdge{edge("start", "gate"), edge("gate", "notify")},
	}
	engine, store := parallelTestEngine(t, workflow)
	run, err := engine.Start(workflow.ID, "offline finalizer test")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, store, run.ID, "waiting")
	current, _ := store.Run(run.ID)
	if current.Nodes["notify"].Status != "pending" {
		t.Fatal("finalizer ran while a human decision was still pending")
	}
	if err := engine.Approve(run.ID, "gate", "offline approval"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, store, run.ID, "succeeded")
	current, _ = store.Run(run.ID)
	if current.Nodes["notify"].Status != "succeeded" {
		t.Fatalf("finalizer did not complete the success path: %+v", current.Nodes["notify"])
	}
}

func TestRecoveryDoesNotSettleBeforePendingFinalizer(t *testing.T) {
	t.Parallel()
	workflow := domain.WorkflowDefinition{ID: "recovery-finalizer", Name: "recovery finalizer", SandboxProfileID: repo.TestNativeSandboxID,
		Nodes: []domain.WorkflowNode{
			scriptNode("start", "exit 1"),
			{ID: "notify", Name: "notify", Type: "script", ScriptLanguage: "shell", Script: "true", MaxAttempts: 1, RunPolicy: "always"},
		},
		Edges: []domain.WorkflowEdge{edge("start", "notify")},
	}
	run := domain.Run{ID: "recovery-finalizer-run", WorkflowSnapshot: workflow, Status: "running", Nodes: map[string]*domain.NodeRun{
		"start":  {NodeID: "start", Status: "failed"},
		"notify": {NodeID: "notify", Status: "pending"},
	}}
	if _, _, _, done := settleStatusForCompletedGraph(workflow, run); done {
		t.Fatal("recovery settled a failed Run before its finalizer ran")
	}
	ready := readyNodes(workflow, run)
	if len(ready) != 1 || ready[0].ID != "notify" {
		t.Fatalf("ready finalizers = %+v", ready)
	}
}

func TestFinalizerCanRetryAfterNotificationFailure(t *testing.T) {
	t.Parallel()
	workflow := domain.WorkflowDefinition{ID: "retry-finalizer", Name: "retry finalizer", SandboxProfileID: repo.TestNativeSandboxID,
		Nodes: []domain.WorkflowNode{
			scriptNode("start", "exit 1"),
			{ID: "notify", Name: "notify", Type: "script", ScriptLanguage: "shell", Script: `n=$(cat .notify-attempt 2>/dev/null || printf 0); n=$((n+1)); printf '%s' "$n" > .notify-attempt; test "$n" -ge 2`, MaxAttempts: 1, RunPolicy: "always"},
		},
		Edges: []domain.WorkflowEdge{edge("start", "notify")},
	}
	engine, store := parallelTestEngine(t, workflow)
	run, err := engine.Start(workflow.ID, "offline finalizer retry")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, store, run.ID, "failed")
	if err := engine.Retry(run.ID, "notify", "retry failed notification", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, store, run.ID, "failed")
	current, _ := store.Run(run.ID)
	if current.Nodes["notify"].Status != "succeeded" || current.Nodes["notify"].Attempt != 2 {
		t.Fatalf("finalizer retry did not complete: %+v", current.Nodes["notify"])
	}
	if current.Status != "failed" {
		t.Fatalf("retrying the notifier must not hide the original failure: %s", current.Status)
	}
}

func TestSkippedUpstreamDoesNotSuppressFinalizer(t *testing.T) {
	t.Parallel()
	workflow := domain.WorkflowDefinition{ID: "skip-finalizer", Name: "skip finalizer", SandboxProfileID: repo.TestNativeSandboxID,
		Nodes: []domain.WorkflowNode{
			scriptNode("start", "true"),
			{ID: "notify", Name: "notify", Type: "script", ScriptLanguage: "shell", Script: "true", MaxAttempts: 1, RunPolicy: "always"},
		},
		Edges: []domain.WorkflowEdge{edge("start", "notify")},
	}
	run := domain.Run{WorkflowSnapshot: workflow, Nodes: map[string]*domain.NodeRun{
		"start":  {NodeID: "start", Status: "skipped", SkipReason: "not applicable"},
		"notify": {NodeID: "notify", Status: "pending"},
	}}
	propagateSkipped(workflow, &run)
	if run.Nodes["notify"].Status != "pending" {
		t.Fatalf("always finalizer was incorrectly skipped: %+v", run.Nodes["notify"])
	}
	if ready := readyNodes(workflow, run); len(ready) != 1 || ready[0].ID != "notify" {
		t.Fatalf("finalizer should still run after an upstream skip: %+v", ready)
	}
}

func TestFailedFinalizerDoesNotBlockNextFinalizer(t *testing.T) {
	t.Parallel()
	workflow := domain.WorkflowDefinition{ID: "finalizer-chain", Name: "finalizer chain", SandboxProfileID: repo.TestNativeSandboxID,
		Nodes: []domain.WorkflowNode{
			scriptNode("start", "true"),
			{ID: "first", Name: "first", Type: "script", ScriptLanguage: "shell", Script: "exit 1", MaxAttempts: 1, RunPolicy: "always"},
			{ID: "second", Name: "second", Type: "script", ScriptLanguage: "shell", Script: "true", MaxAttempts: 1, RunPolicy: "always"},
		},
		Edges: []domain.WorkflowEdge{edge("start", "first"), edge("first", "second")},
	}
	engine, store := parallelTestEngine(t, workflow)
	run, err := engine.Start(workflow.ID, "offline finalizer chain")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, store, run.ID, "failed")
	current, _ := store.Run(run.ID)
	if current.Nodes["first"].Status != "failed" || current.Nodes["second"].Status != "succeeded" {
		t.Fatalf("finalizer chain did not finish after the first failure: first=%+v second=%+v", current.Nodes["first"], current.Nodes["second"])
	}
}

func TestFinalizerCannotBridgeFailureToOrdinaryNode(t *testing.T) {
	t.Parallel()
	workflow := domain.WorkflowDefinition{ID: "invalid-finalizer", Name: "invalid finalizer", SandboxProfileID: repo.TestNativeSandboxID,
		Nodes: []domain.WorkflowNode{
			scriptNode("start", "true"),
			{ID: "notify", Name: "notify", Type: "script", ScriptLanguage: "shell", Script: "true", MaxAttempts: 1, RunPolicy: "always"},
			scriptNode("ordinary", "true"),
		},
		Edges: []domain.WorkflowEdge{edge("start", "notify"), edge("notify", "ordinary")},
	}
	if err := validate(workflow); err == nil {
		t.Fatal("a finalizer must not bridge a failed upstream into ordinary work")
	}
}
