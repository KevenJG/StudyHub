package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"studyhub/internal/security"
)

const SessionCookieName = "studyhub_session"

type contextKey string

const userContextKey contextKey = "current_user"

// User represents an authenticated user account.
type User struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	Email     string `json:"email"`
	Role      string `json:"role"`
	CSRFToken string `json:"-"`
	ViaBearer bool   `json:"-"`
}

// Service handles user registration, login, session lookup, and RBAC.
type Service struct {
	DB           *sql.DB
	CookieSecure bool
}

var (
	usernameRe = regexp.MustCompile(`^[a-zA-Z0-9_.-]{3,32}$`)
	emailRe    = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)
)

// CurrentUser extracts the authenticated user from the request context.
func CurrentUser(ctx context.Context) (*User, bool) {
	u, ok := ctx.Value(userContextKey).(*User)
	return u, ok && u != nil
}

// Register handles POST /api/auth/register (always assigns 'member' role).
func (s *Service) Register(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	req.Username = strings.TrimSpace(req.Username)
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))

	if !usernameRe.MatchString(req.Username) {
		security.WriteJSONError(w, http.StatusBadRequest, "username must be 3-32 chars (letters, numbers, _, ., -)")
		return
	}
	if !emailRe.MatchString(req.Email) || len(req.Email) > 120 {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid email address")
		return
	}
	if len(req.Password) < 8 || len(req.Password) > 72 {
		security.WriteJSONError(w, http.StatusBadRequest, "password must be 8-72 characters")
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to hash password")
		return
	}

	res, err := s.DB.Exec(
		`INSERT INTO users (username, email, password_hash, role) VALUES (?, ?, ?, 'member')`,
		req.Username, req.Email, string(hash),
	)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			security.WriteJSONError(w, http.StatusConflict, "username or email already exists")
			return
		}
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to create user")
		return
	}

	id, _ := res.LastInsertId()
	security.WriteJSON(w, http.StatusCreated, map[string]any{
		"user": User{
			ID:       id,
			Username: req.Username,
			Email:    req.Email,
			Role:     "member",
		},
	})
}

// Login handles POST /api/auth/login.
func (s *Service) Login(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Identifier string `json:"identifier"` // username or email
		Password   string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	ident := strings.TrimSpace(req.Identifier)
	if ident == "" || req.Password == "" {
		security.WriteJSONError(w, http.StatusBadRequest, "identifier and password are required")
		return
	}

	var u User
	var passHash string
	err := s.DB.QueryRow(
		`SELECT id, username, email, password_hash, role FROM users WHERE username = ? OR email = ?`,
		ident, strings.ToLower(ident),
	).Scan(&u.ID, &u.Username, &u.Email, &passHash, &u.Role)
	if errors.Is(err, sql.ErrNoRows) || bcrypt.CompareHashAndPassword([]byte(passHash), []byte(req.Password)) != nil {
		security.WriteJSONError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "authentication error")
		return
	}

	rawToken, err := security.GenerateToken(32)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "session creation failed")
		return
	}
	csrfToken, err := security.GenerateToken(24)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "session creation failed")
		return
	}

	expiresAt := time.Now().UTC().Add(24 * time.Hour)
	_, err = s.DB.Exec(
		`INSERT INTO sessions (user_id, token_hash, csrf_token, expires_at) VALUES (?, ?, ?, ?)`,
		u.ID, security.HashToken(rawToken), csrfToken, expiresAt.Format(time.RFC3339),
	)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to persist session")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    rawToken,
		Path:     "/",
		Expires:  expiresAt,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.CookieSecure,
	})

	security.WriteJSON(w, http.StatusOK, map[string]any{
		"user":       u,
		"token":      rawToken,
		"csrf_token": csrfToken,
		"expires_at": expiresAt.Format(time.RFC3339),
	})
}

// Logout handles POST /api/auth/logout.
func (s *Service) Logout(w http.ResponseWriter, r *http.Request) {
	if rawToken, _ := extractToken(r); rawToken != "" {
		_, _ = s.DB.Exec(`DELETE FROM sessions WHERE token_hash = ?`, security.HashToken(rawToken))
	}
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.CookieSecure,
	})
	security.WriteJSON(w, http.StatusOK, map[string]string{"status": "logged_out"})
}

// Me handles GET /api/auth/me.
func (s *Service) Me(w http.ResponseWriter, r *http.Request) {
	u, ok := CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	security.WriteJSON(w, http.StatusOK, map[string]any{
		"user":       u,
		"csrf_token": u.CSRFToken,
	})
}

// ListUsers handles GET /api/admin/users (admin only).
func (s *Service) ListUsers(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.Query(`SELECT id, username, email, role FROM users ORDER BY id ASC`)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to list users")
		return
	}
	defer rows.Close()

	var users []User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Username, &u.Email, &u.Role); err != nil {
			security.WriteJSONError(w, http.StatusInternalServerError, "scan error")
			return
		}
		users = append(users, u)
	}
	security.WriteJSON(w, http.StatusOK, map[string]any{"users": users})
}

// UpdateUserRole handles PATCH /api/admin/users/{id}/role (admin only).
func (s *Service) UpdateUserRole(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid user id")
		return
	}
	var req struct {
		Role string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Role != "admin" && req.Role != "member" {
		security.WriteJSONError(w, http.StatusBadRequest, "role must be 'admin' or 'member'")
		return
	}
	res, err := s.DB.Exec(`UPDATE users SET role = ? WHERE id = ?`, req.Role, id)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to update role")
		return
	}
	aff, _ := res.RowsAffected()
	if aff == 0 {
		security.WriteJSONError(w, http.StatusNotFound, "user not found")
		return
	}
	security.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "role": req.Role})
}

// RequireAuth enforces valid session authentication and CSRF checks for cookie-based mutations.
func (s *Service) RequireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rawToken, viaBearer := extractToken(r)
		if rawToken == "" {
			security.WriteJSONError(w, http.StatusUnauthorized, "authentication required")
			return
		}

		var u User
		var expiresStr string
		err := s.DB.QueryRow(
			`SELECT u.id, u.username, u.email, u.role, s.csrf_token, s.expires_at
			 FROM sessions s
			 JOIN users u ON u.id = s.user_id
			 WHERE s.token_hash = ?`,
			security.HashToken(rawToken),
		).Scan(&u.ID, &u.Username, &u.Email, &u.Role, &u.CSRFToken, &expiresStr)
		if errors.Is(err, sql.ErrNoRows) {
			security.WriteJSONError(w, http.StatusUnauthorized, "invalid or expired session")
			return
		}
		if err != nil {
			security.WriteJSONError(w, http.StatusInternalServerError, "session lookup error")
			return
		}

		expiresAt, err := time.Parse(time.RFC3339, expiresStr)
		if err != nil || time.Now().UTC().After(expiresAt) {
			_, _ = s.DB.Exec(`DELETE FROM sessions WHERE token_hash = ?`, security.HashToken(rawToken))
			security.WriteJSONError(w, http.StatusUnauthorized, "session expired")
			return
		}

		u.ViaBearer = viaBearer

		// Enforce CSRF token on state-changing requests authenticated via cookies.
		if !viaBearer && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch || r.Method == http.MethodDelete) {
			headerCSRF := r.Header.Get("X-CSRF-Token")
			if !security.ConstantTimeEqual(headerCSRF, u.CSRFToken) {
				security.WriteJSONError(w, http.StatusForbidden, "invalid or missing CSRF token")
				return
			}
		}

		ctx := context.WithValue(r.Context(), userContextKey, &u)
		next(w, r.WithContext(ctx))
	}
}

// RequireRole enforces an allowed role after RequireAuth.
func (s *Service) RequireRole(role string, next http.HandlerFunc) http.HandlerFunc {
	return s.RequireAuth(func(w http.ResponseWriter, r *http.Request) {
		u, ok := CurrentUser(r.Context())
		if !ok || u.Role != role {
			security.WriteJSONError(w, http.StatusForbidden, "forbidden: insufficient role")
			return
		}
		next(w, r)
	})
}

func extractToken(r *http.Request) (token string, viaBearer bool) {
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(authz), "bearer ") {
		t := strings.TrimSpace(authz[7:])
		if t != "" {
			return t, true
		}
	}
	if c, err := r.Cookie(SessionCookieName); err == nil && strings.TrimSpace(c.Value) != "" {
		return strings.TrimSpace(c.Value), false
	}
	return "", false
}
