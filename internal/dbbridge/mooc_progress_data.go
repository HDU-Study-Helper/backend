package dbbridge

// The lateral expansion exposes one field difference at a time. Item and
// connection filters use the same account scope as other archive datasets.
func moocProgressChangesDataset() dataDataset {
	return dataDataset{
		from: `mooc_progress_deltas a JOIN platform_connections c ON c.user_id=a.owner_id AND c.id=a.connection_id
JOIN users u ON u.id=a.owner_id
CROSS JOIN LATERAL jsonb_each(a.delta) n(node_ref,changes)
CROSS JOIN LATERAL jsonb_each(n.changes) d(field,diff)`,
		order: "a.event_id,n.node_ref,d.field", key: "jsonb_build_array(a.event_id,n.node_ref,d.field)::text",
		where: []string{"a.owner_id=$1", "c.enabled", "c.state='active'", "c.source='mooc'", "NOT u.disabled", "a.event_id IS NOT NULL"},
		fields: map[string]string{
			"change_id": "a.event_id", "round_id": "a.round_id", "connection_id": "a.connection_id",
			"course_ref": "a.course_ref", "record_id": "a.record_id::text", "node_ref": "n.node_ref", "field": "d.field",
			"before": "(d.diff->'before')::text", "after": "(d.diff->'after')::text", "observed_at": "a.observed_at",
		},
		times: map[string]bool{"observed_at": true},
		names: []string{"change_id", "round_id", "connection_id", "course_ref", "record_id", "node_ref", "field", "before", "after", "observed_at"},
	}
}
