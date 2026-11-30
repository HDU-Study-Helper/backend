package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"academic/backend/internal/contract"
	"academic/backend/internal/credential"
	"academic/backend/internal/httpkit"
	"academic/backend/internal/model"
)

type renewalAdapter struct {
	*testAdapter
	account  string
	beginErr error
	polls    int
}

func (a *renewalAdapter) BeginAuth(context.Context, contract.Scope) (contract.AuthResult, error) {
	return contract.AuthResult{Status: "pending", Session: []byte("private-challenge"), ExpiresAt: time.Now().Add(time.Minute)}, a.beginErr
}

func (a *renewalAdapter) PollAuth(_ context.Context, _ contract.Scope, pending contract.Session) (contract.AuthResult, error) {
	a.polls++
	if string(pending) != "private-challenge" {
		return contract.AuthResult{}, contract.ErrInvalid
	}
	return contract.AuthResult{Status: "authorized", Session: []byte(a.account + ":renewed")}, nil
}

func (a *renewalAdapter) AccountIdentity(_ contract.Scope, session contract.Session) (string, error) {
	account, _, ok := strings.Cut(string(session), ":")
	if !ok || account == "" {
		return "", contract.ErrAuthRequired
	}
	return account, nil
}

func renewalFixture(t *testing.T) (*Service, *refreshRepo, *renewalAdapter, *credential.Vault, model.DWSScope) {
	t.Helper()
	s, repo, _, vault, scope := refreshFixture(t)
	sealed, err := vault.Seal(scope.UserID, scope.ConnectionID, []byte("original-account:old-session"))
	if err != nil {
		t.Fatal(err)
	}
	repo.state.Session = sealed
	repo.state.Connection.State = "expired"
	a := &renewalAdapter{testAdapter: &testAdapter{}, account: "original-account"}
	s.adapters["chaoxing"] = a
	return s, repo, a, vault, scope
}

func TestReauthorizationPreservesConnectionAndCheckpoint(t *testing.T) {
	s, r, _, v, scope := renewalFixture(t)
	ctx := context.Background()
	cursor := bytes.Clone(r.state.Cursor)
	oldSession := bytes.Clone(r.state.Session)
	c, auth, stale, err := s.BeginReauthorization(ctx, scope)
	if err != nil || c.ID != scope.ConnectionID || auth.Status != "pending" || len(auth.Session) != 0 || !bytes.Equal(r.state.Session, oldSession) {
		t.Fatal(c, auth.Status, err)
	}
	_, _, challenge, err := s.BeginReauthorization(ctx, scope)
	if err != nil || challenge == stale {
		t.Fatal(err)
	}
	if err := s.CancelReauthorization(ctx, scope, stale); err != nil {
		t.Fatal(err)
	}
	if auth, err := s.Reauthorization(ctx, scope, stale); err != nil || auth.Status != "expired" {
		t.Fatal(auth.Status, err)
	}
	if auth, err := s.Reauthorization(ctx, scope, challenge); err != nil || auth.Status != "authorized" || len(auth.Session) != 0 {
		t.Fatal(auth.Status, err)
	}
	if auth, err := s.Reauthorization(ctx, scope, challenge); err != nil || auth.Status != "authorized" {
		t.Fatal(auth.Status, err)
	}
	plain, err := v.Open(scope.UserID, scope.ConnectionID, r.state.Session)
	defer clear(plain)
	if err != nil || string(plain) != "original-account:renewed" || r.state.Connection.State != "active" || r.saves != 1 || !bytes.Equal(cursor, r.state.Cursor) {
		t.Fatal("renewal failed to preserve the existing connection and cursor", err)
	}
}

func TestReauthorizationMismatchAndCancellationPreserveOldLogin(t *testing.T) {
	s, r, a, _, scope := renewalFixture(t)
	ctx := context.Background()
	r.state.Connection.State = "active"
	old := bytes.Clone(r.state.Session)
	a.beginErr = contract.ErrAuthRequired
	if _, _, _, err := s.BeginReauthorization(ctx, scope); !errors.Is(err, contract.ErrAuthRequired) {
		t.Fatal(err)
	}
	a.beginErr = nil
	a.account = "another-account"
	_, _, challenge, err := s.BeginReauthorization(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Reauthorization(ctx, scope, challenge); !errors.Is(err, contract.ErrAccountMismatch) {
		t.Fatal(err)
	}
	_, _, challenge, err = s.BeginReauthorization(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.CancelReauthorization(ctx, scope, challenge); err != nil {
		t.Fatal(err)
	}
	if auth, err := s.Reauthorization(ctx, scope, challenge); err != nil || auth.Status != "expired" {
		t.Fatal(auth.Status, err)
	}
	if r.saves != 0 || r.failed != "" || r.state.Connection.State != "active" || !bytes.Equal(old, r.state.Session) || a.polls != 1 {
		t.Fatal("failed or cancelled challenge modified stored login")
	}
}

func TestReauthorizationRoutesKeepSessionPrivate(t *testing.T) {
	s, _, _, _, _ := renewalFixture(t)
	h := s.Routes()
	request := func(method, path, owner string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req = req.WithContext(httpkit.WithUser(req.Context(), model.User{ID: owner}))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	const path = "/connections/connection/reauthorize"
	if w := request(http.MethodPost, path, "another-owner"); w.Code != 404 {
		t.Fatal(w.Code)
	}
	w := request(http.MethodPost, path, "owner")
	var start struct {
		Challenge string `json:"challenge_id"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &start) != nil || start.Challenge == "" || strings.Contains(w.Body.String(), "private-challenge") {
		t.Fatal(w.Code, w.Body.String())
	}
	if w = request(http.MethodPost, path+"/"+start.Challenge+"/poll", "owner"); w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"authorized"`) || strings.Contains(w.Body.String(), "original-account") {
		t.Fatal(w.Code, w.Body.String())
	}
}
