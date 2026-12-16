package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ledongthuc/pdf"
)

type Note struct {
	ID             int64  `json:"id"`
	UserID         int64  `json:"user_id"`
	OwnerUsername  string `json:"owner_username"`
	Title          string `json:"title"`
	Content        string `json:"content"`
	SourceType     string `json:"source_type"`
	SourceFilename string `json:"source_filename"`
	IsPublic       bool   `json:"is_public"`
	UpdatedAt      string `json:"updated_at"`
}

func notesPageHandler(w http.ResponseWriter, r *http.Request, s Session) {
	_ = tpl.ExecuteTemplate(w, "notes.html", map[string]any{
		"User":   s,
		"Active": "notes",
	})
}

func apiListNotes(w http.ResponseWriter, r *http.Request, s Session) {
	rows, err := db.Query(`
		SELECT n.id, n.user_id, u.username, n.title, n.content, n.source_type, n.source_filename, n.is_public, n.updated_at
		FROM notes n
		JOIN users u ON u.id = n.user_id
		WHERE (? = 'admin' OR n.user_id = ? OR n.is_public = 1)
		ORDER BY n.updated_at DESC, n.id DESC`,
		s.Role, s.UserID,
	)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to load notes")
		return
	}
	defer rows.Close()

	list := []Note{}
	for rows.Next() {
		var n Note
		var pub int
		if err := rows.Scan(&n.ID, &n.UserID, &n.OwnerUsername, &n.Title, &n.Content, &n.SourceType, &n.SourceFilename, &pub, &n.UpdatedAt); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to read notes")
			return
		}
		n.IsPublic = pub == 1
		list = append(list, n)
	}
	writeJSON(w, http.StatusOK, map[string]any{"notes": list})
}

func apiCreateNote(w http.ResponseWriter, r *http.Request, s Session) {
	var req struct {
		Title    string `json:"title"`
		Content  string `json:"content"`
		IsPublic bool   `json:"is_public"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	req.Content = strings.TrimSpace(req.Content)
	if len(req.Title) < 2 || len(req.Title) > 160 || req.Content == "" {
		writeJSONError(w, http.StatusBadRequest, "title (2-160 chars) and content are required")
		return
	}

	pub := 0
	if req.IsPublic {
		pub = 1
	}
	res, err := db.Exec(
		`INSERT INTO notes (user_id, title, content, source_type, is_public) VALUES (?, ?, ?, 'manual', ?)`,
		s.UserID, req.Title, req.Content, pub,
	)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save note")
		return
	}
	id, _ := res.LastInsertId()
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "title": req.Title})
}

func apiGetNote(w http.ResponseWriter, r *http.Request, s Session) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid note id")
		return
	}
	var n Note
	var pub int
	err = db.QueryRow(`
		SELECT n.id, n.user_id, u.username, n.title, n.content, n.source_type, n.source_filename, n.is_public, n.updated_at
		FROM notes n JOIN users u ON u.id = n.user_id WHERE n.id = ?`, id,
	).Scan(&n.ID, &n.UserID, &n.OwnerUsername, &n.Title, &n.Content, &n.SourceType, &n.SourceFilename, &pub, &n.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSONError(w, http.StatusNotFound, "note not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to load note")
		return
	}
	n.IsPublic = pub == 1
	if !n.IsPublic && !s.IsAdmin() && n.UserID != s.UserID {
		writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"note": n})
}

func apiUpdateNote(w http.ResponseWriter, r *http.Request, s Session) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid note id")
		return
	}
	var ownerID int64
	if err := db.QueryRow(`SELECT user_id FROM notes WHERE id = ?`, id).Scan(&ownerID); err != nil {
		writeJSONError(w, http.StatusNotFound, "note not found")
		return
	}
	if !s.IsAdmin() && ownerID != s.UserID {
		writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	var req struct {
		Title    string `json:"title"`
		Content  string `json:"content"`
		IsPublic bool   `json:"is_public"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	req.Content = strings.TrimSpace(req.Content)
	if len(req.Title) < 2 || len(req.Title) > 160 || req.Content == "" {
		writeJSONError(w, http.StatusBadRequest, "title (2-160 chars) and content are required")
		return
	}
	pub := 0
	if req.IsPublic {
		pub = 1
	}
	_, err = db.Exec(
		`UPDATE notes SET title = ?, content = ?, is_public = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		req.Title, req.Content, pub, id,
	)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to update note")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "note updated"})
}

func apiDeleteNote(w http.ResponseWriter, r *http.Request, s Session) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid note id")
		return
	}
	var ownerID int64
	if err := db.QueryRow(`SELECT user_id FROM notes WHERE id = ?`, id).Scan(&ownerID); err != nil {
		writeJSONError(w, http.StatusNotFound, "note not found")
		return
	}
	if !s.IsAdmin() && ownerID != s.UserID {
		writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	_, _ = db.Exec(`DELETE FROM notes WHERE id = ?`, id)
	writeJSON(w, http.StatusOK, map[string]any{"deleted_id": id})
}

func apiUploadNote(w http.ResponseWriter, r *http.Request, s Session) {
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read uploaded file")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "please choose a file to upload")
		return
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, 5<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read file")
		return
	}

	text, err := extractUploadedText(header.Filename, data)
	if err != nil || strings.TrimSpace(text) == "" {
		writeJSONError(w, http.StatusBadRequest, "could not extract text from file (supported: .txt, .md, .csv, .json, .pdf)")
		return
	}
	if len(text) > 12000 {
		text = text[:12000]
	}

	customTitle := strings.TrimSpace(r.FormValue("title"))
	instructions := strings.TrimSpace(r.FormValue("prompt"))
	isPublic := r.FormValue("is_public") == "true"

	sysPrompt := `Return ONLY valid JSON with no markdown fences:
{"title":"Concise note title","content":"Well-structured Markdown study notes"}`
	userPrompt := fmt.Sprintf("Convert this uploaded file (%s) into clear study notes.\nInstructions: %s\n\nContent:\n%s", header.Filename, instructions, text)

	by, raw, err := callAIJSON(r.Context(), sysPrompt, userPrompt, r.FormValue("source"), r.FormValue("model"))
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	var gen struct {
		Title   string `json:"title"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(raw, &gen); err != nil || strings.TrimSpace(gen.Content) == "" {
		writeJSONError(w, http.StatusBadGateway, "AI returned invalid note JSON")
		return
	}
	title := customTitle
	if title == "" {
		title = strings.TrimSpace(gen.Title)
	}
	if title == "" {
		title = strings.TrimSuffix(header.Filename, filepath.Ext(header.Filename)) + " Notes"
	}

	pub := 0
	if isPublic {
		pub = 1
	}
	res, err := db.Exec(
		`INSERT INTO notes (user_id, title, content, source_type, source_filename, is_public) VALUES (?, ?, ?, 'ai_upload', ?, ?)`,
		s.UserID, title, strings.TrimSpace(gen.Content), header.Filename, pub,
	)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save generated note")
		return
	}
	id, _ := res.LastInsertId()
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "title": title, "generated_by": by})
}

func apiAIEditNote(w http.ResponseWriter, r *http.Request, s Session) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid note id")
		return
	}
	var ownerID int64
	if err := db.QueryRow(`SELECT user_id FROM notes WHERE id = ?`, id).Scan(&ownerID); err != nil {
		writeJSONError(w, http.StatusNotFound, "note not found")
		return
	}
	if !s.IsAdmin() && ownerID != s.UserID {
		writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	var req struct {
		Title   string `json:"title"`
		Content string `json:"content"`
		Prompt  string `json:"prompt"`
		Source  string `json:"source"`
		Model   string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if strings.TrimSpace(req.Prompt) == "" {
		writeJSONError(w, http.StatusBadRequest, "AI edit prompt is required")
		return
	}

	sysPrompt := `Return ONLY valid JSON with no markdown fences:
{"title":"Updated note title","content":"Complete updated Markdown note"}`
	userPrompt := fmt.Sprintf("Edit instruction: %s\n\nTitle: %s\n\nCurrent note:\n%s", req.Prompt, req.Title, req.Content)

	by, raw, err := callAIJSON(r.Context(), sysPrompt, userPrompt, req.Source, req.Model)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	var gen struct {
		Title   string `json:"title"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(raw, &gen); err != nil || strings.TrimSpace(gen.Content) == "" {
		writeJSONError(w, http.StatusBadGateway, "AI returned invalid note JSON")
		return
	}
	title := strings.TrimSpace(gen.Title)
	if title == "" {
		title = strings.TrimSpace(req.Title)
	}

	_, err = db.Exec(
		`UPDATE notes SET title = ?, content = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		title, strings.TrimSpace(gen.Content), id,
	)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save AI edit")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"title":        title,
		"content":      strings.TrimSpace(gen.Content),
		"generated_by": by,
	})
}

func extractUploadedText(filename string, data []byte) (string, error) {
	if strings.EqualFold(filepath.Ext(filename), ".pdf") {
		r, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return "", err
		}
		var sb strings.Builder
		for i := 1; i <= r.NumPage(); i++ {
			p := r.Page(i)
			if p.V.IsNull() {
				continue
			}
			txt, err := p.GetPlainText(nil)
			if err == nil {
				sb.WriteString(txt)
				sb.WriteString("\n")
			}
		}
		return sb.String(), nil
	}
	return string(data), nil
}
