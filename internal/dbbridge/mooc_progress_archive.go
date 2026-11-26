package dbbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"time"

	"academic/backend/internal/model"
	"github.com/jackc/pgx/v5"
)

// Backfill the current documents from the old node records. Keep the originals
// and their record IDs available for saved evidence and historical runs.
func backfillMOOCProgress(ctx context.Context, tx pgx.Tx) error {
	type documentKey struct{ owner, connection, ref string }
	type entry struct {
		document moocProgressDocument
		at       time.Time
	}
	documents := map[documentKey]entry{}
	rows, err := tx.Query(ctx, `SELECT user_id,connection_id,id,external_id,parent_id,content,observed_at FROM platform_records WHERE source='mooc' AND kind='progress' ORDER BY observed_at,id`)
	if err != nil {
		return storageError(err)
	}
	for rows.Next() {
		var owner, connection string
		row := model.PlatformRecord{Source: "mooc", Kind: "progress"}
		if err = rows.Scan(&owner, &connection, &row.ID, &row.ExternalID, &row.ParentID, &row.Content, &row.ObservedAt); err != nil {
			rows.Close()
			return storageError(err)
		}
		update, ok, err := decodeMOOCProgress(row)
		if err != nil {
			rows.Close()
			return err
		}
		if !ok {
			continue
		}
		key := documentKey{owner, connection, update.ref}
		value, exists := documents[key]
		if !exists {
			value.document = newMOOCProgressDocument(update)
		}
		value.document.merge(update, nil)
		value.at = row.ObservedAt
		documents[key] = value
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return storageError(err)
	}
	for key, value := range documents {
		if _, err = moocProgressRecord(ctx, tx, key.owner, key.connection, key.ref, academicJSON(value.document), value.at); err != nil {
			return err
		}
	}
	return nil
}

// Expose node-shaped observations to the existing academic projection without
// writing individual raw rows. Retain migrated evidence and reuse its logical
// node identity. Updated and new observations cite the course progress document.
func expandMOOCProgress(rows []model.PlatformRecord) ([]model.PlatformRecord, error) {
	type nodeKey struct{ ref, native string }
	legacy := map[nodeKey]model.PlatformRecord{}
	for _, row := range rows {
		if row.Kind != "progress" {
			continue
		}
		update, ok, err := decodeMOOCProgress(row)
		if err != nil {
			return nil, err
		}
		if ok {
			key := nodeKey{update.ref, update.key}
			old, seen := legacy[key]
			if !seen || row.ObservedAt.After(old.ObservedAt) || (row.ObservedAt.Equal(old.ObservedAt) && row.ID > old.ID) {
				legacy[key] = row
			}
		}
	}
	out := make([]model.PlatformRecord, 0, len(rows))
	for _, row := range rows {
		if row.Kind != moocProgressKind {
			out = append(out, row)
			continue
		}
		document, err := readMOOCProgressDocument(row.Content)
		if err != nil {
			return nil, err
		}
		for native, node := range document.Nodes {
			fields := map[string]any{}
			observation := model.PlatformRecord{ID: row.ID, Source: "mooc", Kind: "progress", ParentID: row.ParentID, ExternalID: native, ObservedAt: node.At}
			body := map[string]any{}
			if old, ok := legacy[nodeKey{row.ParentID, native}]; ok {
				if !node.At.After(old.ObservedAt) {
					// The unaltered legacy input already represents this observation.
					continue
				}
				observation.ExternalID, observation.ParentID = old.ExternalID, old.ParentID
				dec := json.NewDecoder(bytes.NewReader(old.Content))
				dec.UseNumber()
				if err = dec.Decode(&body); err != nil {
					return nil, err
				}
				if existing, ok := body["fields"].(map[string]any); ok {
					fields = existing
				}
			}
			for key, value := range document.Fields {
				fields[key] = value
			}
			if document.Title != "" {
				fields["course_name"] = document.Title
			}
			for key, value := range node.Fields {
				fields[key] = value
			}
			body["title"], body["fields"] = node.Title, fields
			observation.Content = academicJSON(body)
			out = append(out, observation)
		}
	}
	return out, nil
}

// Materialize one event per finished round and course. Retain the delta with
// the event so historical readings can distinguish the difference from current
// state. The normal sealing transaction also picks up ordinary course events.
func sealMOOCProgressDeltas(ctx context.Context, tx pgx.Tx, round string) error {
	type pending struct {
		round, owner, connection, ref string
		afterFirst                    bool
		record                        int64
		at                            time.Time
		course                        moocProgressDocument
		delta                         moocProgressDelta
	}
	// Read positions only for the bounded sample and only when those nodes have
	// no subsequent observation. The stored delta remains the source of values.
	rows, err := tx.Query(ctx, `
		SELECT d.round_id, d.owner_id, d.connection_id, d.course_ref, d.after_first_click,
		       d.record_id, d.observed_at, d.delta,
		       jsonb_set(p.content - 'nodes', '{nodes}', COALESCE((
		           SELECT jsonb_object_agg(k.ref, jsonb_build_object('fields', node.value->'fields'))
		           FROM (SELECT ref FROM jsonb_object_keys(d.delta) AS refs(ref)
		                 ORDER BY ref COLLATE "C" LIMIT $2) k
		           CROSS JOIN LATERAL (SELECT p.content->'nodes'->k.ref AS value) node
		           WHERE (node.value->>'at')::timestamptz <= d.observed_at
		       ), '{}'::jsonb)) AS course_identity
		FROM mooc_progress_deltas d
		JOIN control_rounds r ON r.id=d.round_id
		JOIN platform_records p ON p.id=d.record_id
		WHERE d.event_id IS NULL AND r.status<>'refreshing' AND ($1='' OR d.round_id=$1)
		ORDER BY d.round_id,d.owner_id,d.connection_id,d.course_ref`, round, moocProgressExampleLimit)
	if err != nil {
		return storageError(err)
	}
	var deltas []pending
	for rows.Next() {
		var p pending
		var diff, document []byte
		if err = rows.Scan(&p.round, &p.owner, &p.connection, &p.ref, &p.afterFirst, &p.record, &p.at, &diff, &document); err == nil {
			err = json.Unmarshal(document, &p.course)
		}
		if err == nil {
			err = json.Unmarshal(diff, &p.delta)
		}
		if err != nil {
			rows.Close()
			return err
		}
		deltas = append(deltas, p)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return storageError(err)
	}
	for _, p := range deltas {
		change := makeMOOCProgressEvent(p.connection, p.record, p.at, p.course, p.delta)
		change.ID = newID()
		change.After = safeSnapshot(change.After)
		if _, err = tx.Exec(ctx, `INSERT INTO control_events(id,round_id,owner_id,source,payload,after_first_click) VALUES ($1,$2,$3,'mooc',$4,$5)`, change.ID, p.round, p.owner, []byte(academicJSON(change)), p.afterFirst); err != nil {
			return storageError(err)
		}
		if _, err = tx.Exec(ctx, `UPDATE mooc_progress_deltas SET event_id=$1 WHERE round_id=$2 AND owner_id=$3 AND connection_id=$4 AND course_ref=$5 AND after_first_click=$6`, change.ID, p.round, p.owner, p.connection, p.ref, p.afterFirst); err != nil {
			return storageError(err)
		}
	}
	return nil
}

func appendAcademicEvidence(rows []model.PlatformRecord, row model.PlatformRecord) []model.PlatformRecord {
	for _, existing := range rows {
		if existing.ID == row.ID {
			return rows
		}
	}
	return append(rows, row)
}

func appendAcademicRecordID(ids []string, id int64) []string {
	ref := strconv.FormatInt(id, 10)
	for _, existing := range ids {
		if existing == ref {
			return ids
		}
	}
	return append(ids, ref)
}
