package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"academic/backend/internal/httpkit"
	"academic/backend/internal/model"
	"academic/backend/internal/runcontrol"
	"academic/backend/internal/scheduler"
	"github.com/go-chi/chi/v5"
)

type onboardingPlatforms interface {
	SyncOwnerSelectedCourses(ctx context.Context, owner string, year, term int) error
	CollectOwner(ctx context.Context, owner string) error
}

type onboardingDWS interface {
	PollOwner(ctx context.Context, owner string) bool
}

type onboardingControl interface {
	StartRefresh(ctx context.Context) (string, error)
	FinishRound(ctx context.Context, id string, results []model.RefreshResult, failed bool) error
	Seal(ctx context.Context) error
	FirstStatus(ctx context.Context, owner string) (model.FirstStatus, error)
	StartFirst(ctx context.Context, owner string) (model.FirstStatus, error)
}

type runControlOnboardingAdapter struct {
	service *runcontrol.Service
}

func newRunControlOnboardingAdapter(service *runcontrol.Service) onboardingControl {
	if service == nil || service.Store == nil {
		return nil
	}
	return &runControlOnboardingAdapter{service: service}
}

func (a *runControlOnboardingAdapter) StartRefresh(ctx context.Context) (string, error) {
	return a.service.StartRefresh(ctx)
}

func (a *runControlOnboardingAdapter) FinishRound(ctx context.Context, id string, results []model.RefreshResult, failed bool) error {
	return a.service.Store.FinishRound(ctx, id, results, failed)
}

func (a *runControlOnboardingAdapter) Seal(ctx context.Context) error {
	return a.service.Store.Seal(ctx)
}

func (a *runControlOnboardingAdapter) FirstStatus(ctx context.Context, owner string) (model.FirstStatus, error) {
	first, ok := a.service.Store.(model.FirstRunRepository)
	if !ok {
		return model.FirstStatus{State: "not_started"}, nil
	}
	return first.FirstStatus(ctx, owner)
}

func (a *runControlOnboardingAdapter) StartFirst(ctx context.Context, owner string) (model.FirstStatus, error) {
	first, ok := a.service.Store.(model.FirstRunRepository)
	if !ok {
		return model.FirstStatus{State: "not_started"}, model.ErrUnsupported
	}
	return first.StartFirst(ctx, owner)
}

type OnboardingStatus struct {
	State         string            `json:"state"`
	Syncing       bool              `json:"syncing"`
	SyncFailed    bool              `json:"sync_failed"`
	RefreshPaused bool              `json:"refresh_paused"`
	FirstRun      model.FirstStatus `json:"first_run"`
	ErrorCode     string            `json:"error_code,omitempty"`
	Message       string            `json:"message,omitempty"`
	UpdatedAt     time.Time         `json:"updated_at,omitempty"`
}

type onboardingRecord struct {
	syncing       bool
	syncFailed    bool
	completedOnce bool
	errorCode     string
	message       string
	updatedAt     time.Time
}

// onboardingCoordinator runs one-shot owner-scoped initial data pulls and
// triggers first-run onboarding after a user completes the setup wizard,
// without enabling or modifying the global periodic refresh schedule.
type onboardingCoordinator struct {
	platforms onboardingPlatforms
	dws       onboardingDWS
	control   onboardingControl
	refresh   *scheduler.Task
	apiOnly   bool
	now       func() time.Time

	mu      sync.Mutex
	baseCtx context.Context
	states  map[string]*onboardingRecord
	wg      sync.WaitGroup
}

func newOnboardingCoordinator(platforms onboardingPlatforms, dws onboardingDWS, control onboardingControl, refresh *scheduler.Task, apiOnly bool) *onboardingCoordinator {
	return &onboardingCoordinator{
		platforms: platforms,
		dws:       dws,
		control:   control,
		refresh:   refresh,
		apiOnly:   apiOnly,
		now:       time.Now,
		states:    map[string]*onboardingRecord{},
	}
}

func (o *onboardingCoordinator) SetBaseContext(ctx context.Context) {
	o.mu.Lock()
	o.baseCtx = ctx
	o.mu.Unlock()
}

func (o *onboardingCoordinator) Wait() {
	o.wg.Wait()
}

var onboardingLocation = time.FixedZone("Asia/Shanghai", 8*3600)

func currentAcademicSemester(at time.Time) (year, term int) {
	d := at.In(onboardingLocation)
	year, term = d.Year(), 1
	if d.Month() < 8 {
		year--
		if d.Month() >= 2 {
			term = 2
		}
	}
	return year, term
}

func (o *onboardingCoordinator) refreshPaused() bool {
	return o.refresh == nil || !o.refresh.Snapshot().Enabled
}

func (o *onboardingCoordinator) Trigger(ctx context.Context, owner string, year, term int) OnboardingStatus {
	if year == 0 || term == 0 {
		year, term = currentAcademicSemester(o.now())
	}
	o.mu.Lock()
	rec := o.states[owner]
	if rec == nil {
		rec = &onboardingRecord{}
		o.states[owner] = rec
	}
	alreadyRunning := rec.syncing
	if !alreadyRunning {
		rec.syncing = true
		rec.syncFailed = false
		rec.errorCode = ""
		rec.message = "正在为你自动拉取已连接平台信息，完成后将自动运行首轮整理"
		rec.updatedAt = o.now().UTC()
		parent := o.baseCtx
		if parent == nil {
			parent = context.Background()
		}
		o.wg.Add(1)
		go o.run(parent, owner, year, term)
	}
	o.mu.Unlock()
	return o.Status(ctx, owner)
}

func (o *onboardingCoordinator) run(parent context.Context, owner string, year, term int) {
	defer o.wg.Done()
	ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
	defer cancel()

	syncFailed := false
	round := ""
	if o.control != nil {
		if id, err := o.control.StartRefresh(ctx); err == nil {
			round = id
			ctx = model.WithControlRound(ctx, round)
			for _, source := range []string{"chaoxing", "mooc", "ucampus"} {
				model.InitRefreshSource(ctx, source, o.platforms != nil)
			}
			model.InitRefreshSource(ctx, "dws", o.dws != nil)
		} else {
			slog.Warn("onboarding refresh round creation failed", "owner_id", owner)
		}
	}

	if o.platforms != nil && ctx.Err() == nil {
		if err := o.platforms.SyncOwnerSelectedCourses(ctx, owner, year, term); err != nil {
			syncFailed = true
			slog.Warn("onboarding jwxt selected-course sync failed", "owner_id", owner)
		}
		curYear, curTerm := currentAcademicSemester(o.now())
		if (curYear != year || curTerm != term) && ctx.Err() == nil {
			if err := o.platforms.SyncOwnerSelectedCourses(ctx, owner, curYear, curTerm); err != nil {
				syncFailed = true
				slog.Warn("onboarding current-semester jwxt course sync failed", "owner_id", owner)
			}
		}
		if ctx.Err() == nil {
			if err := o.platforms.CollectOwner(ctx, owner); err != nil {
				syncFailed = true
				slog.Warn("onboarding platform collection completed with errors", "owner_id", owner)
			}
		}
	}

	if o.dws != nil && ctx.Err() == nil {
		if o.dws.PollOwner(ctx, owner) {
			syncFailed = true
			slog.Warn("onboarding dws poll completed with errors", "owner_id", owner)
		}
	}

	if round != "" && o.control != nil {
		finishCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		if err := o.control.FinishRound(finishCtx, round, model.RefreshSnapshot(ctx), syncFailed || ctx.Err() != nil); err != nil {
			slog.Warn("onboarding refresh round finalization failed", "owner_id", owner)
		}
		_ = o.control.Seal(finishCtx)
		stop()
	}

	errorCode := ""
	message := "已完成初始信息拉取"
	if parent.Err() != nil {
		errorCode = "cancelled"
		message = "初始信息拉取已中断"
	} else if o.control != nil {
		startCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		st, err := o.control.StartFirst(startCtx, owner)
		stop()
		switch {
		case err == nil:
			if st.State == "succeeded" {
				message = "已完成初始信息拉取，首轮整理已完成"
			} else if o.apiOnly {
				message = "已完成初始信息拉取，首轮整理已入队（等待后台处理开启）"
			} else {
				message = "已完成初始信息拉取，首轮整理已自动启动"
			}
		case errors.Is(err, model.ErrNotFound):
			errorCode = "no_selected_courses"
			message = "已完成已连接平台拉取；连接教务并导入本学期选课后将自动运行首轮整理"
		case errors.Is(err, model.ErrConflict):
			errorCode = "not_ready"
			message = "初始信息已拉取，但默认 Learner 智能体未就绪，未能启动首轮整理"
		default:
			errorCode = "first_run_start_failed"
			message = "初始信息已拉取，但自动启动首轮整理失败，请稍后重试"
			slog.Warn("onboarding first-run start failed", "owner_id", owner)
		}
	}

	o.mu.Lock()
	rec := o.states[owner]
	if rec == nil {
		rec = &onboardingRecord{}
		o.states[owner] = rec
	}
	rec.syncing = false
	rec.syncFailed = syncFailed
	rec.completedOnce = true
	rec.errorCode = errorCode
	rec.message = message
	rec.updatedAt = o.now().UTC()
	o.mu.Unlock()
}

func (o *onboardingCoordinator) Status(ctx context.Context, owner string) OnboardingStatus {
	first := model.FirstStatus{State: "not_started"}
	if o.control != nil {
		if st, err := o.control.FirstStatus(ctx, owner); err == nil {
			first = st
		}
	}
	o.mu.Lock()
	var rec onboardingRecord
	if current := o.states[owner]; current != nil {
		rec = *current
	}
	o.mu.Unlock()

	out := OnboardingStatus{
		State:         "idle",
		Syncing:       rec.syncing,
		SyncFailed:    rec.syncFailed,
		RefreshPaused: o.refreshPaused(),
		FirstRun:      first,
		ErrorCode:     rec.errorCode,
		Message:       rec.message,
		UpdatedAt:     rec.updatedAt,
	}
	switch {
	case rec.syncing:
		out.State = "syncing"
	case first.State == "queued":
		out.State = "first_run_queued"
	case first.State == "running":
		out.State = "first_run_running"
	case first.State == "succeeded":
		out.State = "succeeded"
	case first.State == "failed" || first.State == "interrupted" || first.State == "cancelled":
		out.State = "failed"
		if out.ErrorCode == "" {
			out.ErrorCode = first.Error
		}
	case rec.completedOnce && rec.errorCode == "no_selected_courses":
		out.State = "completed_without_first_run"
	case rec.completedOnce && rec.errorCode != "":
		out.State = "failed"
	case rec.completedOnce:
		out.State = "completed"
	}
	return out
}

func (o *onboardingCoordinator) Routes() http.Handler {
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, ok := httpkit.CurrentUser(r.Context()); !ok {
				httpkit.Error(w, r, 401, "unauthenticated", "请先登录")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	r.Get("/status", func(w http.ResponseWriter, r *http.Request) {
		u, _ := httpkit.CurrentUser(r.Context())
		httpkit.WriteJSON(w, 200, o.Status(r.Context(), u.ID))
	})
	r.Post("/complete", func(w http.ResponseWriter, r *http.Request) {
		u, _ := httpkit.CurrentUser(r.Context())
		var in struct {
			AcademicYear int `json:"academic_year,omitempty"`
			Term         int `json:"term,omitempty"`
		}
		if r.Body != nil {
			dec := json.NewDecoder(io.LimitReader(r.Body, 4<<10))
			if err := dec.Decode(&in); err != nil && !errors.Is(err, io.EOF) {
				httpkit.Error(w, r, 400, "invalid_argument", "请求格式不正确")
				return
			}
		}
		if (in.AcademicYear != 0 || in.Term != 0) && (in.AcademicYear < 2000 || in.AcademicYear > 2100 || (in.Term != 1 && in.Term != 2)) {
			httpkit.Error(w, r, 400, "invalid_argument", "学年或学期参数无效")
			return
		}
		status := o.Trigger(r.Context(), u.ID, in.AcademicYear, in.Term)
		httpkit.WriteJSON(w, 202, status)
	})
	return r
}
