package main

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func loginHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := currentSession(r); ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if r.Method == http.MethodGet {
		_ = tpl.ExecuteTemplate(w, "login.html", map[string]any{"Notice": r.URL.Query().Get("msg")})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ip := clientIP(r)
	if wait := loginLimiter.blocked(ip); wait > 0 {
		w.WriteHeader(http.StatusTooManyRequests)
		msg := fmt.Sprintf("Too many failed attempts. Try again in %d seconds.", int(wait.Round(time.Second).Seconds())+1)
		_ = tpl.ExecuteTemplate(w, "login.html", map[string]any{"Error": msg})
		return
	}

	ident := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")

	var id int64
	var username, role, hash string
	err := db.QueryRow(
		`SELECT id, username, role, password_hash FROM users WHERE username = ? OR email = ?`,
		ident, strings.ToLower(ident),
	).Scan(&id, &username, &role, &hash)

	if err != nil || bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		loginLimiter.fail(ip)
		w.WriteHeader(http.StatusUnauthorized)
		_ = tpl.ExecuteTemplate(w, "login.html", map[string]any{"Error": "Invalid username or password."})
		return
	}

	loginLimiter.reset(ip)
	startSession(w, Session{UserID: id, Username: username, Role: role})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func registerHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := currentSession(r); ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if r.Method == http.MethodGet {
		_ = tpl.ExecuteTemplate(w, "register.html", nil)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	username := strings.TrimSpace(r.FormValue("username"))
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	password := r.FormValue("password")

	if len(username) < 3 || len(username) > 32 {
		_ = tpl.ExecuteTemplate(w, "register.html", map[string]any{"Error": "Username must be 3-32 characters."})
		return
	}
	if !strings.Contains(email, "@") {
		_ = tpl.ExecuteTemplate(w, "register.html", map[string]any{"Error": "Please enter a valid email address."})
		return
	}
	if len(password) < 8 {
		_ = tpl.ExecuteTemplate(w, "register.html", map[string]any{"Error": "Password must be at least 8 characters."})
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		_ = tpl.ExecuteTemplate(w, "register.html", map[string]any{"Error": "Could not hash password."})
		return
	}

	_, err = db.Exec(
		`INSERT INTO users (username, email, password_hash, role) VALUES (?, ?, ?, 'member')`,
		username, email, string(hash),
	)
	if err != nil {
		_ = tpl.ExecuteTemplate(w, "register.html", map[string]any{"Error": "Username or email is already taken."})
		return
	}

	http.Redirect(w, r, "/login?msg=Account+created.+Please+sign+in.", http.StatusSeeOther)
}

func logoutHandler(w http.ResponseWriter, r *http.Request) {
	endSession(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// usersPageHandler lets admins add users and toggle admin/member roles (matches school-app).
func usersPageHandler(w http.ResponseWriter, r *http.Request, s Session) {
	var msg string
	success := true
	if r.Method == http.MethodPost {
		if r.FormValue("action") == "create" {
			username := strings.TrimSpace(r.FormValue("username"))
			email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
			password := r.FormValue("password")
			role := r.FormValue("role")
			if role != "admin" {
				role = "member"
			}
			if len(username) < 3 || !strings.Contains(email, "@") || len(password) < 8 {
				msg = "Username (min 3), valid email, and password (min 8) are required."
				success = false
			} else {
				hash, _ := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
				if _, err := db.Exec(
					`INSERT INTO users (username, email, password_hash, role) VALUES (?, ?, ?, ?)`,
					username, email, string(hash), role,
				); err != nil {
					msg = "Username or email already exists."
					success = false
				} else {
					msg = "User added."
				}
			}
		} else {
			id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
			role := r.FormValue("role")
			if id > 0 && (role == "admin" || role == "member") {
				if id == s.UserID && role != "admin" {
					msg = "You cannot demote yourself."
					success = false
				} else {
					_, _ = db.Exec(`UPDATE users SET role = ? WHERE id = ?`, role, id)
					msg = "User role updated."
				}
			}
		}
	}

	type userRow struct {
		ID        int64
		Username  string
		Email     string
		Role      string
		CreatedAt string
	}
	rows, err := db.Query(`SELECT id, username, email, role, created_at FROM users ORDER BY id ASC`)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var users []userRow
	for rows.Next() {
		var u userRow
		if rows.Scan(&u.ID, &u.Username, &u.Email, &u.Role, &u.CreatedAt) == nil {
			users = append(users, u)
		}
	}
	_ = tpl.ExecuteTemplate(w, "users.html", map[string]any{
		"User":    s,
		"Active":  "users",
		"Users":   users,
		"Message": msg,
		"Success": success,
	})
}
