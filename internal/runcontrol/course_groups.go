package runcontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"academic/backend/internal/model"
)

// Storage batches can be much larger than one model request. Grouping only
// changes execution granularity; every original change and source item survives.
const courseGroupEvents = 50
const courseGroupInputBytes = 128 << 10
const groupContract = "在一次 Filter 运行中阅读本组全部变化，按 change_id 逐条溯源。相关变化可合为一个业务事项，不同对象或任务拆成独立 items，分别派发适用的 Agent；不要为每条原始记录机械派发。分组仅表示来源范围，同群或同连接不代表同一课程、同一事项或同一任务。item_id 用父 ID 或父 ID:1/:2。状态使用 COMPLETED/IGNORED/NEEDS_USER_INPUT/PARTIAL/FAILED，routes 绑定 item_id，所有实际子调用均须报告。"

func isChangeGroup(resource string) bool {
	return resource == "course_change_group" || resource == "source_change_group"
}

// Only group inside an already sealed scope. An unassociated connection is a
// source boundary, not a course mapping. Legacy/unresolved scopes stay single.
func changeGroupResource(source string, scope *model.ControlBatchScope) string {
	if scope == nil || scope.ConnectionID == "" {
		return ""
	}
	switch scope.Kind {
	case "course":
		if (source == "chaoxing" || source == "mooc") && scope.CourseRef != "" {
			return "course_change_group"
		}
	case "unassociated":
		if source == "chaoxing" || source == "mooc" {
			return "source_change_group"
		}
	case "group":
		if source == "dws" && scope.GroupID != "" {
			return "source_change_group"
		}
	}
	return ""
}

func changeInGroupScope(source string, scope *model.ControlBatchScope, change model.ControlChange) bool {
	if change.ID == "" || change.Source != source || change.ConnectionID != scope.ConnectionID {
		return false
	}
	if scope.Kind != "group" {
		return true
	}
	if change.GroupID != "" && change.GroupID != scope.GroupID {
		return false
	}
	for _, raw := range []json.RawMessage{change.Before, change.After} {
		var snapshot struct {
			Group string `json:"conversationId"`
		}
		if json.Unmarshal(raw, &snapshot) == nil && snapshot.Group != "" && snapshot.Group != scope.GroupID {
			return false
		}
	}
	// The sealer may resolve older attachments through their parent message.
	return dwsMessageGroup(change) == scope.GroupID || change.Resource == "attachment"
}

type itemWorkUnit struct {
	item    model.ControlItem
	changes []model.ControlChange
}

type courseGroupInput struct {
	Kind    string                   `json:"processing_unit"`
	Scope   *model.ControlBatchScope `json:"scope"`
	Changes []model.ControlChange    `json:"changes"`
}

func (u itemWorkUnit) grouped() bool { return isChangeGroup(u.item.Resource) }

func buildWorkItemInput(b model.ControlBatch, unit itemWorkUnit) (json.RawMessage, error) {
	changes := unit.changes
	if b.Source == "mooc" && b.Scope != nil && b.Scope.Kind == "course" {
		changes = make([]model.ControlChange, len(unit.changes))
		for i, change := range unit.changes {
			changes[i] = compactLegacyMOOCProgress(change)
		}
	}
	input, err := filterInput(b, changes)
	if err != nil {
		return nil, err
	}
	var payload map[string]json.RawMessage
	if err = json.Unmarshal(input, &payload); err != nil {
		return nil, err
	}
	payload["item_id"] = mustJSON(unit.item.ID)
	contract := "逐项处理此change；原文多个课程或事务拆成items子项。item_id用父ID或父ID:1/:2。每项必须COMPLETED/IGNORED/NEEDS_USER_INPUT/PARTIAL/FAILED。routes绑定item_id，所有实际子调用均须报告。"
	if unit.grouped() {
		contract = groupContract
		payload["processing_unit"] = mustJSON(unit.item.Resource)
		payload["batch_scope"] = mustJSON(b.Scope)
		// The original Trigger stays on the immutable batch. Forward its verified
		// decision and this group's selected IDs rather than repeating thousands
		// of unrelated IDs in every bounded unit.
		var trigger triggerDecision
		if json.Unmarshal(b.Trigger, &trigger) == nil {
			trigger.IDs = make([]string, len(unit.changes))
			for i, change := range unit.changes {
				trigger.IDs[i] = change.ID
			}
			var metadata map[string]json.RawMessage
			if json.Unmarshal(payload["context"], &metadata) == nil && metadata != nil {
				metadata["trigger"] = mustJSON(trigger)
				metadata["trigger_scope"] = mustJSON("current_" + unit.item.Resource)
				metadata["full_trigger_batch_id"] = mustJSON(b.ID)
				metadata["host_snapshot_scope"] = mustJSON("宿主补充快照只来自本组第一条变化，不能用它代表其他变化的课程或个人状态。")
				payload["context"] = mustJSON(metadata)
			}
		}
	}
	if b.Source == "mooc" && b.Scope != nil && b.Scope.Kind == "course" {
		if err = groupMOOCModelInput(payload, b.Scope); err != nil {
			return nil, err
		}
		if _, grouped := payload["course_directory"]; grouped {
			contract += " " + moocDirectoryGuidance
		}
	}
	payload["processing_contract"] = mustJSON(contract)
	return json.Marshal(payload)
}

func newCourseGroup(b model.ControlBatch, changes []model.ControlChange) itemWorkUnit {
	ids := make([]string, len(changes))
	for i, change := range changes {
		ids[i] = change.ID
	}
	resource := changeGroupResource(b.Source, b.Scope)
	// Keep existing course group IDs stable across deploys and retries.
	key, title := "source-group/", "同连接未关联课程"
	if resource == "course_change_group" {
		key, title = "course-group/", b.Scope.CourseName
		if title == "" {
			title = b.Scope.CourseRef
		}
	} else if b.Scope.Kind == "group" {
		title = "钉钉群 " + b.Scope.GroupID
	}
	id := stableItemID(b.ID, key+string(mustJSON(ids)))
	item := model.ControlItem{ID: id, BatchID: b.ID, RoundID: b.RoundID, OwnerID: b.OwnerID, Source: b.Source, Resource: resource, Title: fmt.Sprintf("%s：%d 条变化", title, len(changes)), Status: "PENDING", Routes: mustJSON([]any{}), Evidence: mustJSON(ids), Input: mustJSON(courseGroupInput{Kind: resource, Scope: b.Scope, Changes: changes})}
	return itemWorkUnit{item: item, changes: changes}
}

func (s *Service) itemWorkUnits(ctx context.Context, b model.ControlBatch, changes []model.ControlChange, store model.ControlItemRepository) ([]itemWorkUnit, error) {
	legacy := func() []itemWorkUnit {
		units := make([]itemWorkUnit, 0, len(changes))
		for _, change := range changes {
			units = append(units, itemWorkUnit{item: newControlItem(b, change), changes: []model.ControlChange{change}})
		}
		return units
	}
	if changeGroupResource(b.Source, b.Scope) == "" || len(changes) < 2 {
		return legacy(), nil
	}
	for _, change := range changes {
		if !changeInGroupScope(b.Source, b.Scope, change) {
			return legacy(), nil
		}
	}
	// Persisted parent links pin the grouping across retries and future planner
	// changes. Never move an executed source row into a newly computed group.
	pinned := []itemWorkUnit{}
	covered := map[string]bool{}
	for _, change := range changes {
		prior, err := store.GetItem(ctx, stableItemID(b.ID, change.ID))
		if err != nil && err != model.ErrNotFound {
			return nil, err
		}
		if err != nil || prior.ParentID == "" || covered[prior.ParentID] {
			continue
		}
		parent, err := store.GetItem(ctx, prior.ParentID)
		if err != nil {
			return nil, err
		}
		if !isChangeGroup(parent.Resource) || parent.OwnerID != b.OwnerID || parent.BatchID != b.ID || parent.Source != b.Source {
			return legacy(), nil
		}
		originals, err := changesForSavedItem(parent)
		if err != nil {
			return nil, err
		}
		pinned = append(pinned, itemWorkUnit{item: parent, changes: originals})
		covered[parent.ID] = true
		for _, original := range originals {
			covered["change/"+original.ID] = true
		}
	}
	if len(pinned) > 0 {
		remaining := []model.ControlChange{}
		for _, change := range changes {
			if !covered["change/"+change.ID] {
				remaining = append(remaining, change)
			}
		}
		if len(remaining) > 0 {
			rest, err := s.itemWorkUnits(ctx, b, remaining, store)
			if err != nil {
				return nil, err
			}
			pinned = append(pinned, rest...)
		}
		return pinned, nil
	}
	for _, change := range changes {
		// Preserve the execution identity of pre-existing per-change results.
		if prior, err := store.GetItem(ctx, stableItemID(b.ID, change.ID)); err == nil && prior.ParentID == "" && (prior.FilterRunID != "" || validItemStatus(prior.Status) && prior.Status != "FAILED" || prior.Status == "FAILED" && prior.Reason != "处理未完成，请查看批次与运行错误") {
			return legacy(), nil
		} else if err != nil && err != model.ErrNotFound {
			return nil, err
		}
	}
	runs, err := s.Store.BatchRuns(ctx, b.ID)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		for _, change := range changes {
			if run.ItemID == stableItemID(b.ID, change.ID) {
				return legacy(), nil
			}
		}
	}
	units := []itemWorkUnit{}
	for start := 0; start < len(changes); {
		end := start
		for end < len(changes) && end-start < courseGroupEvents {
			candidate := newCourseGroup(b, changes[start:end+1])
			raw, err := buildWorkItemInput(b, candidate)
			if err != nil {
				return nil, err
			}
			var event struct {
				Evidence []json.RawMessage `json:"evidence_refs"`
			}
			if err = json.Unmarshal(raw, &event); err != nil {
				return nil, err
			}
			if len(raw) > courseGroupInputBytes || len(event.Evidence) > 100 {
				break
			}
			end++
		}
		if end-start < 2 {
			// A large single original retains the pre-existing single-item path;
			// never truncate it to fit a group.
			change := changes[start]
			units = append(units, itemWorkUnit{item: newControlItem(b, change), changes: []model.ControlChange{change}})
			start++
			continue
		}
		units = append(units, newCourseGroup(b, changes[start:end]))
		start = end
	}
	return units, nil
}

// Persist the exact Filter units before dispatch so the console can show
// their membership while a screened batch is waiting for an execution slot.
func (s *Service) planFilterUnits(ctx context.Context, b model.ControlBatch, changes []model.ControlChange, store model.ControlItemRepository) ([]itemWorkUnit, error) {
	units, err := s.itemWorkUnits(ctx, b, changes, store)
	if err != nil {
		return nil, err
	}
	for _, unit := range units {
		if !unit.grouped() {
			continue
		}
		group, err := store.GetItem(ctx, unit.item.ID)
		if err == model.ErrNotFound {
			group = unit.item
			if err = store.SaveItem(ctx, group); err != nil {
				return nil, err
			}
		} else if err != nil {
			return nil, err
		}
		if group.Status == "PENDING" {
			if err = syncCourseGroupSources(ctx, b, unit, store, "PENDING"); err != nil {
				return nil, err
			}
		}
	}
	return units, nil
}

// Validate each reference against the original changes independently: a mixed
// reference list may legitimately cite several records, with strict namespaces.
func (s *Service) validateWorkUnitEvidence(ctx context.Context, owner string, raw json.RawMessage, changes []model.ControlChange) bool {
	if len(raw) == 0 {
		return true
	}
	var refs []json.RawMessage
	if json.Unmarshal(raw, &refs) != nil {
		return false
	}
	for _, ref := range refs {
		valid := false
		for _, change := range changes {
			if s.validateItemEvidence(ctx, owner, mustJSON([]json.RawMessage{ref}), change) {
				valid = true
				break
			}
		}
		if !valid {
			return false
		}
	}
	return true
}

// Source rows are audit links to a group outcome, not additional executions.
// Keep their own original input/evidence and avoid duplicating routes/artifacts.
func syncCourseGroupSources(ctx context.Context, b model.ControlBatch, unit itemWorkUnit, store model.ControlItemRepository, status string) error {
	group, err := store.GetItem(ctx, unit.item.ID)
	if err != nil {
		return err
	}
	if status != "" {
		group.Status = status
	} else if group.Status == "RUNNING" || group.Status == "PENDING" {
		group.Status = "FAILED"
		group.Reason = "处理未完成，请查看批次与运行错误"
		if err = store.SaveItem(ctx, group); err != nil {
			return err
		}
	}
	for _, change := range unit.changes {
		item, err := store.GetItem(ctx, stableItemID(b.ID, change.ID))
		if err == model.ErrNotFound {
			item = newControlItem(b, change)
		} else if err != nil {
			return err
		}
		item.ParentID = group.ID
		item.Status = group.Status
		item.FilterRunID = group.FilterRunID
		item.Reason = strings.TrimSpace("随变化组 " + group.ID + " 处理；该组结果：" + group.Status + "；" + group.Reason)
		if err = store.SaveItem(ctx, item); err != nil {
			return err
		}
	}
	return nil
}

func changesForSavedItem(item model.ControlItem) ([]model.ControlChange, error) {
	if isChangeGroup(item.Resource) {
		var group courseGroupInput
		if json.Unmarshal(item.Input, &group) != nil || group.Kind != item.Resource || len(group.Changes) < 2 || changeGroupResource(item.Source, group.Scope) != item.Resource {
			return nil, model.ErrInvalidArgument
		}
		for _, change := range group.Changes {
			if !changeInGroupScope(item.Source, group.Scope, change) {
				return nil, model.ErrInvalidArgument
			}
		}
		return group.Changes, nil
	}
	var change model.ControlChange
	if json.Unmarshal(item.Input, &change) != nil || change.ID != item.ChangeID {
		return nil, model.ErrInvalidArgument
	}
	return []model.ControlChange{change}, nil
}
