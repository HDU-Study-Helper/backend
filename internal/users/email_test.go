package users

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"academic/backend/internal/model"
	"golang.org/x/crypto/bcrypt"
)

func TestEmailRegistrationAndSession(t *testing.T) {
	s, repo := fixture(t)
	const password = "student-password-123"
	const registration = `{"email":" Study+Notes@Example.test ","username":"new.student","password":"` + password + `"}`
	register := request(s, "POST", "/auth/register", registration, nil, false)
	expectCode(t, register, http.StatusCreated)
	if len(register.Result().Cookies()) != 0 {
		t.Fatal("registration unexpectedly issued a session")
	}
	user, err := repo.GetByEmail(context.Background(), "study+notes@example.test")
	if err != nil || user.Username != "new.student" || user.Role != model.RoleUser || user.Disabled {
		t.Fatal("registration did not create the expected ordinary account")
	}
	if bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)) != nil {
		t.Fatal("stored password is not the expected bcrypt hash")
	}
	expectCode(t, request(s, "POST", "/auth/register", `{"email":"STUDY+NOTES@example.test","username":"another","password":"`+password+`"}`, nil, false), http.StatusConflict)
	expectCode(t, request(s, "POST", "/auth/register", `{"email":"other@example.test","username":"new.student","password":"`+password+`"}`, nil, false), http.StatusConflict)
	login := request(s, "POST", "/auth/login", `{"email":"STUDY+NOTES@example.test","password":"`+password+`"}`, nil, false)
	expectCode(t, login, http.StatusOK)
	cookies := login.Result().Cookies()
	me := request(s, "GET", "/auth/me", "", cookies, false)
	expectCode(t, me, http.StatusOK)
	if !strings.Contains(me.Body.String(), `"username":"new.student"`) || strings.Contains(me.Body.String(), "@example.test") || strings.Contains(me.Body.String(), user.PasswordHash) {
		t.Fatal("unexpected session account data")
	}
	expectCode(t, request(s, "GET", "/users", "", cookies, false), http.StatusForbidden)
	expectCode(t, request(s, "POST", "/auth/logout", "", cookies, true), http.StatusNoContent)
	expectCode(t, request(s, "GET", "/auth/me", "", cookies, false), http.StatusUnauthorized)
	wrong := request(s, "POST", "/auth/login", `{"email":"study+notes@example.test","password":"bad-password"}`, nil, false)
	unknown := request(s, "POST", "/auth/login", `{"email":"missing@example.test","password":"bad-password"}`, nil, false)
	expectCode(t, wrong, http.StatusUnauthorized)
	expectCode(t, unknown, http.StatusUnauthorized)
	if wrong.Body.String() != unknown.Body.String() {
		t.Fatal("email login discloses whether an account exists")
	}
}

func TestRegistrationRejectsInvalidFieldsOriginAndRepeatedAttempts(t *testing.T) {
	s, _ := fixture(t)
	const body = `{"email":"user@example.test","username":"student.new","password":"fixture-password-123"}`
	for _, invalid := range []string{
		strings.Replace(body, "user@example.test", "bad..address@example.test", 1),
		strings.Replace(body, "fixture-password-123", "short", 1),
		strings.TrimSuffix(body, "}") + `,"role":"admin"}`,
	} {
		expectCode(t, request(s, "POST", "/auth/register", invalid, nil, false), http.StatusBadRequest)
	}
	r := httptest.NewRequest("POST", "/auth/register", strings.NewReader(body))
	r.Header.Set("Origin", "https://elsewhere.test")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Routes().ServeHTTP(w, r)
	expectCode(t, w, http.StatusForbidden)
	s.cfg.LoginLimit = 3
	limited := request(s, "POST", "/auth/register", body, nil, false)
	expectCode(t, limited, http.StatusTooManyRequests)
	if limited.Header().Get("Retry-After") == "" {
		t.Fatal("missing retry interval")
	}
}
