package runcontrol

import (
	"context"
	"encoding/json"
	"testing"

	"academic/backend/internal/model"
)

func TestSealedSourceGroupsPreserveBoundariesAndInputs(t *testing.T) {
	for _, tc := range []struct{ source, kind string }{{"mooc", "unassociated"}, {"dws", "group"}} {
		t.Run(tc.source, func(t *testing.T) {
			ctx := context.Background()
			svc, _, store, _, _ := newItemsIntegration(t, "")
			b := groupedTestBatch(4)
			b.Source = tc.source
			b.Scope = &model.ControlBatchScope{Kind: tc.kind, ConnectionID: "connection"}
			if tc.kind == "group" {
				b.Scope.GroupID = "group-a"
			}
			for i := range b.Changes {
				b.Changes[i].Source = b.Source
				b.Changes[i].GroupID = b.Scope.GroupID
			}
			units, e := svc.itemWorkUnits(ctx, b, b.Changes, store)
			if e != nil || len(units) != 1 || units[0].item.Resource != "source_change_group" {
				t.Fatalf("expected one source group, %d %v", len(units), e)
			}
			u := units[0]
			raw, e := buildWorkItemInput(b, u)
			var payload struct {
				Unit    string `json:"processing_unit"`
				Content []model.ControlChange
				Scope   *model.ControlBatchScope `json:"batch_scope"`
				Context struct{ Trigger triggerDecision }
			}
			if e != nil || json.Unmarshal(raw, &payload) != nil || payload.Unit != "source_change_group" || len(payload.Content) != 4 || payload.Scope.Kind != tc.kind || len(payload.Context.Trigger.IDs) != 4 {
				t.Fatalf("invalid grouped input: %s %v", raw, e)
			}
			u.item.Status = "COMPLETED"
			store.items[u.item.ID] = u.item
			if e = syncCourseGroupSources(ctx, b, u, store, ""); e != nil {
				t.Fatal(e)
			}
			for _, change := range b.Changes {
				src := store.items[stableItemID(b.ID, change.ID)]
				if src.ParentID != u.item.ID || src.Status != "COMPLETED" || src.ChangeID != change.ID {
					t.Fatal("source audit missing", src)
				}
			}
			again, e := svc.itemWorkUnits(ctx, b, b.Changes, store)
			if e != nil || len(again) != 1 || again[0].item.ID != u.item.ID {
				t.Fatal("retry lost group", e)
			}
			if tc.kind == "group" {
				b.Changes[2].After = mustJSON(map[string]any{"conversationId": "group-b"})
			} else {
				b.Changes[2].ConnectionID = "other"
			}
			split, e := svc.itemWorkUnits(ctx, b, b.Changes, store)
			if e != nil || len(split) != 4 || split[0].grouped() {
				t.Fatal("conflicting scope was combined", e)
			}
		})
	}
}

func TestUnassociatedChangesUseOneFilterAndPreserveSourceAudit(t *testing.T) {
	svc, repo, store, _, _ := newItemsIntegration(t, "")
	b := groupedTestBatch(10)
	b.Scope.Kind = "unassociated"
	b.Scope.CourseRef = ""
	b.Scope.CourseName = ""
	b.Changes[0].ID = "notice-change"
	ids := []string{}
	for _, c := range b.Changes {
		ids = append(ids, c.ID)
	}
	b.Trigger = mustJSON(triggerDecision{Decision: "TRIGGER", Reason: "fixture", IDs: ids})
	svc.process(context.Background(), b)
	var filters int
	var group string
	for _, r := range store.runs {
		if r.AgentID == "filter" {
			filters++
			group = r.ItemID
		}
	}
	if filters != 1 || store.items[group].Resource != "source_change_group" || store.batches[b.ID].Status != "succeeded" {
		t.Fatal("pipeline did not process one group", filters, store.batches[b.ID].Status)
	}
	for _, c := range b.Changes {
		it := store.items[stableItemID(b.ID, c.ID)]
		if it.ParentID != group || it.Status != "COMPLETED" {
			t.Fatal("lost source audit", it)
		}
	}
	count := len(repo.runs)
	svc.process(context.Background(), b)
	if len(repo.runs) != count {
		t.Fatal("completed group replayed")
	}
}
