package runcontrol

import (
	"encoding/json"
	"strconv"
	"strings"

	"academic/backend/internal/model"
)

const moocDirectoryGuidance = "course_directory 已按来源期次、章、课时和单元归组，changes 和 progress_examples 中的记录继承其上层 ID。直接使用目录判断状态和期限。content 中还包含其余变化和课程级进度摘要。progress_examples 只是样例，完整进度差异按 change_id 查询。证据引用沿用原变化 ID。"

type moocDirectoryNode struct {
	Kind             string                 `json:"kind"`
	ID               string                 `json:"id"`
	Changes          []filterChange         `json:"changes,omitempty"`
	ProgressExamples []moocDirectoryExample `json:"progress_examples,omitempty"`
	Children         []*moocDirectoryNode   `json:"children,omitempty"`
}

type moocDirectoryExample struct {
	ChangeID string          `json:"change_id"`
	Example  json.RawMessage `json:"example"`
}

type moocDirectoryPosition struct {
	term, chapter, lesson, unit string
}

var moocPositionFields = []string{"sourceTermId", "chapterId", "lessonId", "unitId"}

func moocPosition(raw json.RawMessage) (moocDirectoryPosition, map[string]json.RawMessage, bool) {
	var snapshot map[string]json.RawMessage
	if json.Unmarshal(raw, &snapshot) != nil {
		return moocDirectoryPosition{}, nil, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(snapshot["fields"], &fields) != nil {
		return moocDirectoryPosition{}, nil, false
	}
	var ids [4]string
	for i, key := range moocPositionFields {
		value, exists := fields[key]
		if !exists || string(value) == "null" {
			continue
		}
		if json.Unmarshal(value, &ids[i]) != nil {
			if _, err := strconv.ParseUint(string(value), 10, 64); err != nil {
				return moocDirectoryPosition{}, nil, false
			}
			ids[i] = string(value)
		}
		if strings.TrimSpace(ids[i]) == "" {
			ids[i] = ""
		}
	}
	position := moocDirectoryPosition{term: ids[0], chapter: ids[1], lesson: ids[2], unit: ids[3]}
	if position.term == "" || (position.chapter == "" && position.lesson == "" && position.unit == "") {
		return position, nil, false
	}
	for _, key := range moocPositionFields {
		if value, ok := fields[key]; ok && string(value) != "null" {
			delete(fields, key)
		}
	}
	snapshot["fields"] = mustJSON(fields)
	return position, snapshot, true
}

func moocDirectoryChange(change filterChange) (moocDirectoryPosition, filterChange, bool) {
	// An update that moves a node belongs in the flat list so both paths remain visible.
	before, beforeSnapshot, hasBefore := moocPosition(change.Before)
	after, afterSnapshot, hasAfter := moocPosition(change.After)
	if (!hasAfter && !hasBefore) || (hasAfter && hasBefore && before != after) ||
		(!hasBefore && len(change.Before) > 0 && string(change.Before) != "null") ||
		(!hasAfter && len(change.After) > 0 && string(change.After) != "null") {
		return moocDirectoryPosition{}, change, false
	}
	if hasBefore {
		change.Before = mustJSON(beforeSnapshot)
	}
	if hasAfter {
		change.After = mustJSON(afterSnapshot)
		return after, change, true
	}
	return before, change, true
}

// Project only the model-facing payload. Control items retain the original rows.
func groupMOOCModelInput(payload map[string]json.RawMessage, scope *model.ControlBatchScope) error {
	var changes []filterChange
	if err := json.Unmarshal(payload["content"], &changes); err != nil {
		return err
	}
	var directory []*moocDirectoryNode
	remaining := make([]filterChange, 0, len(changes))
	for _, change := range changes {
		if !changeInGroupScope("mooc", scope, change.ControlChange) {
			remaining = append(remaining, change)
			continue
		}
		if change.Resource == model.MOOCProgressDeltaResource {
			remaining = append(remaining, groupMOOCProgressExamples(change, &directory))
			continue
		}
		position, projected, ok := moocDirectoryChange(change)
		if !ok {
			remaining = append(remaining, change)
			continue
		}
		node := moocDirectoryLeaf(&directory, position)
		node.Changes = append(node.Changes, projected)
	}
	if len(directory) != 0 {
		payload["course_directory"] = mustJSON(directory)
		payload["content"] = mustJSON(remaining)
	}
	return nil
}

func groupMOOCProgressExamples(change filterChange, directory *[]*moocDirectoryNode) filterChange {
	var snapshot map[string]json.RawMessage
	var examples []json.RawMessage
	if json.Unmarshal(change.After, &snapshot) != nil || json.Unmarshal(snapshot["examples"], &examples) != nil {
		return change
	}
	remaining := make([]json.RawMessage, 0, len(examples))
	for _, example := range examples {
		position, projected, ok := moocPosition(example)
		if !ok {
			remaining = append(remaining, example)
			continue
		}
		node := moocDirectoryLeaf(directory, position)
		node.ProgressExamples = append(node.ProgressExamples, moocDirectoryExample{ChangeID: change.ID, Example: mustJSON(projected)})
	}
	if len(remaining) != len(examples) {
		snapshot["examples"] = mustJSON(remaining)
		change.After = mustJSON(snapshot)
	}
	return change
}

func moocDirectoryLeaf(directory *[]*moocDirectoryNode, position moocDirectoryPosition) *moocDirectoryNode {
	node := findMOOCDirectoryNode(directory, "source_term", position.term)
	for _, level := range []struct{ kind, id string }{{"chapter", position.chapter}, {"lesson", position.lesson}, {"unit", position.unit}} {
		if level.id != "" {
			node = findMOOCDirectoryNode(&node.Children, level.kind, level.id)
		}
	}
	return node
}

func findMOOCDirectoryNode(nodes *[]*moocDirectoryNode, kind, id string) *moocDirectoryNode {
	for _, node := range *nodes {
		if node.Kind == kind && node.ID == id {
			return node
		}
	}
	node := &moocDirectoryNode{Kind: kind, ID: id}
	*nodes = append(*nodes, node)
	return node
}
