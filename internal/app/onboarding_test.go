package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"academic/backend/internal/httpkit"
	"academic/backend/internal/model"
	"academic/backend/internal/scheduler"
)

type fakeOnboardingPlatforms struct {
	mu           sync.Mutex
	courseCalls  []string
	collectCalls []string
	block        chan struct{}
}

func (f *fakeOnboardingPlatforms) SyncOwnerSelectedCourses(ctx context.Context, owner string, year, term int) error {
	f.mu.Lock()
	f.courseCalls = append(f.courseCalls, owner)
	block := f.block
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (f *fakeOnboardingPlatforms) CollectOwner(ctx context.Context, owner string) error {
	f.mu.Lock()
	f.collectCalls = append(f.collectCalls, owner)
	f.mu.Unlock()
	return nil
}

type fakeOnboardingDWS struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeOnboardingDWS) PollOwner(ctx context.Context, owner string) bool {
	f.mu.Lock()
	f.calls = append(f.calls, owner)
	f.mu.Unlock()
	return false
}

type fakeOnboardingControl struct {
	mu         sync.Mutex
	rounds     int
	finished   int
	sealed     int
	startedFor []string
	firstState map[string]model.FirstStatus
	startErr   error
}

func (f *fakeOnboardingControl) StartRefresh(ctx context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rounds++
	return "round-1", nil
}

func (f *fakeOnboardingControl) FinishRound(ctx context.Context, id string, results []model.RefreshResult, failed bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.finished++
	return nil
}

func (f *fakeOnboardingControl) Seal(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sealed++
	return nil
}

func (f *fakeOnboardingControl) FirstStatus(ctx context.Context, owner string) (model.FirstStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.firstState[owner]; ok {
		return st, nil
	}
	return model.FirstStatus{State: "not_started"}, nil
}

func (f *fakeOnboardingControl) StartFirst(ctx context.Context, owner string) (model.FirstStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startedFor = append(f.startedFor, owner)
	if f.startErr != nil {
		return model.FirstStatus{State: "not_started"}, f.startErr
	}
	st := model.FirstStatus{State: "queued", Batch: "batch-" + owner}
	if f.firstState == nil {
		f.firstState = map[string]model.FirstStatus{}
	}
	f.firstState[owner] = st
	return st, nil
}

func withUser(req *http.Request, u model.User) *http.Request {
	return req.WithContext(httpkit.WithUser(req.Context(), u))
}

func TestOnboardingCompletePullsOwnerStartsFirstRunAndKeepsRefreshPaused(t *testing.T) {
	platforms := &fakeOnboardingPlatforms{}
	dwsSvc := &fakeOnboardingDWS{}
	ctrl := &fakeOnboardingControl{firstState: map[string]model.FirstStatus{}}
	refresh := scheduler.New("information-refresh", "信息刷新", 10*time.Minute)
	refresh.Update(false, 600) // REFRESH_PAUSED=true

	coord := newOnboardingCoordinator(platforms, dwsSvc, ctrl, refresh, false)
	coord.now = func() time.Time { return time.Date(2026, 12, 1, 10, 0, 0, 0, onboardingLocation) }
	handler := coord.Routes()

	student := model.User{ID: "student-1", Username: "alice@example.com", Role: model.RoleUser}

	// Unauthenticated request is rejected.
	unauthRec := httptest.NewRecorder()
	handler.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodPost, "/complete", bytes.NewBufferString(`{}`)))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated user, got %d", unauthRec.Code)
	}

	// Regular user triggers onboarding completion.
	req := withUser(httptest.NewRequest(http.MethodPost, "/complete", bytes.NewBufferString(`{"academic_year":2026,"term":1}`)), student)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d: %s", rec.Code, rec.Body.String())
	}

	coord.Wait()

	// Check status after background sync completes.
	stReq := withUser(httptest.NewRequest(http.MethodGet, "/status", nil), student)
	stRec := httptest.NewRecorder()
	handler.ServeHTTP(stRec, stReq)
	if stRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", stRec.Code)
	}
	var st OnboardingStatus
	if err := json.Unmarshal(stRec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if st.State != "first_run_queued" || st.FirstRun.State != "queued" || st.FirstRun.Batch != "batch-student-1" {
		t.Fatalf("unexpected onboarding status: %+v", st)
	}
	if !st.RefreshPaused {
		t.Fatalf("expected refresh_paused=true")
	}
	if refresh.Snapshot().Enabled {
		t.Fatalf("global periodic refresh must remain paused")
	}
	if len(platforms.courseCalls) != 1 || platforms.courseCalls[0] != "student-1" {
		t.Fatalf("expected owner-scoped jwxt course sync, got %v", platforms.courseCalls)
	}
	if len(platforms.collectCalls) != 1 || platforms.collectCalls[0] != "student-1" {
		t.Fatalf("expected owner-scoped platform collect, got %v", platforms.collectCalls)
	}
	if len(dwsSvc.calls) != 1 || dwsSvc.calls[0] != "student-1" {
		t.Fatalf("expected owner-scoped dws poll, got %v", dwsSvc.calls)
	}
	if ctrl.rounds != 1 || ctrl.finished != 1 || ctrl.sealed != 1 {
		t.Fatalf("expected 1 round/finish/seal, got %d/%d/%d", ctrl.rounds, ctrl.finished, ctrl.sealed)
	}
	if len(ctrl.startedFor) != 1 || ctrl.startedFor[0] != "student-1" {
		t.Fatalf("expected StartFirst for student-1, got %v", ctrl.startedFor)
	}
}

func TestOnboardingCompleteWithoutCoursesReportsGracefulStateAndDeduplicates(t *testing.T) {
	block := make(chan struct{})
	platforms := &fakeOnboardingPlatforms{block: block}
	dwsSvc := &fakeOnboardingDWS{}
	ctrl := &fakeOnboardingControl{startErr: model.ErrNotFound}

	coord := newOnboardingCoordinator(platforms, dwsSvc, ctrl, nil, false)
	coord.now = func() time.Time { return time.Date(2026, 12, 1, 10, 0, 0, 0, onboardingLocation) }
	handler := coord.Routes()
	student := model.User{ID: "student-2", Username: "bob@example.com", Role: model.RoleUser}

	// Trigger twice while in-flight; only one background sync should run.
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodPost, "/complete", nil), student))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("call %d: expected 202, got %d", i, rec.Code)
		}
	}
	close(block)
	coord.Wait()

	if len(platforms.collectCalls) != 1 {
		t.Fatalf("expected deduplicated single sync, got %d", len(platforms.collectCalls))
	}
	st := coord.Status(context.Background(), student.ID)
	if st.State != "completed_without_first_run" || st.ErrorCode != "no_selected_courses" {
		t.Fatalf("unexpected state without courses: %+v", st)
	}
}
