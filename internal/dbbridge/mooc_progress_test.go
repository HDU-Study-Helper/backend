package dbbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	f "academic/agent/framework"
	"academic/backend/internal/model"
	"github.com/jackc/pgx/v5"
)

func moocProgressFixture(term, sourceTerm, node string, at time.Time, fields map[string]any) model.PlatformRecord {
	identity := map[string]any{"routeCourseId": "course", "routeTermId": term, "sourceTermId": sourceTerm, "course_name": "MOOC fixture", "unitId": node, "nodeId": node, "lessonId": "lesson", "chapterId": "chapter", "catalog_node_type": "unit"}
	for key, value := range fields {
		identity[key] = value
	}
	row := academicFixture(1, "mooc", "progress", academicRef("mooc", "course", "", sourceTerm)+"-"+node, academicRef("mooc", "course", "", term), node, identity)
	row.ObservedAt = at
	return row
}

func TestMOOCProgressCommitAndSeal(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	owner := fixtureUser(t, db, "mooc-progress", model.RoleUser)
	other := fixtureUser(t, db, "mooc-progress-other", model.RoleUser)
	connection := activeAcademicConnection(t, db, owner.ID, "mooc")
	scope := model.DWSScope{UserID: owner.ID, ConnectionID: connection}
	platforms, controls := db.Platforms(), db.Control()
	lease, err := platforms.Acquire(ctx, scope)
	must(t, err)
	at := time.Now().UTC().Truncate(time.Microsecond)
	ref := academicRef("mooc", "course", "", "route")
	start := func() (string, context.Context) {
		id, err := controls.StartRound(ctx, "fixture")
		must(t, err)
		return id, model.WithControlRound(ctx, id)
	}
	commit := func(c context.Context, cursor string, rows ...model.PlatformRecord) {
		must(t, platforms.Commit(c, lease, "progress", rows, nil, []byte(cursor)))
	}
	count := func(want int, query string, args ...any) {
		t.Helper()
		var got int
		must(t, db.pool.QueryRow(ctx, query, args...).Scan(&got))
		if got != want {
			t.Fatalf("got %d, want %d for %s", got, want, query)
		}
	}
	read := func() moocProgressDocument {
		var raw []byte
		must(t, db.pool.QueryRow(ctx, `SELECT content FROM platform_records WHERE user_id=$1 AND connection_id=$2 AND kind='course_progress' AND external_id=$3`, owner.ID, connection, ref).Scan(&raw))
		doc, err := readMOOCProgressDocument(raw)
		must(t, err)
		return doc
	}
	round, roundCtx := start()
	rows := make([]model.PlatformRecord, 239)
	for index := range rows {
		rows[index] = moocProgressFixture("route", "route", fmt.Sprint(index), at, map[string]any{"completePercent": 0, "finished": false, "replyCount": nil})
	}
	commit(roundCtx, "page-1", rows[:120]...)
	commit(roundCtx, "page-2", rows[120:]...)
	must(t, controls.FinishRound(ctx, round, nil, false))
	must(t, controls.Seal(ctx))
	count(1, `SELECT count(*) FROM platform_records WHERE user_id=$1`, owner.ID)
	count(0, `SELECT count(*) FROM control_events WHERE round_id=$1`, round)
	if got := len(read().Nodes); got != 239 {
		t.Fatalf("expected 239 baseline nodes, got %d", got)
	}

	round, roundCtx = start()
	update := func(node string, percent int, offset time.Duration) model.PlatformRecord {
		return moocProgressFixture("route", "route", node, at.Add(offset), map[string]any{"completePercent": percent})
	}
	commit(roundCtx, "page-3", update("0", 10, time.Second), update("1", 30, time.Second))
	commit(roundCtx, "page-4", update("0", 20, 2*time.Second), update("1", 0, 2*time.Second))
	// Reobserving the same values later leaves the current document and diff intact.
	commit(roundCtx, "page-5", update("0", 20, 3*time.Second))
	notice := academicFixture(100, "mooc", "notice", "notice-1", ref, "Independent notice", map[string]any{"courseId": "course", "termId": "route"})
	must(t, platforms.Commit(roundCtx, lease, "notice", []model.PlatformRecord{notice}, nil, nil))
	must(t, controls.Seal(ctx))
	count(0, `SELECT count(*) FROM control_batches WHERE round_id=$1`, round)
	must(t, controls.FinishRound(ctx, round, nil, false))
	must(t, controls.Seal(ctx))
	must(t, controls.Seal(ctx))
	batches := controlCourseBatches(t, db, round)
	if len(batches) != 1 || batches[0].Count != 2 || batches[0].Scope.CourseRef != ref {
		t.Fatalf("expected one course batch with a diff and a notice: %+v", batches)
	}
	var change model.ControlChange
	for _, event := range batches[0].Changes {
		if event.Resource == model.MOOCProgressDeltaResource {
			change = event
		}
	}
	if change.ID == "" || len(change.After) > 2048 {
		t.Fatalf("expected one compact progress event: %+v", change)
	}
	var snapshot struct {
		Examples []struct {
			Fields map[string]string `json:"fields"`
		} `json:"examples"`
	}
	must(t, json.Unmarshal(change.After, &snapshot))
	if len(snapshot.Examples) != 1 || snapshot.Examples[0].Fields["sourceTermId"] != "route" || snapshot.Examples[0].Fields["chapterId"] != "chapter" || snapshot.Examples[0].Fields["lessonId"] != "lesson" || snapshot.Examples[0].Fields["unitId"] != "0" {
		t.Fatalf("progress sample is missing its directory position: %+v", snapshot.Examples)
	}
	query := f.Query{Dataset: "mooc_progress_changes", Fields: []string{"before", "after", "field"}, Filters: []f.Filter{{Field: "change_id", Operator: "eq", Value: change.ID}}, Limit: 10}
	data, err := db.AgentData().Query(ctx, f.Scope{OwnerID: owner.ID}, query)
	must(t, err)
	if len(data.Rows) != 1 || data.Rows[0]["before"] != "0" || data.Rows[0]["after"] != "20" || data.Rows[0]["field"] != "completePercent" {
		t.Fatalf("wrong net delta: %+v", data)
	}
	foreign, err := db.AgentData().Query(ctx, f.Scope{OwnerID: other.ID}, query)
	must(t, err)
	if len(foreign.Rows) != 0 {
		t.Fatal("progress changes escaped owner scope")
	}
	var items []model.AcademicItem
	for offset := 0; offset < 300; offset += 100 {
		page, err := db.Academic().Items(ctx, owner.ID, model.AcademicQuery{Source: "mooc", ConnectionID: connection, CourseRef: ref, Kind: "progress", Limit: 100, Offset: offset})
		must(t, err)
		items = append(items, page...)
	}
	if len(items) != 239 {
		t.Fatalf("projection lost nodes: %d", len(items))
	}
	for _, item := range items {
		var state map[string]json.RawMessage
		must(t, json.Unmarshal(item.PersonalState, &state))
		want := "0"
		if item.UnitID == "0" {
			want = "20"
		}
		if string(state["completePercent"]) != want || string(state["finished"]) != "false" || string(state["replyCount"]) != "null" || len(item.RecordIDs) != 1 || item.RecordIDs[0] != change.RecordID {
			t.Fatalf("partial update or record linkage failed: %s %+v", item.UnitID, state)
		}
	}
	// A failed checkpoint write must roll back both the current document and delta.
	_, err = db.pool.Exec(ctx, `ALTER TABLE platform_checkpoints ADD CHECK (cursor <> '\x72656a656374'::bytea)`)
	must(t, err)
	round, roundCtx = start()
	if err = platforms.Commit(roundCtx, lease, "progress", []model.PlatformRecord{update("0", 99, 4*time.Second)}, nil, []byte("reject")); err == nil {
		t.Fatal("checkpoint failure should fail the page")
	}
	state, err := platforms.Load(ctx, lease, "progress")
	must(t, err)
	if string(state.Cursor) != "page-5" || string(read().Nodes[rows[0].ExternalID].Fields["completePercent"]) != "20" {
		t.Fatal("failed page changed progress or checkpoint")
	}
	count(0, `SELECT count(*) FROM mooc_progress_deltas WHERE round_id=$1`, round)
}

func TestMOOCProgressMergesPartialAssessmentTimes(t *testing.T) {
	at := time.Now().UTC()
	first := moocProgressFixture("term", "term", "quiz", at, map[string]any{
		"assessment_time_fields": map[string]any{
			"node": map[string]any{"releaseTime": 1791000000},
			"test": map[string]any{"submitEndTime": 1792000000, "evaluateEnd": 1793000000},
		},
	})
	next := moocProgressFixture("term", "term", "quiz", at.Add(time.Second), map[string]any{
		"assessment_time_fields": map[string]any{"test": map[string]any{"submitEndTime": 1792500000}},
	})
	before, ok, err := decodeMOOCProgress(first)
	must(t, err)
	if !ok {
		t.Fatal("could not decode baseline")
	}
	after, ok, err := decodeMOOCProgress(next)
	must(t, err)
	if !ok {
		t.Fatal("could not decode partial update")
	}
	doc := newMOOCProgressDocument(before)
	delta := moocProgressDelta{}
	doc.merge(before, delta)
	doc.merge(after, delta)
	want := json.RawMessage(`{"node":{"releaseTime":1791000000},"test":{"submitEndTime":1792500000,"evaluateEnd":1793000000}}`)
	if got := delta[before.key]["assessment_time_fields"].After; !sameProgressValue(got, want) {
		t.Fatalf("partial update removed existing assessment fields: %s", got)
	}
}

func TestMOOCProgressV20BackfillPreservesLegacyEvidence(t *testing.T) {
	db := testDBVersion(t, 19)
	ctx := context.Background()
	owner := fixtureUser(t, db, "legacy-progress", model.RoleUser)
	connection := activeAcademicConnection(t, db, owner.ID, "mooc")
	at := time.Now().UTC().Truncate(time.Microsecond)
	rows := []model.PlatformRecord{
		moocProgressFixture("term", "term", "shared", at, map[string]any{"completePercent": 0}),
		moocProgressFixture("term", "source-term", "shared", at, map[string]any{"completePercent": 25}),
		moocProgressFixture("other-term", "term", "shared", at, map[string]any{"completePercent": 50}),
	}
	for _, row := range rows {
		insertAcademicFixture(t, db, owner.ID, connection, row)
	}
	must(t, db.Migrate(ctx))
	must(t, db.Migrate(ctx))
	var documents, originals, events int
	must(t, db.pool.QueryRow(ctx, `SELECT count(*) FILTER(WHERE kind='course_progress'),count(*) FILTER(WHERE kind='progress'),(SELECT count(*) FROM control_events) FROM platform_records WHERE user_id=$1`, owner.ID).Scan(&documents, &originals, &events))
	if documents != 2 || originals != 3 || events != 0 {
		t.Fatalf("unexpected backfill result: %d documents, %d originals, %d events", documents, originals, events)
	}
	must(t, db.transaction(ctx, func(tx pgx.Tx) error { return syncAcademicConnection(ctx, tx, owner.ID, connection) }))
	query := model.AcademicQuery{Source: "mooc", ConnectionID: connection, CourseRef: rows[0].ParentID}
	before, err := db.Academic().Items(ctx, owner.ID, query)
	must(t, err)
	if len(before) != 2 {
		t.Fatalf("reference term collapsed into owner term: %d", len(before))
	}
	lease, err := db.Platforms().Acquire(ctx, model.DWSScope{UserID: owner.ID, ConnectionID: connection})
	must(t, err)
	update := moocProgressFixture("term", "term", "shared", at.Add(time.Second), map[string]any{"completePercent": 75})
	must(t, db.Platforms().Commit(ctx, lease, "progress", []model.PlatformRecord{update}, nil, nil))
	after, err := db.Academic().Items(ctx, owner.ID, query)
	must(t, err)
	for _, item := range after {
		if item.SourceTermID == "term" {
			var state map[string]json.RawMessage
			must(t, json.Unmarshal(item.PersonalState, &state))
			original := before[0]
			if original.SourceTermID != "term" {
				original = before[1]
			}
			if item.ID != original.ID || len(item.RecordIDs) != 2 || item.RecordIDs[0] != original.RecordIDs[0] || string(state["completePercent"]) != "75" {
				t.Fatalf("legacy evidence/current state mismatch: %+v", item)
			}
		}
	}
}
