package platform

import (
	"context"
	"crypto/rand"
	"errors"
	"time"

	"academic/backend/internal/contract"
	"academic/backend/internal/model"
)

// Reauthorization keeps the replacement session separate until the adapter has
// verified that it belongs to the same upstream account.
type reauthorization struct {
	id      string
	result  contract.AuthResult
	pending []byte
}

func (s *Service) BeginReauthorization(ctx context.Context, scope model.DWSScope) (model.PlatformConnection, contract.AuthResult, string, error) {
	var connection model.PlatformConnection
	var result contract.AuthResult
	challenge := rand.Text()
	err := s.operateReauthorization(ctx, scope, func(ctx context.Context, l model.PlatformLease, state model.PlatformState, a contract.Adapter) error {
		connection = state.Connection
		identity, ok := a.(contract.SessionIdentity)
		if !ok || !a.Describe().QRLogin {
			return contract.ErrUnsupported
		}
		if !connection.Enabled || (connection.State != "active" && connection.State != "expired") || len(state.Session) == 0 {
			return model.ErrConflict
		}
		old, err := s.vault.Open(scope.UserID, scope.ConnectionID, state.Session)
		if err != nil {
			return err
		}
		defer clear(old)
		if account, err := identity.AccountIdentity(adapterScope(scope), old); err != nil || account == "" {
			return model.ErrConflict
		}
		next, err := a.BeginAuth(ctx, adapterScope(scope))
		if err != nil {
			return err
		}
		defer clear(next.Session)
		if next.Status != "pending" || !time.Now().Before(next.ExpiresAt) {
			return contract.ErrParse
		}
		result, err = s.saveReauthorization(scope, challenge, next)
		return err
	})
	return connection, result, challenge, err
}

func (s *Service) saveReauthorization(scope model.DWSScope, challenge string, result contract.AuthResult) (contract.AuthResult, error) {
	if len(result.Session) == 0 || len(result.Session) > 1<<20 {
		return contract.AuthResult{}, contract.ErrParse
	}
	pending, err := s.vault.Seal(scope.UserID, scope.ConnectionID, result.Session)
	if err != nil {
		return contract.AuthResult{}, err
	}
	result.Session = nil
	s.qrMu.Lock()
	defer s.qrMu.Unlock()
	now := time.Now()
	for key, cached := range s.renewals {
		if !now.Before(cached.result.ExpiresAt) {
			delete(s.renewals, key)
		}
	}
	if _, exists := s.renewals[scope]; !exists && len(s.renewals) >= 256 {
		return contract.AuthResult{}, model.ErrConflict
	}
	s.renewals[scope] = reauthorization{id: challenge, result: result, pending: pending}
	return result, nil
}

func (s *Service) Reauthorization(ctx context.Context, scope model.DWSScope, challenge string) (contract.AuthResult, error) {
	result := contract.AuthResult{Status: "expired"}
	err := s.operateReauthorization(ctx, scope, func(ctx context.Context, l model.PlatformLease, state model.PlatformState, a contract.Adapter) error {
		identity, ok := a.(contract.SessionIdentity)
		if !ok {
			return contract.ErrUnsupported
		}
		s.qrMu.Lock()
		pending, exists := s.renewals[scope]
		s.qrMu.Unlock()
		if !exists || pending.id != challenge {
			return nil
		}
		if !time.Now().Before(pending.result.ExpiresAt) {
			s.clearReauthorization(scope)
			return nil
		}
		result = pending.result
		if result.Status == "authorized" {
			return nil
		}
		raw, err := s.vault.Open(scope.UserID, scope.ConnectionID, pending.pending)
		if err != nil {
			return err
		}
		defer clear(raw)
		next, err := a.PollAuth(ctx, adapterScope(scope), raw)
		if err != nil {
			if errors.Is(err, contract.ErrAuthRequired) {
				s.clearReauthorization(scope)
				result = contract.AuthResult{Status: "expired"}
				return nil
			}
			return err
		}
		defer clear(next.Session)
		switch next.Status {
		case "expired":
			s.clearReauthorization(scope)
			result = contract.AuthResult{Status: "expired"}
		case "pending", "scanned":
			next.ExpiresAt = pending.result.ExpiresAt
			next.QRImage, next.QRMediaType, next.QRURL = pending.result.QRImage, pending.result.QRMediaType, pending.result.QRURL
			result, err = s.saveReauthorization(scope, challenge, next)
			return err
		case "authorized":
			old, err := s.vault.Open(scope.UserID, scope.ConnectionID, state.Session)
			if err != nil {
				return err
			}
			defer clear(old)
			before, beforeErr := identity.AccountIdentity(adapterScope(scope), old)
			after, afterErr := identity.AccountIdentity(adapterScope(scope), next.Session)
			if beforeErr != nil || afterErr != nil || before == "" || before != after {
				s.clearReauthorization(scope)
				return contract.ErrAccountMismatch
			}
			if err := s.saveAuth(ctx, l, next); err != nil {
				return err
			}
			result = contract.AuthResult{Status: "authorized", ExpiresAt: pending.result.ExpiresAt}
			s.qrMu.Lock()
			s.renewals[scope] = reauthorization{id: challenge, result: result}
			s.qrMu.Unlock()
		default:
			return contract.ErrParse
		}
		return nil
	})
	return result, err
}

func (s *Service) clearReauthorization(scope model.DWSScope) {
	s.qrMu.Lock()
	delete(s.renewals, scope)
	s.qrMu.Unlock()
}

func (s *Service) CancelReauthorization(ctx context.Context, scope model.DWSScope, challenge string) error {
	return s.operateReauthorization(ctx, scope, func(_ context.Context, _ model.PlatformLease, _ model.PlatformState, _ contract.Adapter) error {
		s.qrMu.Lock()
		defer s.qrMu.Unlock()
		if s.renewals[scope].id == challenge {
			delete(s.renewals, scope)
		}
		return nil
	})
}

// Failures of a replacement challenge must not expire the stored login.
func (s *Service) operateReauthorization(ctx context.Context, scope model.DWSScope, fn func(context.Context, model.PlatformLease, model.PlatformState, contract.Adapter) error) error {
	var challengeErr error
	if err := s.operate(ctx, scope, "", func(ctx context.Context, lease model.PlatformLease, state model.PlatformState, adapter contract.Adapter) error {
		challengeErr = fn(ctx, lease, state, adapter)
		return nil
	}); err != nil {
		return err
	}
	return challengeErr
}
