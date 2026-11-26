package runcontrol

import (
	"encoding/json"

	"academic/backend/internal/model"
)

// The pre-v20 archive repeats course metadata and coverage text in every
// progress row. Keep the node identity and observed values in Filter input.
// The original snapshots remain available in the batch and evidence archive.
func compactLegacyMOOCProgress(change model.ControlChange) model.ControlChange {
	if change.Source != "mooc" || change.Resource != "progress" {
		return change
	}
	change.Before = progressSnapshotForFilter(change.Before)
	change.After = progressSnapshotForFilter(change.After)
	return change
}

func progressSnapshotForFilter(raw json.RawMessage) json.RawMessage {
	var snapshot struct {
		Title      string                     `json:"title"`
		ExternalID string                     `json:"external_id"`
		ParentID   string                     `json:"parent_id"`
		Fields     map[string]json.RawMessage `json:"fields"`
	}
	if json.Unmarshal(raw, &snapshot) != nil || len(snapshot.Fields) == 0 {
		return raw
	}
	fields := map[string]json.RawMessage{}
	for _, key := range []string{
		"sourceTermId", "chapterId", "lessonId", "unitId", "nodeId", "contentId",
		"catalog_node_type", "unit_type", "task_type", "lastLearnUnitId",
		"viewStatus", "completePercent", "finished", "learned", "learnStatus", "finishStatus",
		"task_point_completed", "task_point_status", "participation_status", "replyCount", "current_user_reply_count",
		"learnTime", "totalLearnedTime", "lessonLearned", "lessonsCount", "progress",
		"userSubmitStatus", "userEffectStatus", "submission_status", "submitStatus", "usedTryCount", "studentScore", "userScore", "finalMark",
		"releaseTime", "deadline", "deadline_raw", "submitEndTime", "homeworkEndTime", "examEndTime", "testEndTime", "assessment_time_fields",
	} {
		if value, ok := snapshot.Fields[key]; ok {
			fields[key] = value
		}
	}
	snapshot.Fields = fields
	return mustJSON(snapshot)
}
