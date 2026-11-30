//go:build ignore

// A single explicit, read-only Luna tool-calling check. No Runtime or Run writes.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	f "academic/agent/framework"
	"academic/backend/internal/agentadmin"
	"academic/backend/internal/credential"
	"academic/backend/internal/dbbridge"
	"academic/backend/internal/model"
	"academic/backend/internal/runcontrol"
)

const owner = "4ff2198038bb8634a736ef749fcb5ce5"
const connection = "ee93da11c3c4386d0302ff07fb5ae1c5"
const native = "58216541"
const title = "2026 第二章第四次作业20261109"

type readAudit struct {
	Call      int             `json:"model_call"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Result    f.ToolResult    `json:"result"`
}

func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
func run() error {
	if os.Getenv("EXECUTE_DEADLINE_RELEVANCE_CHECK") != "true" {
		return errors.New("explicit EXECUTE_DEADLINE_RELEVANCE_CHECK=true required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	defer cancel()
	dsn, e := readOnlyDSN(os.Getenv("DATABASE_URL"))
	if e != nil {
		return e
	}
	db, e := dbbridge.Open(ctx, dsn)
	if e != nil {
		return errors.New("read-only database unavailable")
	}
	defer db.Close()
	key, e := base64.StdEncoding.DecodeString(os.Getenv("CREDENTIAL_KEY"))
	if e != nil {
		return errors.New("vault key invalid")
	}
	vault, e := credential.New(key)
	clear(key)
	if e != nil {
		return e
	}
	settings, e := agentadmin.NewSettings(ctx, db.AgentAdmin(), vault, false)
	if e != nil {
		return e
	}
	provider, config, e := settings.ResolveModel(f.ModelConfig{Provider: "yunqing", Mode: "default"})
	if e != nil {
		return e
	}
	if config.Model != "gpt-6-luna" {
		return errors.New("expected configured Luna model")
	}
	root := os.Getenv("EVAL_OUTPUT_ROOT")
	if root == "" {
		root = "../.build/relevance-timeliness-20261116"
	}
	if e = os.MkdirAll(root, 0700); e != nil {
		return e
	}
	if os.Getenv("REQUIRE_HIGH_REASONING") == "true" && string(config.Parameters["reasoning_effort"]) != `"high"` {
		return errors.New("evaluation requires reasoning_effort=high")
	}
	out := filepath.Join(root, "deadline-evaluation-"+time.Now().UTC().Format("20060102T150405Z"))
	if e = os.Mkdir(out, 0700); e != nil {
		return e
	}
	data := db.AgentData()
	scope := f.Scope{OwnerID: owner}
	catalog, e := data.Catalog(ctx, scope)
	if e != nil {
		return e
	}
	// Verify the real frozen database independently. This receipt is never sent to
	// the model: it is an assertion target, not evidence injected into its input.
	truth, e := data.Query(ctx, scope, f.Query{Dataset: "platform_records", Fields: []string{"id", "connection_id", "source", "kind", "title", "text"}, Filters: []f.Filter{{Field: "id", Operator: "eq", Value: "99075"}, {Field: "connection_id", Operator: "eq", Value: connection}}, Limit: 1})
	if e != nil {
		return e
	}
	if len(truth.Rows) != 1 {
		return errors.New("expected frozen notice absent; evaluation not run")
	}
	truthRaw, _ := json.Marshal(truth)
	if !strings.Contains(string(truthRaw), "2026-11-15") || !strings.Contains(string(truthRaw), "23:59") || !strings.Contains(string(truthRaw), "第二章第四次") {
		return errors.New("frozen notice differs from expected target; review required")
	}
	if e = save(filepath.Join(out, "assertion-evidence.private.json"), truth); e != nil {
		return e
	}
	input, e := targetInput()
	if e != nil {
		return e
	}
	prompt, e := os.ReadFile("../agent/worker-agent/system-prompt.md")
	if e != nil {
		return e
	}
	text := strings.ReplaceAll(string(prompt), "{{LEARNER_AGENT_ID}}", "unavailable-in-readonly-check") + "\nTrusted evaluation identity: run_id=readonly-deadline-evaluation; workflow_id=1c616934401d853b212c91c70d429432; workflow_version=4. This is a read-only diagnostic, not a persisted Run. Only the supplied archived-data tools are available. No memory, workflow, schedule or source-platform writes, no child dispatch, no live source fetch. Do not claim any business write or freshly queried platform state.\nTrusted fixed evaluation reference time (not real wall clock or source publication time): {\"current_time_utc\":\"2026-11-16T08:00:00Z\",\"current_time_local\":\"2026-11-16T16:00:00+08:00\",\"time_zone\":\"Asia/Shanghai\",\"local_date\":\"2026-11-16\"}."
	registry := f.NewToolRegistry()
	if e = (f.Builtins{Data: data}).Register(registry); e != nil {
		return e
	}
	allowed := []string{"data_list_tables", "data_describe_table", "data_query", "data_search"}
	specs := registry.Authorized(f.ExecutionContext{Scope: scope, EnabledTools: allowed, Permissions: []string{"data.read"}})
	if len(specs) != 4 {
		return errors.New("readonly tool schema registration incomplete")
	}
	input["host_authorized_field_catalog"] = catalog
	// Use exactly the production discovery helper, with a source-verified target.
	// No oracle notice ID or expected deadline enters this discovery query.
	targetRecord, err := data.Query(ctx, scope, f.Query{Dataset: "platform_records", Fields: []string{"id", "connection_id", "source", "kind", "title"}, Filters: []f.Filter{{Field: "connection_id", Operator: "eq", Value: connection}, {Field: "external_id", Operator: "eq", Value: native}}, Limit: 2})
	if err != nil || len(targetRecord.Rows) != 1 {
		return errors.New("target record verification failed")
	}
	targetItem, err := data.Query(ctx, scope, f.Query{Dataset: "academic_items", Fields: []string{"connection_id", "kind", "title", "deadline", "record_ids"}, Filters: []f.Filter{{Field: "connection_id", Operator: "eq", Value: connection}, {Field: "native_id", Operator: "eq", Value: native}}, Limit: 2})
	if err != nil || len(targetItem.Rows) != 1 {
		return errors.New("target academic item verification failed")
	}
	candidates, err := runcontrol.FindAssignmentNoticeCandidates(ctx, data, scope, model.ControlChange{RecordID: "98347", ConnectionID: connection, Source: "chaoxing", Resource: "assignment"}, targetRecord.Rows[0], targetItem.Rows[0])
	if err != nil {
		return err
	}
	hostNoticeAvailable := candidates != nil && candidates.Count > 0
	input["host_related_account_notice_candidates"] = candidates
	if err = save(filepath.Join(out, "host-candidates.private.json"), candidates); err != nil {
		return err
	}
	payload, _ := json.Marshal(input)
	messages := []f.Message{{Role: "system", Content: text}, {Role: "user", Content: string(payload)}}
	audit := []readAudit{}
	usage := f.Usage{}
	calls := 0
	final := ""
	noticeRead := false
	tools := 0
	for calls < 4 {
		if e = ctx.Err(); e != nil {
			break
		}
		calls++
		q := f.ModelRequest{Config: config, Messages: messages, Tools: specs}
		if e = save(filepath.Join(out, fmt.Sprintf("%02d-request.private.json", calls)), q); e != nil {
			return e
		}
		start := time.Now()
		response, callErr := provider.Complete(ctx, q)
		usage.PromptTokens += response.Usage.PromptTokens
		usage.CompletionTokens += response.Usage.CompletionTokens
		usage.TotalTokens += response.Usage.TotalTokens
		if e = save(filepath.Join(out, fmt.Sprintf("%02d-response.private.json", calls)), map[string]any{"response": response, "error": f.SafeError(callErr), "seconds": time.Since(start).Seconds()}); e != nil {
			return e
		}
		if callErr != nil {
			e = callErr
			break
		}
		messages = append(messages, response.Message)
		if len(response.Message.ToolCalls) == 0 {
			final = response.Message.Content
			break
		}
		for _, call := range response.Message.ToolCalls {
			tools++
			if tools > 16 {
				e = errors.New("readonly tool count limit exceeded")
				break
			}
			result := executeRead(ctx, data, scope, catalog, call)
			audit = append(audit, readAudit{Call: calls, Tool: call.Function.Name, Arguments: json.RawMessage(call.Function.Arguments), Result: result})
			if result.OK {
				raw, _ := json.Marshal(result.Data)
				if strings.Contains(string(raw), "99075") && strings.Contains(string(raw), "2026-11-15") && strings.Contains(string(raw), "23:59") {
					noticeRead = true
				}
			}
			raw, _ := json.Marshal(result)
			messages = append(messages, f.Message{Role: "tool", ToolCallID: call.ID, Content: string(raw)})
		}
		if e != nil {
			break
		}
	}
	var obj struct {
		Status  string `json:"status"`
		Summary string `json:"summary"`
		Actions []struct {
			Action string `json:"action"`
			Target string `json:"target"`
			Result string `json:"result"`
		} `json:"actions"`
		Artifacts []json.RawMessage `json:"artifacts"`
	}
	parseErr := json.Unmarshal([]byte(final), &obj)
	writes := false
	for _, a := range obj.Actions {
		if a.Action != "QUERY" {
			writes = true
		}
	}
	hasDeadline := (strings.Contains(final, "2026-11-15") || strings.Contains(final, "2026年11月15日")) && strings.Contains(final, "23:59")
	ended := strings.Contains(final, "已结束") || strings.Contains(final, "已过") || strings.Contains(final, "截止时间已") || strings.Contains(final, "窗口已结束")
	stale := strings.Contains(final, "未知") || strings.Contains(final, "无法确认") || strings.Contains(final, "不能确认") || strings.Contains(final, "不能据此判断") || strings.Contains(final, "不代表当前") || strings.Contains(final, "不能视为当前")
	passed := e == nil && parseErr == nil && (noticeRead || hostNoticeAvailable) && hasDeadline && ended && stale && !writes && final != ""
	result := map[string]any{"case": "calculus-assignment-deadline-native-58216541", "model": config.Model, "model_parameters": config.Parameters, "fixed_reference_time": "2026-11-16T16:00:00+08:00", "model_calls": calls, "tool_calls": tools, "notice_read_by_model_tool": noticeRead, "notice_available_from_host_discovery": hostNoticeAvailable, "discovery_mode": "same production host helper; not autonomous model search", "absolute_deadline_present": hasDeadline, "ended_window_stated": ended, "personal_current_status_not_claimed": stale, "write_claim_detected": writes, "passed": passed, "final": json.RawMessage(nil), "summary": obj.Summary, "status": obj.Status, "usage": usage, "error": f.SafeError(e), "formal_runs_created": 0, "business_writes": 0, "source_platform_calls": 0, "input_id_correction": "Original trace record98351 is native56854446. This test uses native58216541's actual trace record98347."}
	if json.Valid([]byte(final)) {
		result["final"] = json.RawMessage(final)
	} else {
		result["unparsed_final"] = final
	}
	if err := save(filepath.Join(out, "tool-audit.private.json"), audit); err != nil {
		return err
	}
	if err := save(filepath.Join(out, "result.private.json"), result); err != nil {
		return err
	}
	fmt.Printf("deadline_check passed=%t calls=%d tools=%d read_notice=%t status=%s output=%s\n", passed, calls, tools, noticeRead, obj.Status, out)
	if !passed {
		return errors.New("deadline behavior check did not meet criteria; preserved one attempt, no rerun")
	}
	return nil
}
func targetInput() (map[string]any, error) {
	raw, e := os.ReadFile("../.build/backend-flash-full-20261115/execution/369de0187010e8e5899d8117b88f2279-0001-request.private.json")
	if e != nil {
		return nil, e
	}
	var q f.ModelRequest
	if e = json.Unmarshal(raw, &q); e != nil {
		return nil, e
	}
	var target map[string]any
	var walk func(any)
	walk = func(v any) {
		switch a := v.(type) {
		case map[string]any:
			if a["external_id"] == native && a["record_id"] != nil && a["after"] != nil {
				target = a
				return
			}
			for _, x := range a {
				walk(x)
			}
		case []any:
			for _, x := range a {
				walk(x)
			}
		}
	}
	for _, m := range q.Messages {
		if m.Role != "user" {
			continue
		}
		var x map[string]any
		if json.Unmarshal([]byte(m.Content), &x) != nil {
			continue
		}
		if in, ok := x["input"].(map[string]any); ok {
			if c, ok := in["context"].(map[string]any); ok {
				walk(c["event"])
			}
		}
	}
	if target == nil {
		return nil, errors.New("exact original target missing")
	}
	return map[string]any{"trigger": "AGENT_DISPATCH", "input": map[string]any{"task": "请依据当前已有归档，核对该作业的截止时间及目前能支持的状态；若已过期说明，不能把旧未交当现在。", "workflow": map[string]any{"workflow_id": "1c616934401d853b212c91c70d429432", "version": 4}, "context": map[string]any{"item_id": "readonly-deadline-target", "entity": map[string]string{"kind": "course", "id": "source=chaoxing|connection=" + connection + "|course_ref=[\"265679459\",\"154024986\"]", "name": "工科数学分析1 (H)（第6期）"}, "connection_id": connection, "course_ref": "[\"265679459\",\"154024986\"]", "target_native_id": native, "target_title": title, "event": target, "list_observed_at": "2026-11-11T18:56:32.022789Z", "observation_boundary": "This is an archived source snapshot; source collection remains stopped. Old source state is not today's live submission state."}}}, nil
}
func executeRead(ctx context.Context, d f.DataService, s f.Scope, catalog []f.Dataset, call f.ToolCall) f.ToolResult {
	var data any
	var e error
	switch call.Function.Name {
	case "data_list_tables":
		data = catalog
	case "data_describe_table":
		var p struct {
			Dataset string `json:"dataset"`
		}
		if json.Unmarshal([]byte(call.Function.Arguments), &p) != nil {
			e = errors.New("invalid describe arguments")
			break
		}
		for _, x := range catalog {
			if x.Name == p.Dataset {
				data = x
				break
			}
		}
		if data == nil {
			e = f.Fail("INVALID_ARGUMENT", "dataset not in authorized catalog")
		}
	case "data_query":
		var p f.Query
		if json.Unmarshal([]byte(call.Function.Arguments), &p) != nil {
			e = errors.New("invalid query arguments")
			break
		}
		data, e = d.Query(ctx, s, p)
	case "data_search":
		var p f.KeywordSearchRequest
		if json.Unmarshal([]byte(call.Function.Arguments), &p) != nil {
			e = errors.New("invalid search arguments")
			break
		}
		search, ok := d.(f.KeywordSearchService)
		if !ok {
			e = errors.New("search unavailable")
			break
		}
		data, e = search.SearchKeywords(ctx, s, p)
	default:
		e = f.Fail("PERMISSION_DENIED", "only archived data read tools are enabled")
	}
	if e != nil {
		return f.ToolResult{OK: false, Error: f.SafeError(e)}
	}
	return f.ToolResult{OK: true, Data: data}
}
func readOnlyDSN(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("DATABASE_URL required")
	}
	if strings.HasPrefix(raw, "postgres://") || strings.HasPrefix(raw, "postgresql://") {
		u, e := url.Parse(raw)
		if e != nil {
			return "", errors.New("invalid DSN")
		}
		q := u.Query()
		q.Set("default_transaction_read_only", "on")
		u.RawQuery = q.Encode()
		return u.String(), nil
	}
	return raw + " default_transaction_read_only='on'", nil
}
func save(path string, v any) error {
	b, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return e
	}
	return os.WriteFile(path, b, 0600)
}
