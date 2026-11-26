package runcontrol

import (
	"context"
	"encoding/json"
	"testing"

	f "academic/agent/framework"
	"academic/backend/internal/model"
)

func TestMOOCDirectoryReachesWorkerWithOriginalEvidence(t *testing.T) {
	svc, repo, store, _, _ := newItemsIntegration(t, "")
	batch := groupedTestBatch(6)
	batch.Source = "mooc"
	for i := range batch.Changes {
		batch.Changes[i].Source = "mooc"
		batch.Changes[i].Before = nil
	}
	a, b, reissued, moved, delta, notice := &batch.Changes[0], &batch.Changes[1], &batch.Changes[2], &batch.Changes[3], &batch.Changes[4], &batch.Changes[5]
	a.After = json.RawMessage(`{"title":"Video","fields":{"sourceTermId":"source-a","chapterId":9007199254740993,"lessonId":"l1","unitId":"u1","completePercent":0}}`)
	b.After = json.RawMessage(`{"title":"Document","fields":{"sourceTermId":"source-a","chapterId":9007199254740993,"lessonId":"l1","unitId":"u2"}}`)
	reissued.After = json.RawMessage(`{"title":"Video in another term","fields":{"sourceTermId":"source-b","chapterId":9007199254740993,"lessonId":"l1","unitId":"u1"}}`)
	moved.Before = b.After
	moved.After = json.RawMessage(`{"title":"Moved document","fields":{"sourceTermId":"source-a","chapterId":9007199254740993,"lessonId":"l2","unitId":"u2"}}`)
	delta.Resource = model.MOOCProgressDeltaResource
	delta.After = json.RawMessage(`{"title":"Progress","changed_nodes":3,"remaining_nodes":1,"examples":[{"node_ref":"sample","changes":{"completePercent":{"before":0,"after":30}},"fields":{"sourceTermId":"source-a","chapterId":9007199254740993,"lessonId":"l1","unitId":"u1"}},{"node_ref":"unknown-location","changes":{"viewStatus":{"before":0,"after":1}}}]}`)
	notice.Resource = "notice"
	notice.After = json.RawMessage(`{"title":"Course notice","content":"Original notice"}`)
	workflow := f.Workflow{ID: "wf-mooc", OwnerID: batch.OwnerID, CreatedBy: "learner", Name: "MOOC", Status: "active", Version: 1, Definition: json.RawMessage(`{"entity":{"kind":"course","id":"mooc-fixture","name":"MOOC"}}`)}
	repo.workflows[workflow.ID] = workflow
	workerCalls := 0
	svc.Agents.Runtime.Providers["worker"] = itemsIntegrationModel(func(_ context.Context, req f.ModelRequest) (f.ModelResponse, error) {
		workerCalls++
		var ctx struct{ Event map[string]json.RawMessage }
		if err := json.Unmarshal(itemsUserInput(t, req)["context"], &ctx); err != nil {
			t.Fatal(err)
		}
		var tree []*moocDirectoryNode
		if err := json.Unmarshal(ctx.Event["course_directory"], &tree); err != nil || len(tree) != 2 {
			t.Fatalf("missing separate source terms: %v %s", err, ctx.Event["course_directory"])
		}
		if tree[0].ID != "source-a" || tree[1].ID != "source-b" || len(tree[0].Children) != 1 || tree[0].Children[0].ID != "9007199254740993" {
			t.Fatal("directory lost native identity or merged source terms")
		}
		chapter := tree[0].Children[0]
		if len(chapter.Children) != 1 || len(chapter.Children[0].Children) != 2 {
			t.Fatal("chapter and lesson were not shared by both nodes")
		}
		first := chapter.Children[0].Children[0]
		if first.ID != "u1" || len(first.Changes) != 1 || first.Changes[0].ID != a.ID || string(first.Changes[0].After) != `{"fields":{"completePercent":0},"title":"Video"}` || len(first.ProgressExamples) != 1 || first.ProgressExamples[0].ChangeID != delta.ID {
			t.Fatalf("wrong directory node: %+v", first)
		}
		var flat []filterChange
		if err := json.Unmarshal(ctx.Event["content"], &flat); err != nil || len(flat) != 3 || flat[0].ID != moved.ID || flat[1].ID != delta.ID || flat[2].ID != notice.ID {
			t.Fatalf("unexpected flat entries: %v %+v", err, flat)
		}
		var summary struct {
			ChangedNodes   int `json:"changed_nodes"`
			RemainingNodes int `json:"remaining_nodes"`
			Examples       []struct {
				NodeRef string `json:"node_ref"`
			}
		}
		if err := json.Unmarshal(flat[1].After, &summary); err != nil || summary.ChangedNodes != 3 || summary.RemainingNodes != 1 || len(summary.Examples) != 1 || summary.Examples[0].NodeRef != "unknown-location" {
			t.Fatalf("progress summary or unlocated sample was lost: %+v", summary)
		}
		return itemsFinal(map[string]any{"status": "COMPLETED", "summary": "fixture"}), nil
	})
	svc.Agents.Runtime.Providers["filter"] = itemsIntegrationModel(func(_ context.Context, req f.ModelRequest) (f.ModelResponse, error) {
		input := itemsUserInput(t, req)
		var root string
		if err := json.Unmarshal(input["item_id"], &root); err != nil {
			t.Fatal(err)
		}
		results := itemsToolResults(t, req)
		if len(results) == 0 {
			return itemsCall("agent_dispatch", map[string]any{"target_agent_id": "worker", "task": "Review existing directory", "workflow": map[string]any{"workflow_id": workflow.ID, "version": workflow.Version}, "context": map[string]any{}}), nil
		}
		var worker f.RunResult
		if err := json.Unmarshal(results[0], &worker); err != nil || worker.RunID == "" {
			t.Fatalf("missing Worker result: %v %+v", err, worker)
		}
		return itemsFinal(map[string]any{"items": []map[string]any{{"item_id": root, "status": "COMPLETED", "reason": "fixture", "evidence_refs": []string{a.ID, moved.ID, delta.ID}, "routes": []map[string]any{{"item_id": root, "target": "WORKER", "workflow_id": workflow.ID, "execution": map[string]any{"run_id": worker.RunID}}}, "artifacts": []any{}}}}), nil
	})
	svc.process(context.Background(), batch)
	if workerCalls != 1 || store.batches[batch.ID].Status != "succeeded" {
		t.Fatalf("group did not complete with one Worker call: %d %+v", workerCalls, store.batches[batch.ID])
	}
	for _, change := range batch.Changes {
		item := store.items[stableItemID(batch.ID, change.ID)]
		if item.Status != "COMPLETED" || string(item.Input) != string(newControlItem(batch, change).Input) {
			t.Fatal("original audit evidence was changed", change.ID)
		}
	}
}
