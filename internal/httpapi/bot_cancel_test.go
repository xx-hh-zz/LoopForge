package httpapi

import (
	"agentflow/internal/botinteraction"
	"agentflow/internal/domain"
	"context"
	"strings"
	"testing"
	"time"
)

func TestBotCardCanRejectAndCancelApproval(t *testing.T) {
	store, handlers, bot := botFixture(t)
	run := domain.Run{
		ID: "card-cancel-run", Status: "waiting", WorkflowID: "wf",
		ExecutionContext: domain.TelemetryContext{ProjectID: "p"},
		WorkflowSnapshot: domain.WorkflowDefinition{ID: "wf", ProjectID: "p", Nodes: []domain.WorkflowNode{{ID: "gate", Type: "approval", Name: "人工确认", OnRejected: "cancel"}}},
		Nodes:            map[string]*domain.NodeRun{"gate": {NodeID: "gate", Status: "waiting_approval", Attempt: 1}},
	}
	if err := store.PutRun(run); err != nil {
		t.Fatal(err)
	}
	delivery := domain.NotificationDelivery{
		ID: "d-cancel", BotID: bot.ID, ProjectID: "p", RunID: run.ID, NodeID: "gate", EventType: "waiting",
		Attempt: 1, TargetID: "group", TargetType: "group", Status: "sent", CreatedAt: time.Now().UTC(),
	}
	if err := store.CreateNotificationDelivery(delivery); err != nil {
		t.Fatal(err)
	}
	actions := botinteraction.ActionsForDelivery(store, delivery)
	found := false
	for _, action := range actions {
		if action["key"] == "cancel" {
			found = true
		}
	}
	if !found {
		t.Fatal("approval card is missing the terminal rejection action")
	}
	reply, err := handlers.handleBotCardAction(context.Background(), bot, domain.BotInteraction{DeliveryID: delivery.ID, Action: "cancel", SenderID: "bound-member"}, domain.BotConversation{ChatID: "group", ChatType: "group"})
	if err != nil || !strings.Contains(reply, "已拒绝并终止") {
		t.Fatalf("reply=%q err=%v", reply, err)
	}
	updated, _ := store.RunState(run.ID)
	if updated.Status != "cancelled" {
		t.Fatalf("card rejection did not cancel the run: %s", updated.Status)
	}
}
