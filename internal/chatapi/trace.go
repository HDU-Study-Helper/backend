package chatapi

import (
	"fmt"
	"strings"
	"sync"
	"time"

	f "academic/agent/framework"
)

// TraceStep is a safe, user-facing execution progress entry for a Chat turn
// and its dispatched child agents (Worker / Learner).
type TraceStep struct {
	RunID      string `json:"run_id"`
	Role       string `json:"role"`
	Workflow   string `json:"workflow,omitempty"`
	Stage      string `json:"stage"`
	Tool       string `json:"tool,omitempty"`
	Label      string `json:"label"`
	ModelCalls int    `json:"model_calls"`
	ToolCalls  int    `json:"tool_calls"`
	ElapsedMS  int64  `json:"elapsed_ms"`
	At         string `json:"at"`
}

type TurnTrace struct {
	TurnID    string      `json:"turn_id"`
	Active    bool        `json:"active"`
	StartedAt string      `json:"started_at"`
	ElapsedMS int64       `json:"elapsed_ms"`
	Steps     []TraceStep `json:"steps"`
}

type threadTraceState struct {
	active  *TurnTrace
	started time.Time
	history map[string]TurnTrace
	order   []string
	updated time.Time
}

type traceHub struct {
	mu      sync.RWMutex
	threads map[string]*threadTraceState
}

var defaultTraces = &traceHub{threads: map[string]*threadTraceState{}}

func traceKey(owner, thread string) string { return owner + ":" + thread }

func (h *traceHub) start(owner, thread, turnID string) {
	now := time.Now().UTC()
	key := traceKey(owner, thread)
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.threads[key]
	if st == nil {
		if len(h.threads) >= 256 {
			h.evictOldestLocked()
		}
		st = &threadTraceState{history: map[string]TurnTrace{}}
		h.threads[key] = st
	}
	st.started = now
	st.updated = now
	st.active = &TurnTrace{
		TurnID:    turnID,
		Active:    true,
		StartedAt: now.Format(time.RFC3339),
		Steps:     []TraceStep{},
	}
}

func (h *traceHub) record(owner, thread string, ev f.RunTraceEvent) {
	if ev.Stage == "queued" || ev.Stage == "running" {
		return
	}
	step := formatTraceStep(ev)
	key := traceKey(owner, thread)
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.threads[key]
	if st == nil || st.active == nil {
		return
	}
	st.updated = time.Now().UTC()
	st.active.ElapsedMS = st.updated.Sub(st.started).Milliseconds()
	step.ElapsedMS = st.active.ElapsedMS
	if n := len(st.active.Steps); n > 0 {
		last := &st.active.Steps[n-1]
		if last.RunID == step.RunID && last.Stage == step.Stage && last.Tool == step.Tool && last.ModelCalls == step.ModelCalls && last.ToolCalls == step.ToolCalls {
			last.ElapsedMS = step.ElapsedMS
			return
		}
	}
	if len(st.active.Steps) < 64 {
		st.active.Steps = append(st.active.Steps, step)
	}
}

func (h *traceHub) finish(owner, thread, turnID string) *TurnTrace {
	key := traceKey(owner, thread)
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.threads[key]
	if st == nil || st.active == nil || st.active.TurnID != turnID {
		return nil
	}
	now := time.Now().UTC()
	st.updated = now
	done := *st.active
	done.Active = false
	done.ElapsedMS = now.Sub(st.started).Milliseconds()
	done.Steps = append([]TraceStep(nil), st.active.Steps...)
	st.active = nil
	st.history[turnID] = done
	st.order = append(st.order, turnID)
	if len(st.order) > 24 {
		delete(st.history, st.order[0])
		st.order = st.order[1:]
	}
	return &done
}

func (h *traceHub) snapshot(owner, thread string) (*TurnTrace, map[string]TurnTrace) {
	key := traceKey(owner, thread)
	h.mu.RLock()
	defer h.mu.RUnlock()
	st := h.threads[key]
	if st == nil {
		return nil, nil
	}
	var active *TurnTrace
	if st.active != nil {
		cp := *st.active
		cp.ElapsedMS = time.Since(st.started).Milliseconds()
		cp.Steps = append([]TraceStep(nil), st.active.Steps...)
		active = &cp
	}
	var hist map[string]TurnTrace
	if len(st.history) > 0 {
		hist = make(map[string]TurnTrace, len(st.history))
		for id, tr := range st.history {
			tr.Steps = append([]TraceStep(nil), tr.Steps...)
			hist[id] = tr
		}
	}
	return active, hist
}

func (h *traceHub) evictOldestLocked() {
	var oldestKey string
	var oldest time.Time
	for k, v := range h.threads {
		if v.active != nil {
			continue
		}
		if oldestKey == "" || v.updated.Before(oldest) {
			oldestKey = k
			oldest = v.updated
		}
	}
	if oldestKey != "" {
		delete(h.threads, oldestKey)
	}
}

var toolLabels = map[string]string{
	"public_todo_list":       "查询公开待办",
	"public_todo_upsert":     "更新公开待办",
	"public_todo_complete":   "标记待办完成",
	"schedule_query":         "查询教学周日程",
	"schedule_get":           "查看日程详情",
	"schedule_create":        "创建新日程",
	"schedule_update":        "更新日程安排",
	"schedule_delete":        "删除日程",
	"data_query":             "查询课程归档记录",
	"data_search":            "检索多平台学业数据",
	"data_list_tables":       "查看数据集目录",
	"data_describe_table":    "查看数据字段结构",
	"memory_list":            "读取学业记忆索引",
	"memory_search":          "检索相关学业记忆",
	"memory_get":             "读取学业记忆详情",
	"memory_get_relations":   "追踪记忆关联关系",
	"memory_create":          "记录新学业事实",
	"memory_update":          "更新学业记忆",
	"workflow_list":          "查找适用课程流程",
	"workflow_get":           "读取课程流程定义",
	"agent_dispatch":         "派发专业子助手",
	"notice_create":          "记录学业通知",
	"notice_list":            "查看历史通知",
	"planned_job_create":     "安排定时提醒任务",
	"planned_job_list":       "查看已有计划任务",
	"planned_job_cancel":     "取消计划任务",
	"web_search":             "搜索公开资料",
	"web_fetch":              "读取公开网页",
	"learner_stage_select":   "选定待修订课程流程",
	"learner_stage_state":    "核对流程暂存状态",
}

func roleLabel(role string) string {
	switch role {
	case "chat":
		return "学习助手"
	case "worker":
		return "课程执行助手"
	case "learner":
		return "课程建档助手"
	case "filter":
		return "事件路由助手"
	default:
		return "助手"
	}
}

func formatTraceStep(ev f.RunTraceEvent) TraceStep {
	step := TraceStep{
		RunID:      ev.RunID,
		Role:       ev.AgentType,
		Workflow:   ev.WorkflowName,
		Stage:      ev.Stage,
		ModelCalls: ev.ModelCalls,
		ToolCalls:  ev.ToolCalls,
		ElapsedMS:  ev.ElapsedMS,
		At:         ev.At.Format(time.RFC3339),
	}
	who := roleLabel(ev.AgentType)
	if ev.WorkflowName != "" {
		who += " · " + ev.WorkflowName
	}
	switch {
	case ev.Stage == "model":
		step.Label = fmt.Sprintf("%s：分析与推理（第 %d 轮）", who, ev.ModelCalls)
	case ev.Stage == "model_wait":
		step.Label = fmt.Sprintf("%s：排队等待模型并发槽位", who)
	case ev.Stage == "model_retry":
		step.Label = fmt.Sprintf("%s：模型响应重试中", who)
	case ev.Stage == "dispatch":
		step.Tool = "agent_dispatch"
		step.Label = fmt.Sprintf("%s：并行派发多个课程助手", who)
	case ev.Stage == "tools":
		step.Label = fmt.Sprintf("%s：并行执行多项只读查证", who)
	case strings.HasPrefix(ev.Stage, "tool "):
		tool := strings.TrimPrefix(ev.Stage, "tool ")
		step.Tool = tool
		name := toolLabels[tool]
		if name == "" {
			name = "调用工具 " + tool
		}
		step.Label = fmt.Sprintf("%s：%s", who, name)
	case ev.Stage == "succeeded":
		step.Label = fmt.Sprintf("%s：本阶段执行完成", who)
	case ev.Stage == "failed":
		step.Label = fmt.Sprintf("%s：执行未完成", who)
	default:
		step.Label = fmt.Sprintf("%s：%s", who, ev.Stage)
	}
	return step
}
