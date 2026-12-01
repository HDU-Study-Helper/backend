package platform

import (
	"context"
	"errors"
	"fmt"
	"time"

	"academic/backend/internal/contract"
	"academic/backend/internal/model"
)

// CollectOnce drains each active automatic source to its current pagination end.
// It preserves committed checkpoints and never retries a failed page. Teaching
// schedules and on-demand discussion reply-user reads are intentionally excluded.
func (s *Service) CollectOnce(ctx context.Context) error {
	return s.CollectOnceWithTimeout(ctx, 30*time.Minute)
}

// CollectOnceWithTimeout permits a bounded maintenance pass while preserving the
// caller's earlier deadline, page budgets, and stop-without-retry behavior.
func (s *Service) CollectOnceWithTimeout(ctx context.Context, d time.Duration) error {
	if d <= 0 || d > 4*time.Hour {
		return contract.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return s.collectOnce(ctx, 20000, 10000)
}

// CollectOwner drains every active automatic platform connection owned by one user.
// It never touches other users' connections and respects the same page budgets and
// stop-without-retry behavior as CollectOnce.
func (s *Service) CollectOwner(ctx context.Context, owner string) error {
	if owner == "" {
		return contract.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	connections, err := s.repo.List(ctx, owner)
	if err != nil {
		for _, src := range []string{"chaoxing", "mooc", "ucampus"} {
			model.RefreshFailure(ctx, src, "target_list_failed")
		}
		return err
	}
	pages := 0
	return errors.Join(s.collectConnections(ctx, connections, 20000, 10000, &pages)...)
}

// SyncOwnerSelectedCourses drains the current semester's jwxt selected-course list
// for one user so first-run onboarding has canonical course targets.
func (s *Service) SyncOwnerSelectedCourses(ctx context.Context, owner string, year, term int) error {
	if owner == "" || year < 2000 || year > 2100 || (term != 1 && term != 2) {
		return contract.ErrInvalid
	}
	connections, err := s.repo.List(ctx, owner)
	if err != nil {
		return err
	}
	var failures []error
	for _, connection := range connections {
		if ctx.Err() != nil {
			return errors.Join(append(failures, ctx.Err())...)
		}
		if connection.Source != "jwxt" || !connection.Enabled || connection.State != "active" {
			continue
		}
		scope := scopeOf(connection)
		for page := 0; page < 50; page++ {
			receipt, err := s.SyncTermPage(ctx, scope, contract.Course, year, term)
			if err != nil {
				failures = append(failures, err)
				break
			}
			if !receipt.HasMore {
				break
			}
		}
	}
	return errors.Join(failures...)
}

func (s *Service) collectOnce(ctx context.Context, totalLimit, streamLimit int) error {
	pages := 0
	var failures []error
	after := ""
	for {
		targets, err := s.repo.Targets(ctx, after, 100)
		if err != nil {
			for _, src := range []string{"chaoxing", "mooc", "ucampus"} {
				model.RefreshFailure(ctx, src, "target_list_failed")
			}
			return errors.Join(append(failures, err)...)
		}
		failures = append(failures, s.collectConnections(ctx, targets, totalLimit, streamLimit, &pages)...)
		if ctx.Err() != nil || pages >= totalLimit {
			return errors.Join(failures...)
		}
		if len(targets) < 100 {
			break
		}
		next := targets[len(targets)-1].ID
		if next == "" || next == after {
			return errors.Join(append(failures, contract.ErrParse)...)
		}
		after = next
	}
	return errors.Join(failures...)
}

func (s *Service) collectConnections(ctx context.Context, targets []model.PlatformConnection, totalLimit, streamLimit int, pages *int) []error {
	var failures []error
	for _, connection := range targets {
		if err := ctx.Err(); err != nil {
			return append(failures, err)
		}
		adapter := s.adapters[connection.Source]
		if adapter == nil || !connection.Enabled || connection.State != "active" || adapter.Describe().ManualSyncOnly {
			continue
		}
		model.RefreshConnection(ctx, connection.Source)
		scope := scopeOf(connection)
		blocked := false
		for _, resource := range adapter.Describe().Resources {
			streams := []contract.CoursePartition{{}}
			if _, partitioned := adapter.(contract.DiscussionPartitioner); resource == contract.Discussion && partitioned {
				var err error
				streams, err = s.discussionCourses(ctx, scope)
				if err != nil {
					model.RefreshAttempt(ctx, connection.Source, errorCode(err))
					failures = append(failures, err)
					if stopCollection(err) {
						blocked = true
						break
					}
					continue
				}
			}
			for _, stream := range streams {
				for streamPages := 0; ; streamPages++ {
					if err := ctx.Err(); err != nil {
						return append(failures, err)
					}
					if *pages >= totalLimit {
						err := fmt.Errorf("collection total page budget exceeded")
						model.RefreshFailure(ctx, connection.Source, "page_budget_exceeded")
						return append(failures, err)
					}
					if streamPages >= streamLimit {
						err := fmt.Errorf("collection stream page budget exceeded")
						model.RefreshFailure(ctx, connection.Source, "page_budget_exceeded")
						failures = append(failures, err)
						break
					}
					*pages++
					more, err := s.syncPageResult(ctx, scope, resource, stream.CourseID, stream.ClassID, 0, 0)
					code := ""
					if err != nil {
						code = errorCode(err)
						failures = append(failures, err)
					}
					model.RefreshAttempt(ctx, connection.Source, code)
					if err != nil {
						if stopCollection(err) {
							blocked = true
						}
						break
					}
					if !more {
						break
					}
				}
				if blocked {
					break
				}
			}
			if blocked {
				break
			}
		}
	}
	return failures
}
func stopCollection(err error) bool {
	return errors.Is(err, contract.ErrAuthRequired) || errors.Is(err, contract.ErrRateLimited) || errors.Is(err, contract.ErrVerificationRequired) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
