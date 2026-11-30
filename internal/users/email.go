package users

import (
	"errors"
	"net/http"
	"net/mail"
	"regexp"
	"strconv"
	"strings"

	"academic/backend/internal/httpkit"
	"academic/backend/internal/model"
)

// The app accepts plain ASCII addresses. It treats case variants as one login ID.
var emailPattern = regexp.MustCompile("^[a-z0-9.!#$%&'*+/=?^_`{|}~-]+@[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*$")

func normalizeEmail(raw string) (string, bool) {
	email := strings.ToLower(strings.TrimSpace(raw))
	if len(email) > 254 || !emailPattern.MatchString(email) || strings.IndexByte(email, '@') > 64 {
		return "", false
	}
	address, err := mail.ParseAddress(email)
	return email, err == nil && address.Address == email
}

func (s *Service) loginUser(r *http.Request, username, rawEmail string) (model.User, error) {
	if rawEmail != "" {
		if email, ok := normalizeEmail(rawEmail); ok && username == "" {
			return s.repo.GetByEmail(r.Context(), email)
		}
	} else if validUsername(username) {
		return s.repo.GetByUsername(r.Context(), username)
	}
	return model.User{}, model.ErrNotFound
}

func (s *Service) register(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.sameOrigin(r) {
		httpkit.Error(w, r, 403, "forbidden", "请求来源校验失败")
		return
	}
	if !s.allowAttempt(r, s.registrations) {
		w.Header().Set("Retry-After", strconv.Itoa(int(s.cfg.LoginWindow.Seconds())))
		httpkit.Error(w, r, 429, "rate_limited", "注册请求过多，请稍后重试")
		return
	}
	var in struct {
		Email    string `json:"email"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if httpkit.DecodeJSON(w, r, &in) != nil {
		return
	}
	email, ok := normalizeEmail(in.Email)
	username := strings.TrimSpace(in.Username)
	if !ok || !validUsername(username) || !validPassword(in.Password) {
		httpkit.Error(w, r, 400, "invalid_argument", "请填写有效邮箱、3–32 位用户名和 12–72 字节密码。用户名可用字母、数字、点、下划线和连字符，须以字母或数字开头")
		return
	}
	hash, err := s.hash(in.Password)
	if err == nil {
		_, err = s.repo.Create(r.Context(), model.User{
			Username: username, Email: email, DisplayName: username, PasswordHash: hash, Role: model.RoleUser,
		})
	}
	if errors.Is(err, model.ErrConflict) {
		httpkit.Error(w, r, 409, "conflict", "邮箱或用户名已被使用")
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpkit.WriteJSON(w, http.StatusCreated, map[string]bool{"registered": true})
}
