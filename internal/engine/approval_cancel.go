package engine

import (
	"agentflow/internal/domain"
	"fmt"
	"strings"
	"time"
)

func (e *Engine) CancelRejectedApproval(runID, nodeID, reason string, expected ...NodeExpectation) (bool, error) {
	return e.cancelRejectedApproval(runID, nodeID, reason, false, expected...)
}

// cancelRejectedApproval records a terminal approval decision, then reuses the
// ordinary Cancel path for siblings, child Runs, Runner tasks and workspace
// cleanup. The guarded write sets CancelRequested before Cancel is called;
// Approve refuses to clear a cancellation that is already in progress.
func (e *Engine) cancelRejectedApproval(runID, nodeID, reason string, timeout bool, expected ...NodeExpectation) (bool, error) {
	r, ok := e.repo.RunState(runID)
	if !ok {
		return true, fmt.Errorf("run not found")
	}
	definition, found := workflowNodeDefinition(r.WorkflowSnapshot, nodeID)
	if !found || definition.Type != "approval" {
		return false, nil
	}
	if timeout {
		if definition.ApprovalTimeoutAction != "cancel" {
			return false, nil
		}
	} else if definition.OnRejected != "cancel" {
		return false, nil
	}

	e.stateMu.Lock()
	r, ok = e.repo.RunState(runID)
	if !ok {
		e.stateMu.Unlock()
		return true, fmt.Errorf("run not found")
	}
	if err := checkNodeExpectation(r, expected); err != nil {
		e.stateMu.Unlock()
		return true, err
	}
	n := r.Nodes[nodeID]
	if n == nil || n.Status != "waiting_approval" || domain.TerminalRunStatus(r.Status) {
		e.stateMu.Unlock()
		return true, fmt.Errorf("node is not waiting for approval")
	}
	if strings.TrimSpace(reason) == "" {
		reason = "人工拒绝，终止流程"
	}
	n.Activity = reason
	n.ApprovalDeadline = time.Time{}
	note := recordHumanContext(&r, nodeID, reason, "")
	decision := "# Approval\n\nRejected; the workflow will be cancelled.\n"
	if note != "" {
		decision += "\n" + note + "\n"
	}
	appendArtifact(&r, nodeID, n.Attempt, "decision", "decision.md", "text/markdown", []byte(decision))
	eventType := "gate.rejected"
	if timeout {
		eventType = "gate.timeout_cancelled"
	}
	e.event(&r, nodeID, eventType, reason)
	appendControlTelemetry(&r, nodeID, eventType, reason)
	r.CancelRequested = true
	r.PauseRequested = false
	// RunsRepo decision writes clear control flags when the header is running
	// (for example while a sibling is still executing). Park the header first so
	// the guarded write preserves CancelRequested; the ordinary Cancel path
	// below still performs all process/child cancellation.
	r.Status = "waiting"
	var err error
	if len(expected) > 0 {
		err = e.repo.PutRunAtRevision(r, r.Revision)
	} else {
		err = e.repo.PutRun(r)
	}
	e.stateMu.Unlock()
	if err != nil {
		return true, err
	}
	e.publish(runID)
	return true, e.Cancel(runID)
}

func workflowNodeDefinition(wf domain.WorkflowDefinition, nodeID string) (domain.WorkflowNode, bool) {
	for _, node := range wf.Nodes {
		if node.ID == nodeID {
			return node, true
		}
	}
	return domain.WorkflowNode{}, false
}
