package dbbridge

import (
	"context"
	"fmt"
	"testing"

	"academic/backend/internal/model"
	"github.com/jackc/pgx/v5"
)

func TestPostgresControlCourseWithoutCatalog(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	repo := db.Control()
	owner := fixtureUser(t, db, "course-without-catalog", model.RoleUser)
	first := activeAcademicConnection(t, db, owner.ID, "mooc")
	second := activeAcademicConnection(t, db, owner.ID, "mooc")
	round, err := repo.StartRound(ctx, "test")
	must(t, err)

	for _, fixture := range []struct {
		connection, term string
		count            int
	}{{first, "enrolled", 239}, {first, "other-enrollment", 1}, {second, "enrolled", 1}} {
		ref := academicRef("mooc", "native-course", "", fixture.term)
		changes := make([]model.ControlChange, 0, fixture.count)
		for i := 0; i < fixture.count; i++ {
			fields := map[string]any{
				"course_name":   "Same course name",
				"routeCourseId": "native-course",
				"routeTermId":   fixture.term,
				"courseId":      "source-course",
				"termId":        "source-term",
				"sourceTermId":  "source-term",
			}
			row := academicFixture(int64(i+1), "mooc", "progress", fmt.Sprintf("%s-%d", fixture.term, i), ref, "Progress", fields)
			insertAcademicFixture(t, db, owner.ID, fixture.connection, row)
			changes = append(changes, model.ControlChange{ConnectionID: fixture.connection, Resource: "progress", After: row.Content})
		}
		controlCourseEvents(t, db, round, owner.ID, "mooc", changes)
	}
	for _, connection := range []string{first, second} {
		must(t, db.transaction(ctx, func(tx pgx.Tx) error { return syncAcademicConnection(ctx, tx, owner.ID, connection) }))
	}
	must(t, repo.FinishRound(ctx, round, nil, false))
	must(t, repo.Seal(ctx))

	batches := controlCourseBatches(t, db, round)
	if len(batches) != 3 {
		t.Fatalf("expected independent batches per connection and enrolled term, got %d", len(batches))
	}
	ref := academicRef("mooc", "native-course", "", "enrolled")
	var count int
	for _, batch := range batches {
		if batch.Status != "pending" || batch.Scope.Kind != "course" || batch.Scope.OfferingID != "" {
			t.Fatalf("course metadata unexpectedly required or fabricated: %+v", batch.Scope)
		}
		if batch.Scope.ConnectionID == first && batch.Scope.CourseRef == ref {
			count += batch.Count
		}
	}
	if count != 239 {
		t.Fatalf("same course was fragmented: %d events in target course batch", count)
	}
	items, err := db.Academic().Items(ctx, owner.ID, model.AcademicQuery{Source: "mooc", ConnectionID: first, CourseRef: ref})
	must(t, err)
	if len(items) != 20 {
		t.Fatalf("expected a full page without offering metadata, got %d items", len(items))
	}
	for _, item := range items {
		if item.CourseRef != ref || item.NativeTermID != "enrolled" || item.SourceTermID != "source-term" || item.OfferingID != "" {
			t.Fatalf("item escaped the owner route: %+v", item)
		}
	}
}
