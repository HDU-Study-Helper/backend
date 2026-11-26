package dbbridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"time"

	"academic/backend/internal/model"
	"academic/backend/internal/trigger"
	"github.com/jackc/pgx/v5"
)

const moocProgressKind = "course_progress"
const moocProgressDeltaKind = model.MOOCProgressDeltaResource

const schemaV20 = `
CREATE TABLE mooc_progress_deltas (
 round_id text NOT NULL REFERENCES control_rounds(id) ON DELETE CASCADE,
 owner_id text NOT NULL,
 connection_id text NOT NULL,
 course_ref text NOT NULL,
 after_first_click boolean NOT NULL,
 record_id bigint NOT NULL,
 observed_at timestamptz NOT NULL,
 delta jsonb NOT NULL,
 event_id text UNIQUE REFERENCES control_events(id) ON DELETE CASCADE,
 PRIMARY KEY(round_id,owner_id,connection_id,course_ref,after_first_click),
 FOREIGN KEY(owner_id,connection_id,record_id) REFERENCES platform_records(user_id,connection_id,id) ON DELETE CASCADE
);
`

// One current document per enrolled course. Node keys distinguish the source
// term and native object. The old course paths and content remain in the archive.
type moocProgressDocument struct {
	Title  string                      `json:"title"`
	Fields map[string]any              `json:"fields"`
	Nodes  map[string]moocProgressNode `json:"nodes"`
}

type moocProgressNode struct {
	Title  string                     `json:"title,omitempty"`
	Fields map[string]json.RawMessage `json:"fields"`
	At     time.Time                  `json:"at"`
}

type moocProgressUpdate struct {
	ref, course, term, name, key string
	node                         moocProgressNode
}

// Preserve the fields used for personal state, logical identity and published
// assessment metadata. Coverage prose and the full title path stay in the catalog.
var moocProgressFields = []string{
	"sourceTermId", "source_term_id", "chapterId", "lessonId", "unitId", "contentId", "nodeId", "catalog_node_type", "source_collection", "source_scope", "unit_type", "task_type", "contentType", "assessment_evidence", "classification_status", "position", "source_endpoint", "task_point_status", "task_point_status_source", "participation_status_reason", "current_user_reply_count", "publishTime", "firstPublishTime", "deadline_raw", "deadline_source", "start_at_raw", "end_at_raw", "progress_status", "progress_coverage", "progress_value_semantics"}

func decodeMOOCProgress(row model.PlatformRecord) (moocProgressUpdate, bool, error) {
	v, err := decodeAcademicRaw(row)
	if err != nil {
		return moocProgressUpdate{}, false, err
	}
	course, _, term := academicNative(v.fields, "mooc")
	ref := academicRef("mooc", course, "", term)
	explicit := academicField(v.fields, "courseRef", "course_ref")
	if ref == "" || len(ref) > 1024 || (row.ParentID != "" && row.ParentID != ref) || (explicit != "" && explicit != ref) {
		return moocProgressUpdate{}, false, nil
	}
	var wire struct{ Fields map[string]json.RawMessage }
	if err = json.Unmarshal(row.Content, &wire); err != nil {
		return moocProgressUpdate{}, false, err
	}
	fields := map[string]json.RawMessage{}
	for _, keys := range [][]string{moocProgressFields, academicPersonalKeys, academicProgressDetailKeys, academicAssessmentTimeKeys} {
		for _, k := range keys {
			if value, ok := wire.Fields[k]; ok && len(value) <= 512 && (bytes.Equal(value, []byte("null")) || academicString(v.fields[k]) != "") {
				fields[k] = value
			}
		}
	}
	if nested, ok := v.fields["assessment_time_fields"]; ok {
		if safe := academicSafeFields(map[string]any{"assessment_time_fields": nested}, []string{"assessment_time_fields"}); len(safe) != 0 {
			fields["assessment_time_fields"] = academicJSON(safe["assessment_time_fields"])
		}
	}
	key := academicLogicalNative(v)
	if key == "" || len(key) > 2048 {
		return moocProgressUpdate{}, false, nil
	}
	name := academicField(v.fields, "course_name", "courseName")
	if len(name) > 512 {
		name = ""
	}
	title := v.title
	if len(title) > 1024 {
		title = ""
	}
	return moocProgressUpdate{ref: ref, course: course, term: term, name: name, key: key, node: moocProgressNode{Title: title, Fields: fields, At: row.ObservedAt}}, true, nil
}

type moocProgressValueChange struct {
	Before json.RawMessage `json:"before"`
	After  json.RawMessage `json:"after"`
}

type moocProgressDelta map[string]map[string]moocProgressValueChange

var moocDeltaFields = []string{"completePercent", "viewStatus", "finished", "learned", "learnStatus", "finishStatus", "submission_status", "submitStatus", "userSubmitStatus", "userEffectStatus", "usedTryCount", "userScore", "studentScore", "finalMark", "task_point_completed", "current_user_reply_count", "replyCount", "lessonLearned", "deadline_raw", "submitEndTime", "homeworkEndTime", "deadline", "examStartTime", "examEndTime", "testEndTime", "assessment_time_fields"}

// JSONB can reorder object keys or reformat whitespace on readback.
func sameProgressValue(a, b json.RawMessage) bool {
	if bytes.Equal(a, b) {
		return true
	}
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	var x, y any
	decode := func(raw []byte, dst *any) bool {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		return d.Decode(dst) == nil
	}
	return decode(a, &x) && decode(b, &y) && bytes.Equal(academicJSON(x), academicJSON(y))
}

func mergeProgressAssessmentTimes(old, next json.RawMessage) json.RawMessage {
	var before, after map[string]map[string]json.RawMessage
	_ = json.Unmarshal(old, &before)
	if json.Unmarshal(next, &after) != nil {
		return old
	}
	if before == nil {
		before = map[string]map[string]json.RawMessage{}
	}
	for scope, fields := range after {
		if before[scope] == nil {
			before[scope] = map[string]json.RawMessage{}
		}
		for field, value := range fields {
			before[scope][field] = value
		}
	}
	return academicJSON(before)
}

func (d *moocProgressDocument) merge(update moocProgressUpdate, delta moocProgressDelta) {
	old, exists := d.Nodes[update.key]
	if exists && update.node.At.Before(old.At) {
		return
	}
	if d.Title == "" {
		d.Title = update.name
	}
	if old.Fields == nil {
		old.Fields = map[string]json.RawMessage{}
	}
	if next, ok := update.node.Fields["assessment_time_fields"]; ok {
		update.node.Fields["assessment_time_fields"] = mergeProgressAssessmentTimes(old.Fields["assessment_time_fields"], next)
	}
	for _, k := range moocDeltaFields {
		before, known := old.Fields[k]
		after, present := update.node.Fields[k]
		if delta == nil || !known || !present || sameProgressValue(before, after) {
			continue
		}
		fields := delta[update.key]
		if fields == nil {
			fields = map[string]moocProgressValueChange{}
			delta[update.key] = fields
		}
		if previous, ok := fields[k]; ok {
			before = previous.Before
		}
		if sameProgressValue(before, after) {
			delete(fields, k)
			if len(fields) == 0 {
				delete(delta, update.key)
			}
		} else {
			fields[k] = moocProgressValueChange{Before: before, After: after}
		}
	}
	updated := !exists
	for k, v := range update.node.Fields {
		if !sameProgressValue(old.Fields[k], v) {
			old.Fields[k] = v
			updated = true
		}
	}
	if update.node.Title != "" && old.Title != update.node.Title {
		old.Title = update.node.Title
		updated = true
	}
	if updated {
		old.At = update.node.At
		d.Nodes[update.key] = old
	}
}

func newMOOCProgressDocument(update moocProgressUpdate) moocProgressDocument {
	return moocProgressDocument{
		Title:  update.name,
		Fields: map[string]any{"routeCourseId": update.course, "routeTermId": update.term, "courseRef": update.ref},
		Nodes:  map[string]moocProgressNode{},
	}
}

func readMOOCProgressDocument(raw []byte) (moocProgressDocument, error) {
	var d moocProgressDocument
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&d); err != nil {
		return d, err
	}
	if d.Nodes == nil || d.Fields == nil {
		return d, model.ErrInvalidArgument
	}
	return d, nil
}

func moocProgressRecord(ctx context.Context, tx pgx.Tx, owner, connection, ref string, document []byte, at time.Time) (int64, error) {
	var id int64
	hash := sha256.Sum256(document)
	err := tx.QueryRow(ctx, `INSERT INTO platform_records(user_id,connection_id,source,kind,external_id,parent_id,hash,content,observed_at) VALUES ($1,$2,'mooc',$3,$4,$4,$5,$6,$7)
ON CONFLICT(user_id,connection_id,kind,external_id,parent_id) DO UPDATE SET hash=EXCLUDED.hash,content=EXCLUDED.content,observed_at=GREATEST(platform_records.observed_at,EXCLUDED.observed_at) RETURNING id`, owner, connection, moocProgressKind, ref, hex.EncodeToString(hash[:]), document, at).Scan(&id)
	return id, storageError(err)
}

// The caller holds the connection lease and owner lock. Preserve the before
// value from the first committed page of the round across subsequent pages.
func commitMOOCProgress(ctx context.Context, tx pgx.Tx, scope model.DWSScope, records []model.PlatformRecord) (remaining []model.PlatformRecord, created, updated, unchanged int, err error) {
	groups := map[string][]moocProgressUpdate{}
	for _, row := range records {
		u, ok, e := decodeMOOCProgress(row)
		if e != nil {
			return nil, 0, 0, 0, e
		}
		if !ok {
			remaining = append(remaining, row)
			continue
		}
		groups[u.ref] = append(groups[u.ref], u)
	}
	round := model.ControlRoundID(ctx)
	if len(groups) == 0 {
		return
	}
	if err = firstLock(ctx, tx, scope.UserID); err != nil {
		return nil, 0, 0, 0, err
	}
	if round != "" {
		// Closing a refresh cannot race committing its progress page.
		var refreshing bool
		err = tx.QueryRow(ctx, `SELECT status='refreshing' FROM control_rounds WHERE id=$1 FOR SHARE`, round).Scan(&refreshing)
		if err != nil {
			return nil, 0, 0, 0, storageError(err)
		}
		if !refreshing {
			return nil, 0, 0, 0, model.ErrConflict
		}
	}
	var afterFirst bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM first_runs WHERE owner_id=$1)`, scope.UserID).Scan(&afterFirst)
	if err != nil {
		return nil, 0, 0, 0, storageError(err)
	}
	for ref, observations := range groups {
		document := newMOOCProgressDocument(observations[0])
		var raw []byte
		err = tx.QueryRow(ctx, `SELECT content FROM platform_records WHERE user_id=$1 AND connection_id=$2 AND kind=$3 AND external_id=$4 AND parent_id=$4`, scope.UserID, scope.ConnectionID, moocProgressKind, ref).Scan(&raw)
		isNew := errors.Is(err, pgx.ErrNoRows)
		if err != nil && !isNew {
			return nil, 0, 0, 0, storageError(err)
		}
		if !isNew {
			document, err = readMOOCProgressDocument(raw)
			if err != nil {
				return nil, 0, 0, 0, err
			}
		}
		delta := moocProgressDelta{}
		if round != "" {
			var prior []byte
			err = tx.QueryRow(ctx, `SELECT delta FROM mooc_progress_deltas WHERE round_id=$1 AND owner_id=$2 AND connection_id=$3 AND course_ref=$4 AND after_first_click=$5`, round, scope.UserID, scope.ConnectionID, ref, afterFirst).Scan(&prior)
			if err == nil {
				err = json.Unmarshal(prior, &delta)
			} else if errors.Is(err, pgx.ErrNoRows) {
				err = nil
			}
			if err != nil {
				return nil, 0, 0, 0, err
			}
		}
		before := academicJSON(document)
		var at time.Time
		for _, observation := range observations {
			document.merge(observation, delta)
			if observation.node.At.After(at) {
				at = observation.node.At
			}
		}
		after := academicJSON(document)
		if !isNew && bytes.Equal(before, after) {
			unchanged++
			continue
		}
		id, e := moocProgressRecord(ctx, tx, scope.UserID, scope.ConnectionID, ref, after, at)
		if e != nil {
			return nil, 0, 0, 0, e
		}
		if isNew {
			created++
		} else {
			updated++
		}
		if round == "" && len(delta) > 0 {
			round = newID()
			if _, e = tx.Exec(ctx, `INSERT INTO control_rounds(id,status,finished_at) VALUES ($1,'completed',now())`, round); e != nil {
				return nil, 0, 0, 0, storageError(e)
			}
		}
		if round != "" {
			if len(delta) == 0 {
				_, e = tx.Exec(ctx, `DELETE FROM mooc_progress_deltas WHERE round_id=$1 AND owner_id=$2 AND connection_id=$3 AND course_ref=$4 AND after_first_click=$5`, round, scope.UserID, scope.ConnectionID, ref, afterFirst)
			} else {
				_, e = tx.Exec(ctx, `INSERT INTO mooc_progress_deltas(round_id,owner_id,connection_id,course_ref,after_first_click,record_id,observed_at,delta) VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(round_id,owner_id,connection_id,course_ref,after_first_click) DO UPDATE SET observed_at=GREATEST(mooc_progress_deltas.observed_at,EXCLUDED.observed_at),delta=EXCLUDED.delta`, round, scope.UserID, scope.ConnectionID, ref, afterFirst, id, at, []byte(academicJSON(delta)))
			}
			if e != nil {
				return nil, 0, 0, 0, storageError(e)
			}
		}
	}
	return remaining, created, updated, unchanged, nil
}

const moocProgressExampleLimit = 12

func makeMOOCProgressEvent(connection string, recordID int64, at time.Time, document moocProgressDocument, delta moocProgressDelta) model.ControlChange {
	keys := make([]string, 0, len(delta))
	for key := range delta {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	examples := []map[string]any{}
	counts := map[string]int{}
	for _, key := range keys {
		for field := range delta[key] {
			counts[field]++
		}
		if len(examples) >= moocProgressExampleLimit {
			continue
		}
		// Bound each example independently. The complete values stay in the
		// durable delta record and in the authorized course progress archive.
		diff := map[string]moocProgressValueChange{}
		for field, change := range delta[key] {
			if len(change.Before)+len(change.After) <= 256 {
				diff[field] = change
			}
		}
		example := map[string]any{"node_ref": key, "changes": diff}
		position := map[string]json.RawMessage{}
		for _, field := range []string{"sourceTermId", "chapterId", "lessonId", "unitId", "nodeId"} {
			if value := document.Nodes[key].Fields[field]; len(value) > 0 {
				position[field] = value
			}
		}
		if len(position) > 0 {
			example["fields"] = position
		}
		if len(diff) > 0 && len(academicJSON(example)) <= 1024 {
			examples = append(examples, example)
		}
	}
	fields := map[string]any{"course_name": document.Title}
	for key, value := range document.Fields {
		fields[key] = value
	}
	after := academicJSON(map[string]any{"title": "课程学习进度变化", "fields": fields, "changed_nodes": len(keys), "change_counts": counts, "examples": examples, "remaining_nodes": len(keys) - len(examples), "difference_query": "mooc_progress_changes by change_id; current progress in academic_items by course_ref"})
	return model.ControlChange{Operation: string(trigger.Updated), Source: "mooc", Resource: moocProgressDeltaKind, ConnectionID: connection, RecordID: strconv.FormatInt(recordID, 10), After: after, OccurredAt: at}
}
