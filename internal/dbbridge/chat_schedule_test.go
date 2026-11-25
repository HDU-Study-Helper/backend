package dbbridge

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	f "academic/agent/framework"
	"academic/backend/internal/agent"
	"academic/backend/internal/continuation"
	"academic/backend/internal/model"
	"academic/backend/internal/schedule"
)

func TestDefaultChatCreatesScheduleWithoutDispatchOrWorkflow(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	owner := fixtureUser(t, db, "chat-schedule", model.RoleUser).ID
	must(t, db.EnableDefaultRoles(ctx))
	installed, err := db.Agents().ListAgents(ctx, owner, 10, "")
	must(t, err)
	at := slices.IndexFunc(installed, func(a f.AgentInstance) bool { return a.Type == "chat" })
	if at < 0 {
		t.Fatal("default Chat missing")
	}
	chat := installed[at]
	chat.Model = f.ModelConfig{Provider: "chat-test", Model: "fixture"}
	chat, err = db.Agents().PutAgent(ctx, chat)
	must(t, err)
	if !slices.Contains(chat.Permissions, "schedule.write") || !slices.Contains(chat.EnabledTools, "schedule_create") || !slices.Contains(chat.EnabledTools, "schedule_query") || slices.Contains(chat.EnabledTools, "schedule_delete") || slices.Contains(chat.EnabledTools, "schedule_update") {
		t.Fatal("unexpected default Chat grants")
	}
	var savedID string
	rounds := 0
	mock := chatTestModel(func(_ context.Context, r f.ModelRequest) (f.ModelResponse, error) {
		rounds++
		if rounds == 1 {
			for _, name := range []string{"schedule_query", "schedule_create"} {
				if !slices.ContainsFunc(r.Tools, func(x f.ToolSpec) bool { return x.Name == name }) {
					t.Fatal("tool not exposed", name)
				}
			}
			return f.ModelResponse{Message: f.Message{Role: "assistant", ToolCalls: []f.ToolCall{{ID: "create", Type: "function", Function: f.FunctionCall{Name: "schedule_create", Arguments: `{"title":"复习","academic_year":2026,"term":1,"teaching_week":12,"start_time":"2026-11-24T19:00:00+08:00","end_time":"2026-11-24T20:00:00+08:00"}`}}}}, FinishReason: "tool_calls"}, nil
		}
		var res struct {
			OK   bool
			Data model.Schedule
		}
		last := r.Messages[len(r.Messages)-1]
		if last.Role != "tool" || json.Unmarshal([]byte(last.Content), &res) != nil || !res.OK || res.Data.ID == "" || res.Data.UserID != owner {
			t.Fatal("missing owner-scoped create receipt", last)
		}
		savedID = res.Data.ID
		return f.ModelResponse{Message: f.Message{Role: "assistant", Content: `{"text":"日程已添加。","cards":[],"interaction":null}`}, FinishReason: "stop"}, nil
	})
	svc, err := agent.New(agent.Dependencies{Repository: db.Agents(), Providers: map[string]f.ModelProvider{"chat-test": mock}, Schedules: schedule.New(db.Schedules(), nil)})
	must(t, err)
	result, err := svc.Run(continuation.WithSource(ctx, owner, continuation.ChB, "fixture"), owner, f.RunRequest{AgentID: chat.ID, Trigger: f.UserMessage, Input: json.RawMessage(`{"message":"请添加第12教学周周二晚上七点到八点的复习日程"}`)})
	must(t, err)
	saved, err := db.Schedules().Get(ctx, owner, savedID)
	must(t, err)
	record, err := db.Agents().GetRun(ctx, owner, result.RunID)
	must(t, err)
	if rounds != 2 || saved.Source != "AGENT" || saved.Title != "复习" || record.WorkflowID != "" || len(record.ToolExecutions) != 1 || record.ToolExecutions[0].Name != "schedule_create" {
		t.Fatal("direct create path not used", rounds, record.ToolExecutions)
	}
}
