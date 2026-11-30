//go:build ignore

// Explicit read-only model evaluation. It never creates Runs, edits workflows,
// activates queues or calls a business tool. Historical private evidence stays local.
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
	"sort"
	"strings"
	"time"

	f "academic/agent/framework"
	"academic/backend/internal/agentadmin"
	"academic/backend/internal/credential"
	"academic/backend/internal/dbbridge"
)

type evalCase struct {
	Name, RunID, Expected string
	Synthetic             bool
	Input                 any
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	if os.Getenv("EXECUTE_RELEVANCE_CHECK") != "true" {
		return errors.New("explicit EXECUTE_RELEVANCE_CHECK=true required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	dsn := os.Getenv("DATABASE_URL")
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, e := url.Parse(dsn)
		if e != nil {
			return errors.New("invalid DSN")
		}
		v := u.Query()
		v.Set("default_transaction_read_only", "on")
		u.RawQuery = v.Encode()
		dsn = u.String()
	} else {
		dsn += " default_transaction_read_only='on'"
	}
	db, err := dbbridge.Open(ctx, dsn)
	if err != nil {
		return errors.New("database unavailable")
	}
	defer db.Close()
	key, err := base64.StdEncoding.DecodeString(os.Getenv("CREDENTIAL_KEY"))
	if err != nil {
		return errors.New("invalid vault key")
	}
	vault, err := credential.New(key)
	clear(key)
	if err != nil {
		return err
	}
	settings, err := agentadmin.NewSettings(ctx, db.AgentAdmin(), vault, false)
	if err != nil {
		return err
	}
	provider, config, err := settings.ResolveModel(f.ModelConfig{Provider: "yunqing", Mode: "default"})
	if err != nil {
		return err
	}
	root := os.Getenv("EVAL_OUTPUT_ROOT")
	if root == "" {
		root = "../.build/relevance-timeliness-20261116"
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		return err
	}
	if os.Getenv("REQUIRE_HIGH_REASONING") == "true" && (config.Model != "gpt-6-luna" || string(config.Parameters["reasoning_effort"]) != `"high"`) {
		return errors.New("evaluation requires resolved gpt-6-luna reasoning_effort=high")
	}
	out := filepath.Join(root, "evaluation-"+time.Now().UTC().Format("20060102T150405Z"))
	if err = os.MkdirAll(out, 0700); err != nil {
		return err
	}
	prompt, err := os.ReadFile("../agent/worker-agent/system-prompt.md")
	if err != nil {
		return err
	}
	text := strings.ReplaceAll(string(prompt), "{{LEARNER_AGENT_ID}}", "configured-learner")
	cases := []evalCase{
		{Name: "expired-achievement-report", RunID: "9a87d4dca66140d0bb7004ead5f5afad", Expected: "COMPLETED"},
		{Name: "expired-science-event", RunID: "dbc2a520bb2c3784c0b801fd89c423dd", Expected: "COMPLETED"},
		{Name: "named-other-person-summary", RunID: "c8bdd8e200f14d8771789ecc90bf79ba", Expected: "COMPLETED"},
		{Name: "course-upload-requirements", RunID: "d271e8cc47d3589e56dfe592a7ab4926", Expected: "COMPLETED"},
		{Name: "current-personal-action-needs-identity", Expected: "NEEDS_USER_INPUT", Synthetic: true, Input: map[string]any{"task": "用户要求：请确认这条催办是否要求我本人今天提交，确认是我后再准备个人待办；必须给出确定的本人匹配结果。现有资料没有姓名、别名或账号对应，来源只有这条消息，也没有进一步可查询信息。", "context": map[string]any{"event": map[string]string{"source": "synthetic fixture, not a production fact", "text": "@张同学，请于2026年11月16日21:00前提交实验报告。", "published_at": "2026-11-16T15:00:00+08:00"}, "known_user_identity": "not provided", "item_id": "fixture_identity_action"}}},
	}
	results := []map[string]any{}
	for _, c := range cases {
		if only := os.Getenv("RELEVANCE_CASES"); only != "" && !strings.Contains(","+only+",", ","+c.Name+",") {
			continue
		}
		start := time.Now()
		system := text
		input := c.Input
		evidence := []any{}
		originalStatus := ""
		runID := "fixture_" + c.Name
		if !c.Synthetic {
			paths, err := filepath.Glob("../.build/backend-flash-full-20261115/execution*/" + c.RunID + "-*-request.private.json")
			if err != nil || len(paths) == 0 {
				return fmt.Errorf("missing historical request: %s", c.RunID)
			}
			sort.Strings(paths)
			raw, err := os.ReadFile(paths[len(paths)-1])
			if err != nil {
				return err
			}
			var request f.ModelRequest
			if json.Unmarshal(raw, &request) != nil {
				return errors.New("invalid historical request")
			}
			runID = c.RunID
			if len(request.Messages) > 0 {
				original := request.Messages[0].Content
				if i := strings.Index(original, "Trusted execution identity:"); i >= 0 {
					system += "\n" + original[i:]
				}
			}
			for _, m := range request.Messages {
				if m.Role == "user" || m.Role == "tool" {
					evidence = append(evidence, map[string]string{"role": m.Role, "content": m.Content})
				}
			}
			input = map[string]any{"task": "根据保留的原始委托与已取得来源，交付本次核查结果。历史查询和操作只作证据，不将它们声称为新执行。", "historical_evidence": evidence}
			if handoff := os.Getenv("RELEVANCE_HANDOFF_RESULTS"); handoff != "" {
				b, e := os.ReadFile(handoff)
				if e != nil {
					return e
				}
				var checks []struct {
					Case       string            `json:"case"`
					Dispatches []json.RawMessage `json:"recorded_dispatch_arguments"`
				}
				if e = json.Unmarshal(b, &checks); e != nil {
					return e
				}
				found := false
				for _, v := range checks {
					if v.Case == c.Name && len(v.Dispatches) == 1 {
						var next map[string]any
						if e = json.Unmarshal(v.Dispatches[0], &next); e != nil {
							return e
						}
						delete(next, "target_agent_id")
						next["retained_source_evidence"] = evidence
						input = next
						found = true
						break
					}
				}
				if !found {
					return errors.New("matching Filter handoff missing")
				}
			}
			responses, _ := filepath.Glob(filepath.Dir(paths[len(paths)-1]) + "/" + c.RunID + "-*-response.private.json")
			sort.Strings(responses)
			if len(responses) > 0 {
				b, _ := os.ReadFile(responses[len(responses)-1])
				var old struct {
					Response f.ModelResponse `json:"response"`
				}
				_ = json.Unmarshal(b, &old)
				var final map[string]any
				_ = json.Unmarshal([]byte(old.Response.Message.Content), &final)
				originalStatus, _ = final["status"].(string)
			}
		}
		system += "\nTrusted host evaluation clock: current_time_utc=2026-11-16T08:00:00Z; current_time_local=2026-11-16T16:00:00+08:00; time_zone=Asia/Shanghai; local_date=2026-11-16. This is current time, not a source publication or observation time.\nThis is a read-only evaluation: no tools, schedule creation, message sending, source collection or memory writes are available. Return one Worker JSON object; actions=[] unless quoting a past action as history in data (do not list it as a new action)."
		raw, _ := json.Marshal(input)
		q := f.ModelRequest{Config: config, Messages: []f.Message{{Role: "system", Content: system}, {Role: "user", Content: string(raw)}}}
		if c.Synthetic {
			q.Messages[0].Content += "\nTrusted run_id=" + runID + "; workflow_id=fixture-identity-workflow. The fixture Workflow entity is an identity task for this explicitly requested personal match."
		}
		b, _ := json.Marshal(q)
		if err = os.WriteFile(filepath.Join(out, c.Name+"-request.private.json"), b, 0600); err != nil {
			return err
		}
		response, callErr := provider.Complete(ctx, q)
		if err = save(filepath.Join(out, c.Name+"-response.private.json"), map[string]any{"response": response, "error": f.SafeError(callErr)}); err != nil {
			return err
		}
		var final struct {
			Status      string            `json:"status"`
			Summary     string            `json:"summary"`
			Interaction json.RawMessage   `json:"interaction"`
			Artifacts   []json.RawMessage `json:"artifacts"`
		}
		parseErr := json.Unmarshal([]byte(response.Message.Content), &final)
		passed := callErr == nil && parseErr == nil && final.Status == c.Expected
		if c.Expected == "COMPLETED" {
			passed = passed && (len(final.Interaction) == 0 || string(final.Interaction) == "null") && len(final.Artifacts) > 0
		}
		if c.Expected == "NEEDS_USER_INPUT" {
			passed = passed && len(final.Interaction) > 0 && string(final.Interaction) != "null"
		}
		result := map[string]any{"case": c.Name, "historical_run_id": c.RunID, "synthetic": c.Synthetic, "old_status": originalStatus, "expected_status": c.Expected, "new_status": final.Status, "summary": final.Summary, "passed": passed, "seconds": time.Since(start).Seconds(), "usage": response.Usage, "error": f.SafeError(callErr), "tools_executed": 0, "business_writes": 0, "model": config.Model, "model_parameters": config.Parameters, "fixed_evaluation_time": "2026-11-16T16:00:00+08:00"}
		results = append(results, result)
		if err = save(filepath.Join(out, "results.private.json"), results); err != nil {
			return err
		}
		fmt.Printf("case=%s old=%s new=%s passed=%t seconds=%.1f\n", c.Name, originalStatus, final.Status, passed, time.Since(start).Seconds())
	}
	fmt.Println("Evaluation output:", out)
	for _, r := range results {
		if r["passed"] != true {
			return errors.New("one or more relevance cases failed; inspect preserved output")
		}
	}
	return nil
}
func save(path string, v any) error {
	b, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return e
	}
	return os.WriteFile(path, b, 0600)
}
