package engine

import (
	"agentflow/internal/domain"
	"agentflow/internal/repo"
	"strings"
	"testing"
	"time"
)

func approvalTimeoutWorkflow(id, action string) domain.WorkflowDefinition {
	return domain.WorkflowDefinition{ID: id, Name: id, SandboxProfileID: repo.TestNativeSandboxID,
		Nodes: []domain.WorkflowNode{
			scriptNode("start", "true"),
			{ID: "gate", Name: "gate", Type: "approval", MaxAttempts: 1, ApprovalTimeoutSeconds: 300, ApprovalTimeoutAction: action, OnRejected: "cancel"},
			scriptNode("after", "true"),
		},
		Edges: []domain.WorkflowEdge{edge("start", "gate"), edge("gate", "after")},
	}
}

func TestApprovalTimeoutAutomaticallyApproves(t *testing.T) {
	t.Parallel()
	workflow := approvalTimeoutWorkflow("timeout-auto-approve", "approve")
	engine, store := parallelTestEngine(t, workflow)
	run, err := engine.Start(workflow.ID, "offline timeout test")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, store, run.ID, "waiting")
	current, _ := store.Run(run.ID)
	deadline := current.Nodes["gate"].ApprovalDeadline
	if deadline.IsZero() {
		t.Fatal("approval deadline was not persisted")
	}
	engine.processApprovalTimeouts(deadline.Add(time.Second))
	waitFor(t, store, run.ID, "succeeded")
	current, _ = store.Run(run.ID)
	if current.Nodes["gate"].Status != "succeeded" || current.Nodes["after"].Status != "succeeded" {
		t.Fatalf("timeout approval did not continue the graph: gate=%+v after=%+v", current.Nodes["gate"], current.Nodes["after"])
	}
	found := false
	for _, event := range current.Events {
		if event.NodeID == "gate" && event.Type == "gate.timeout_approved" {
			found = true
		}
	}
	if !found {
		t.Fatal("automatic approval must have distinct timeout audit evidence")
	}
}

func TestApprovalTimeoutCancelsWhenConfigured(t *testing.T) {
	t.Parallel()
	workflow := approvalTimeoutWorkflow("timeout-cancel", "cancel")
	engine, store := parallelTestEngine(t, workflow)
	run, err := engine.Start(workflow.ID, "offline timeout test")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, store, run.ID, "waiting")
	current, _ := store.Run(run.ID)
	engine.processApprovalTimeouts(current.Nodes["gate"].ApprovalDeadline.Add(time.Second))
	waitFor(t, store, run.ID, "cancelled")
	current, _ = store.Run(run.ID)
	if current.Nodes["after"].Status != "pending" {
		t.Fatalf("rejected timeout must not continue downstream: %+v", current.Nodes["after"])
	}
}

func TestManualApprovalRejectionUsesOrdinaryCancellation(t *testing.T) {
	t.Parallel()
	workflow := approvalTimeoutWorkflow("manual-reject-cancel", "approve")
	workflow.Nodes[1].ApprovalTimeoutSeconds = 0
	workflow.Nodes[1].ApprovalTimeoutAction = ""
	engine, store := parallelTestEngine(t, workflow)
	run, err := engine.Start(workflow.ID, "offline rejection test")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, store, run.ID, "waiting")
	current, _ := store.Run(run.ID)
	node := current.Nodes["gate"]
	handled, err := engine.CancelRejectedApproval(run.ID, "gate", "offline user rejected", NodeExpectation{NodeID: "gate", Status: node.Status, Attempt: node.Attempt, ReworkCount: node.ReworkCount})
	if err != nil || !handled {
		t.Fatalf("cancel approval handled=%v err=%v", handled, err)
	}
	waitFor(t, store, run.ID, "cancelled")
	current, _ = store.Run(run.ID)
	found := false
	for _, artifact := range current.Artifacts {
		if artifact.NodeID == "gate" && artifact.Name == "decision" && strings.Contains(artifact.Content, "offline user rejected") {
			found = true
		}
	}
	if !found {
		t.Fatal("terminal rejection must retain its decision artifact")
	}
}

func TestApprovalPolicyValidation(t *testing.T) {
	t.Parallel()
	base := approvalTimeoutWorkflow("approval-validation", "approve")
	cases := []struct {
		name   string
		mutate func(*domain.WorkflowDefinition)
	}{
		{"negative timeout", func(wf *domain.WorkflowDefinition) { wf.Nodes[1].ApprovalTimeoutSeconds = -1 }},
		{"cancel requires terminal rejection", func(wf *domain.WorkflowDefinition) {
			wf.Nodes[1].ApprovalTimeoutAction = "cancel"
			wf.Nodes[1].OnRejected = ""
		}},
		{"approval fields on agent", func(wf *domain.WorkflowDefinition) {
			wf.Nodes[0].Type = "agent"
			wf.Nodes[0].ApprovalTimeoutSeconds = 1
		}},
		{"reject and cancel conflict", func(wf *domain.WorkflowDefinition) { wf.Nodes[1].RejectTo = "start" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workflow := base
			workflow.Nodes = append([]domain.WorkflowNode(nil), base.Nodes...)
			tc.mutate(&workflow)
			if err := validate(workflow); err == nil {
				t.Fatal("invalid approval policy was accepted")
			}
		})
	}
}

func TestManualApprovalRejectionWhileSiblingRuns(t *testing.T) {
	t.Parallel()
	workflow := approvalTimeoutWorkflow("manual-reject-running-sibling", "approve")
	workflow.Nodes[1].ApprovalTimeoutSeconds = 0
	workflow.Nodes[1].ApprovalTimeoutAction = ""
	workflow.Nodes = append(workflow.Nodes, scriptNode("slow", "sleep 2"))
	workflow.Edges = append(workflow.Edges, edge("start", "slow"))
	engine, store := parallelTestEngine(t, workflow)
	run, err := engine.Start(workflow.ID, "offline running rejection")
	if err != nil {
		t.Fatal(err)
	}
	mid := waitRun(t, store, run.ID, 30*time.Second, func(r domain.Run) bool {
		return r.Nodes["gate"] != nil && r.Nodes["gate"].Status == "waiting_approval" && r.Nodes["slow"] != nil && r.Nodes["slow"].Status == "running"
	})
	node := mid.Nodes["gate"]
	handled, err := engine.CancelRejectedApproval(run.ID, "gate", "reject while sibling runs", NodeExpectation{NodeID: "gate", Status: node.Status, Attempt: node.Attempt, ReworkCount: node.ReworkCount})
	if err != nil || !handled {
		t.Fatalf("cancel approval handled=%v err=%v", handled, err)
	}
	waitFor(t, store, run.ID, "cancelled")
	current, _ := store.Run(run.ID)
	if current.Nodes["after"].Status != "pending" {
		t.Fatalf("rejected approval continued its ordinary downstream: %+v", current.Nodes["after"])
	}
}

func TestApprovalTimeoutRunsWhileSiblingIsStillRunning(t *testing.T) {
	t.Parallel()
	workflow := approvalTimeoutWorkflow("timeout-running-sibling", "approve")
	workflow.Nodes = append(workflow.Nodes, scriptNode("slow", "sleep 2"))
	workflow.Edges = append(workflow.Edges, edge("start", "slow"))
	engine, store := parallelTestEngine(t, workflow)
	run, err := engine.Start(workflow.ID, "offline sibling timeout test")
	if err != nil {
		t.Fatal(err)
	}
	mid := waitRun(t, store, run.ID, 30*time.Second, func(r domain.Run) bool {
		return r.Nodes["gate"] != nil && r.Nodes["gate"].Status == "waiting_approval" && r.Nodes["slow"] != nil && r.Nodes["slow"].Status == "running"
	})
	if mid.Status != "running" {
		t.Fatalf("fixture expected a running sibling: %s", mid.Status)
	}
	engine.processApprovalTimeouts(mid.Nodes["gate"].ApprovalDeadline.Add(time.Second))
	waitFor(t, store, run.ID, "succeeded")
}
