package agent

import (
	"encoding/json"
	"testing"
)

func TestStripJSONCodeFence(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain", `{"status":"COMPLETED"}`, `{"status":"COMPLETED"}`},
		{"padded", "  \n{\"status\":\"COMPLETED\"}\n ", `{"status":"COMPLETED"}`},
		{"json_fence", "```json\n{\"status\":\"COMPLETED\"}\n```", `{"status":"COMPLETED"}`},
		{"upper_json_fence", "```JSON\n{\"status\":\"COMPLETED\"}\n```", `{"status":"COMPLETED"}`},
		{"plain_fence", "```\n{\"status\":\"COMPLETED\"}\n```", `{"status":"COMPLETED"}`},
		{"prose_rejected", "Here is the JSON:\n```json\n{\"status\":\"COMPLETED\"}\n```", "Here is the JSON:\n```json\n{\"status\":\"COMPLETED\"}\n```"},
		{"other_lang_rejected", "```python\n{\"status\":\"COMPLETED\"}\n```", "```python\n{\"status\":\"COMPLETED\"}\n```"},
		{"malformed_rejected", "```json\n{\"status\":\n```", "```json\n{\"status\":\n```"},
		{"array_rejected", "```json\n[1,2,3]\n```", "```json\n[1,2,3]\n```"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripJSONCodeFence(tc.in); got != tc.want {
				t.Fatalf("stripJSONCodeFence(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestNormalizeJSONObject(t *testing.T) {
	if got := normalizeJSONObject("以下是查询结果：\n```json\n{\"status\":\"COMPLETED\",\"summary\":\"ok\"}\n```\n完成。"); got != `{"status":"COMPLETED","summary":"ok"}` {
		t.Fatalf("unexpected extraction: %q", got)
	}
	if got := normalizeJSONObject(`{"a":1} and {"b":2}`); got != `{"a":1} and {"b":2}` {
		t.Fatalf("must not pick between multiple objects: %q", got)
	}
	if got := normalizeJSONObject(`{"text":"contains } brace inside string"} trailing`); got != `{"text":"contains } brace inside string"}` {
		t.Fatalf("brace inside string broke extractor: %q", got)
	}
}

func TestNormalizeWorkerOutputChBTextBackfill(t *testing.T) {
	raw := `{"status":"COMPLETED","summary":"已核查本课作业，近期无即将截止项。","artifacts":[{"type":"SUMMARY","data":"本课近期**没有即将截止**的作业。"}]}`
	got := normalizeWorkerOutput(true)(raw)
	var m map[string]any
	if err := json.Unmarshal([]byte(got), &m); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if m["text"] != "本课近期**没有即将截止**的作业。" {
		t.Fatalf("expected SUMMARY data fallback for text, got %#v", m["text"])
	}

	rawSummaryOnly := `{"status":"COMPLETED","summary":"已核查本课作业。"}`
	got2 := normalizeWorkerOutput(true)(rawSummaryOnly)
	var m2 map[string]any
	_ = json.Unmarshal([]byte(got2), &m2)
	if m2["text"] != "已核查本课作业。" {
		t.Fatalf("expected summary fallback for text, got %#v", m2["text"])
	}

	// Non-ChB must not inject text.
	gotChA := normalizeWorkerOutput(false)(rawSummaryOnly)
	var m3 map[string]any
	_ = json.Unmarshal([]byte(gotChA), &m3)
	if _, exists := m3["text"]; exists {
		t.Fatalf("ChA output should not inject text: %s", gotChA)
	}

	// Missing both text and summary stays unchanged so validator still rejects.
	empty := `{"status":"COMPLETED"}`
	if gotEmpty := normalizeWorkerOutput(true)(empty); gotEmpty != empty {
		t.Fatalf("expected unchanged output when no summary/SUMMARY, got %q", gotEmpty)
	}
}
