package chatapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	f "academic/agent/framework"
	"academic/backend/internal/httpkit"
	"academic/backend/internal/model"
)

func TestTraceHubLifecycleAndLabels(t *testing.T) {
	hub := &traceHub{threads: map[string]*threadTraceState{}}
	hub.start("u1", "th1", "turn-1")
	hub.record("u1", "th1", f.RunTraceEvent{RunID: "r1", AgentType: "chat", Stage: "model", ModelCalls: 1, At: time.Now().UTC()})
	hub.record("u1", "th1", f.RunTraceEvent{RunID: "r1", AgentType: "chat", Stage: "tool public_todo_list", ModelCalls: 1, ToolCalls: 1, At: time.Now().UTC()})
	hub.record("u1", "th1", f.RunTraceEvent{RunID: "r2", AgentType: "worker", WorkflowName: "工科数分", Stage: "tool data_query", ModelCalls: 1, ToolCalls: 1, At: time.Now().UTC()})

	active, hist := hub.snapshot("u1", "th1")
	if active == nil || !active.Active || len(active.Steps) != 3 || hist != nil {
		t.Fatalf("unexpected active snapshot: active=%+v hist=%+v", active, hist)
	}
	if !strings.Contains(active.Steps[1].Label, "查询公开待办") || !strings.Contains(active.Steps[2].Label, "工科数分") {
		t.Fatalf("unexpected formatted labels: %+v", active.Steps)
	}
	// Cross-user isolation check
	otherActive, otherHist := hub.snapshot("u2", "th1")
	if otherActive != nil || otherHist != nil {
		t.Fatalf("trace leaked across users: %+v %+v", otherActive, otherHist)
	}

	done := hub.finish("u1", "th1", "turn-1")
	if done == nil || done.Active || len(done.Steps) != 3 {
		t.Fatalf("unexpected finished trace: %+v", done)
	}
	active, hist = hub.snapshot("u1", "th1")
	if active != nil || len(hist) != 1 || len(hist["turn-1"].Steps) != 3 {
		t.Fatalf("unexpected post-finish snapshot: active=%+v hist=%+v", active, hist)
	}
}

type fakeTodoCompleter struct {
	model.ActionRepository
	owner, id string
}

func (c *fakeTodoCompleter) CompleteOwnerTodo(_ context.Context, owner, id string) (model.PublicAction, error) {
	c.owner, c.id = owner, id
	return model.PublicAction{ID: id, Kind: "todo", Status: "complete"}, nil
}

func TestCompleteOwnerTodoRoute(t *testing.T) {
	comp := &fakeTodoCompleter{}
	handler := (API{Actions: comp}).Routes()
	req := httptest.NewRequest(http.MethodPost, "/todos/todo-42/complete", nil)
	req = req.WithContext(httpkit.WithUser(req.Context(), model.User{ID: "owner-1", Username: "stu", Role: model.RoleUser}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if comp.owner != "owner-1" || comp.id != "todo-42" {
		t.Fatalf("unexpected completer args: %q %q", comp.owner, comp.id)
	}
	var out model.PublicAction
	if json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Status != "complete" {
		t.Fatalf("unexpected response body: %s", rec.Body.String())
	}
}
