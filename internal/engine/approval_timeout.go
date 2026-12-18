package engine

import (
	"log"
	"strings"
	"time"
)

func (e *Engine) approvalTimeoutLoop(done <-chan struct{}) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case now := <-ticker.C:
			e.processApprovalTimeouts(now.UTC())
		}
	}
}

// processApprovalTimeouts reconciles durable deadlines on both running and
// waiting Runs. A running sibling must not delay an approval's deadline, and
// the attempt/revision fences make concurrent instances safe.
func (e *Engine) processApprovalTimeouts(now time.Time) {
	for _, run := range e.repo.Runs() {
		if (run.Status != "waiting" && run.Status != "running") || run.PauseRequested || run.CancelRequested {
			continue
		}
		for _, definition := range run.WorkflowSnapshot.Nodes {
			if definition.Type != "approval" || definition.ApprovalTimeoutSeconds <= 0 {
				continue
			}
			node := run.Nodes[definition.ID]
			if node == nil || node.Status != "waiting_approval" || node.ApprovalDeadline.IsZero() || now.Before(node.ApprovalDeadline) {
				continue
			}
			expected := NodeExpectation{NodeID: definition.ID, Status: node.Status, Attempt: node.Attempt, ReworkCount: node.ReworkCount}
			var err error
			if definition.ApprovalTimeoutAction == "cancel" {
				_, err = e.cancelRejectedApproval(run.ID, definition.ID, "审批超时，已按节点策略拒绝并终止", true, expected)
			} else {
				err = e.approve(run.ID, definition.ID, "审批超时，按节点策略自动同意", true, expected)
			}
			if err != nil && !strings.Contains(err.Error(), "状态已变化") {
				log.Printf("approval timeout run=%s node=%s: %v", run.ID, definition.ID, err)
			}
		}
	}
}
