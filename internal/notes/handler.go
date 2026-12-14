package notes

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"

	"studyhub/internal/ai"
	"studyhub/internal/auth"
	"studyhub/internal/security"
)

const (
	MaxUploadBodyBytes = 27 << 20 // 5 files × 5 MB plus multipart overhead
	maxNoteTitleRunes  = 160
	maxNoteBodyRunes   = 100000
	maxPromptRunes     = 2000
)

// Handler serves Notes CRUD, file-upload-to-notes AI conversion, and AI-assisted note editing.
type Handler struct {
	DB *sql.DB
	AI *ai.Client
}

type NoteSummary struct {
	ID             int64  `json:"id"`
	UserID         int64  `json:"user_id"`
	OwnerUsername  string `json:"owner_username"`
	Title          string `json:"title"`
	Excerpt        string `json:"excerpt"`
	SourceFilename string `json:"source_filename"`
	SourceType     string `json:"source_type"`
	HasSourceText  bool   `json:"has_source_text"`
	IsPublic       bool   `json:"is_public"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
}

type NoteDetail struct {
	NoteSummary
	Content string `json:"content"`
}

type noteWriteRequest struct {
	Title    string `json:"title"`
	Content  string `json:"content"`
	IsPublic bool   `json:"is_public"`
}

// ListNotes handles GET /api/notes.
func (h *Handler) ListNotes(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	query := `
		SELECT n.id, n.user_id, u.username, n.title, n.content, n.source_filename, n.source_type,
		       CASE WHEN LENGTH(n.extracted_text) > 0 THEN 1 ELSE 0 END AS has_source_text,
		       n.is_public, n.created_at, n.updated_at
		FROM notes n
		JOIN users u ON u.id = n.user_id
		WHERE (? = 'admin' OR n.user_id = ? OR n.is_public = 1)
		ORDER BY n.updated_at DESC, n.id DESC`

	rows, err := h.DB.Query(query, u.Role, u.ID)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to query notes")
		return
	}
	defer rows.Close()

	notes := make([]NoteSummary, 0)
	for rows.Next() {
		var n NoteSummary
		var content string
		var hasSrcInt, pubInt int
		if err := rows.Scan(
			&n.ID, &n.UserID, &n.OwnerUsername, &n.Title, &content,
			&n.SourceFilename, &n.SourceType, &hasSrcInt, &pubInt,
			&n.CreatedAt, &n.UpdatedAt,
		); err != nil {
			security.WriteJSONError(w, http.StatusInternalServerError, "failed to scan note")
			return
		}
		n.HasSourceText = hasSrcInt == 1
		n.IsPublic = pubInt == 1
		n.Excerpt = makeExcerpt(content, 160)
		notes = append(notes, n)
	}

	security.WriteJSON(w, http.StatusOK, map[string]any{"notes": notes})
}

// ListModels handles GET /api/notes/models, dynamically fetching live models with optional source/brand filters.
func (h *Handler) ListModels(w http.ResponseWriter, r *http.Request) {
	if _, ok := auth.CurrentUser(r.Context()); !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if h.AI == nil || h.AI.Registry == nil {
		security.WriteJSONError(w, http.StatusServiceUnavailable, "model registry unavailable")
		return
	}
	force := strings.EqualFold(r.URL.Query().Get("refresh"), "true")
	brand := strings.TrimSpace(r.URL.Query().Get("brand"))
	source := strings.TrimSpace(r.URL.Query().Get("source"))
	if source == "" {
		source = strings.TrimSpace(r.URL.Query().Get("provider"))
	}

	cat := h.AI.Registry.GetCatalog(r.Context(), force)
	filtered := make([]ai.ModelInfo, 0, len(cat.Models))
	for _, m := range cat.Models {
		if brand != "" && !strings.EqualFold(m.Brand, brand) {
			continue
		}
		if source != "" && !strings.EqualFold(m.Source, source) && !strings.EqualFold(m.Provider, source) {
			continue
		}
		filtered = append(filtered, m)
	}

	security.WriteJSON(w, http.StatusOK, map[string]any{
		"models":     filtered,
		"brands":     cat.Brands,
		"sources":    cat.Sources,
		"providers":  cat.Providers,
		"updated_at": cat.UpdatedAt,
		"total":      len(cat.Models),
	})
}

// CreateNote handles POST /api/notes for manual note creation.
func (h *Handler) CreateNote(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	var req noteWriteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if errMsg := validateNoteWrite(&req); errMsg != "" {
		security.WriteJSONError(w, http.StatusBadRequest, errMsg)
		return
	}

	pubInt := boolToInt(req.IsPublic)
	res, err := h.DB.Exec(
		`INSERT INTO notes (user_id, title, content, source_filename, source_type, extracted_text, is_public)
		 VALUES (?, ?, ?, '', 'manual', '', ?)`,
		u.ID, req.Title, req.Content, pubInt,
	)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to save note")
		return
	}
	id, _ := res.LastInsertId()

	detail, _, err := h.loadNoteDetail(id)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to load saved note")
		return
	}
	security.WriteJSON(w, http.StatusCreated, map[string]any{"note": detail})
}

// UploadNotes handles POST /api/notes/upload: reads uploaded files, extracts text,
// converts them into structured study notes using AI, and saves the note.
func (h *Handler) UploadNotes(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	if err := r.ParseMultipartForm(MaxUploadBodyBytes); err != nil {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid or oversized multipart upload (max 5 files, 5 MB each)")
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}

	headers := collectFileHeaders(r.MultipartForm)
	if len(headers) == 0 {
		security.WriteJSONError(w, http.StatusBadRequest, "please attach at least one file to upload")
		return
	}
	if len(headers) > MaxFilesPerUpload {
		security.WriteJSONError(w, http.StatusBadRequest, "you can upload up to 5 files at a time")
		return
	}

	extracted, filenames, errMsg := readAndExtractFiles(headers)
	if errMsg != "" {
		security.WriteJSONError(w, http.StatusBadRequest, errMsg)
		return
	}

	customTitle := strings.TrimSpace(r.FormValue("title"))
	if len([]rune(customTitle)) > maxNoteTitleRunes {
		security.WriteJSONError(w, http.StatusBadRequest, "title must be 160 characters or fewer")
		return
	}
	instructions := strings.TrimSpace(r.FormValue("prompt"))
	if instructions == "" {
		instructions = strings.TrimSpace(r.FormValue("instructions"))
	}
	if len([]rune(instructions)) > maxPromptRunes {
		security.WriteJSONError(w, http.StatusBadRequest, "instructions must be 2000 characters or fewer")
		return
	}
	isPublic := parseBoolForm(r.FormValue("is_public"))
	shouldSave := true
	if rawSave := strings.TrimSpace(r.FormValue("save")); rawSave != "" {
		shouldSave = parseBoolForm(rawSave)
	}
	aiOpts := AIOptions{
		Model:  strings.TrimSpace(r.FormValue("model")),
		Source: strings.TrimSpace(r.FormValue("source")),
		Brand:  strings.TrimSpace(r.FormValue("brand")),
	}
	if aiOpts.Source == "" {
		aiOpts.Source = strings.TrimSpace(r.FormValue("provider"))
	}

	gen, err := GenerateNoteFromFiles(r.Context(), h.AI, extracted, customTitle, instructions, aiOpts)
	if err != nil {
		security.WriteJSONError(w, http.StatusBadGateway, "AI note generation error: "+err.Error())
		return
	}

	if !shouldSave {
		security.WriteJSON(w, http.StatusOK, map[string]any{
			"generated_by": gen.GeneratedBy,
			"files":        filenames,
			"generated": map[string]any{
				"title":           gen.Title,
				"content":         gen.Content,
				"source_filename": strings.Join(filenames, ", "),
				"source_type":     "file_ai",
				"is_public":       isPublic,
			},
		})
		return
	}

	combinedSource := combineExtractedText(extracted)
	sourceFilename := truncateRunesPlain(strings.Join(filenames, ", "), 255)
	pubInt := boolToInt(isPublic)

	res, err := h.DB.Exec(
		`INSERT INTO notes (user_id, title, content, source_filename, source_type, extracted_text, is_public)
		 VALUES (?, ?, ?, ?, 'file_ai', ?, ?)`,
		u.ID, gen.Title, gen.Content, sourceFilename, combinedSource, pubInt,
	)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to save generated note")
		return
	}
	id, _ := res.LastInsertId()

	detail, _, err := h.loadNoteDetail(id)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to load generated note")
		return
	}

	security.WriteJSON(w, http.StatusCreated, map[string]any{
		"note":         detail,
		"generated_by": gen.GeneratedBy,
		"files":        filenames,
	})
}

// GetNote handles GET /api/notes/{id}.
func (h *Handler) GetNote(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid note id")
		return
	}

	detail, _, err := h.loadNoteDetail(id)
	if errors.Is(err, sql.ErrNoRows) {
		security.WriteJSONError(w, http.StatusNotFound, "note not found")
		return
	}
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to load note")
		return
	}

	if !detail.IsPublic && u.Role != "admin" && detail.UserID != u.ID {
		security.WriteJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	security.WriteJSON(w, http.StatusOK, map[string]any{"note": detail})
}

// UpdateNote handles PUT /api/notes/{id} for manual note edits.
func (h *Handler) UpdateNote(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid note id")
		return
	}

	var ownerID int64
	err = h.DB.QueryRow(`SELECT user_id FROM notes WHERE id = ?`, id).Scan(&ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		security.WriteJSONError(w, http.StatusNotFound, "note not found")
		return
	}
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "lookup failed")
		return
	}
	if u.Role != "admin" && ownerID != u.ID {
		security.WriteJSONError(w, http.StatusForbidden, "forbidden: you do not own this note")
		return
	}

	var req noteWriteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if errMsg := validateNoteWrite(&req); errMsg != "" {
		security.WriteJSONError(w, http.StatusBadRequest, errMsg)
		return
	}

	if _, err := h.DB.Exec(
		`UPDATE notes SET title = ?, content = ?, is_public = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		req.Title, req.Content, boolToInt(req.IsPublic), id,
	); err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to update note")
		return
	}

	detail, _, err := h.loadNoteDetail(id)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to reload note")
		return
	}
	security.WriteJSON(w, http.StatusOK, map[string]any{"note": detail})
}

// AIEditNote handles POST /api/notes/{id}/ai-edit so students can edit a note by prompting the AI.
func (h *Handler) AIEditNote(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid note id")
		return
	}

	detail, storedSourceText, err := h.loadNoteDetail(id)
	if errors.Is(err, sql.ErrNoRows) {
		security.WriteJSONError(w, http.StatusNotFound, "note not found")
		return
	}
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to load note")
		return
	}
	if u.Role != "admin" && detail.UserID != u.ID {
		security.WriteJSONError(w, http.StatusForbidden, "forbidden: you do not own this note")
		return
	}

	var (
		prompt           string
		overrideTitle    string
		overrideContent  string
		useSourceContext = true
		shouldSave       = true
		aiOpts           AIOptions
		extraFiles       []ExtractedFile
		extraFilenames   []string
	)

	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(MaxUploadBodyBytes); err != nil {
			security.WriteJSONError(w, http.StatusBadRequest, "invalid or oversized multipart body (max 5 files, 5 MB each)")
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		prompt = strings.TrimSpace(r.FormValue("prompt"))
		overrideTitle = strings.TrimSpace(r.FormValue("title"))
		overrideContent = strings.TrimSpace(r.FormValue("content"))
		aiOpts.Model = strings.TrimSpace(r.FormValue("model"))
		aiOpts.Source = strings.TrimSpace(r.FormValue("source"))
		if aiOpts.Source == "" {
			aiOpts.Source = strings.TrimSpace(r.FormValue("provider"))
		}
		aiOpts.Brand = strings.TrimSpace(r.FormValue("brand"))
		if rawUse := strings.TrimSpace(r.FormValue("use_source_context")); rawUse != "" {
			useSourceContext = parseBoolForm(rawUse)
		}
		if rawSave := strings.TrimSpace(r.FormValue("save")); rawSave != "" {
			shouldSave = parseBoolForm(rawSave)
		}
		headers := collectFileHeaders(r.MultipartForm)
		if len(headers) > MaxFilesPerUpload {
			security.WriteJSONError(w, http.StatusBadRequest, "you can attach up to 5 files at a time")
			return
		}
		if len(headers) > 0 {
			var errMsg string
			extraFiles, extraFilenames, errMsg = readAndExtractFiles(headers)
			if errMsg != "" {
				security.WriteJSONError(w, http.StatusBadRequest, errMsg)
				return
			}
		}
	} else {
		var req struct {
			Prompt           string `json:"prompt"`
			Title            string `json:"title"`
			Content          string `json:"content"`
			UseSourceContext *bool  `json:"use_source_context"`
			Save             *bool  `json:"save"`
			Model            string `json:"model"`
			Source           string `json:"source"`
			Provider         string `json:"provider"`
			Brand            string `json:"brand"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			security.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		prompt = strings.TrimSpace(req.Prompt)
		overrideTitle = strings.TrimSpace(req.Title)
		overrideContent = strings.TrimSpace(req.Content)
		aiOpts.Model = strings.TrimSpace(req.Model)
		aiOpts.Source = strings.TrimSpace(req.Source)
		if aiOpts.Source == "" {
			aiOpts.Source = strings.TrimSpace(req.Provider)
		}
		aiOpts.Brand = strings.TrimSpace(req.Brand)
		if req.UseSourceContext != nil {
			useSourceContext = *req.UseSourceContext
		}
		if req.Save != nil {
			shouldSave = *req.Save
		}
	}

	if len([]rune(prompt)) < 2 || len([]rune(prompt)) > maxPromptRunes {
		security.WriteJSONError(w, http.StatusBadRequest, "prompt must be 2-2000 characters")
		return
	}

	baseTitle := detail.Title
	if overrideTitle != "" {
		if len([]rune(overrideTitle)) > maxNoteTitleRunes {
			security.WriteJSONError(w, http.StatusBadRequest, "title must be 160 characters or fewer")
			return
		}
		baseTitle = overrideTitle
	}
	baseContent := detail.Content
	if overrideContent != "" {
		if len([]rune(overrideContent)) > maxNoteBodyRunes {
			security.WriteJSONError(w, http.StatusBadRequest, "content exceeds maximum length")
			return
		}
		baseContent = overrideContent
	}

	var srcCtxBuf strings.Builder
	if useSourceContext && strings.TrimSpace(storedSourceText) != "" {
		srcCtxBuf.WriteString(storedSourceText)
	}
	if len(extraFiles) > 0 {
		if srcCtxBuf.Len() > 0 {
			srcCtxBuf.WriteString("\n\n")
		}
		srcCtxBuf.WriteString(combineExtractedText(extraFiles))
	}

	gen, err := EditNoteWithPrompt(r.Context(), h.AI, baseTitle, baseContent, prompt, srcCtxBuf.String(), aiOpts)
	if err != nil {
		security.WriteJSONError(w, http.StatusBadGateway, "AI note edit error: "+err.Error())
		return
	}

	if !shouldSave {
		security.WriteJSON(w, http.StatusOK, map[string]any{
			"generated_by":     gen.GeneratedBy,
			"previous_title":   baseTitle,
			"previous_content": baseContent,
			"generated": map[string]any{
				"title":   gen.Title,
				"content": gen.Content,
			},
		})
		return
	}

	newSourceFilename := detail.SourceFilename
	newExtracted := storedSourceText
	if len(extraFiles) > 0 {
		if newSourceFilename != "" {
			newSourceFilename += ", " + strings.Join(extraFilenames, ", ")
		} else {
			newSourceFilename = strings.Join(extraFilenames, ", ")
		}
		newSourceFilename = truncateRunesPlain(newSourceFilename, 255)
		newExtracted = truncateRunes(srcCtxBuf.String(), MaxExtractedChars)
	}

	if _, err := h.DB.Exec(
		`UPDATE notes
		 SET title = ?, content = ?, source_type = 'ai_edited', source_filename = ?, extracted_text = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?`,
		gen.Title, gen.Content, newSourceFilename, newExtracted, id,
	); err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to save AI-edited note")
		return
	}

	updated, _, err := h.loadNoteDetail(id)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to reload updated note")
		return
	}
	security.WriteJSON(w, http.StatusOK, map[string]any{
		"note":             updated,
		"generated_by":     gen.GeneratedBy,
		"previous_title":   baseTitle,
		"previous_content": baseContent,
	})
}

// DeleteNote handles DELETE /api/notes/{id}.
func (h *Handler) DeleteNote(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid note id")
		return
	}

	var ownerID int64
	err = h.DB.QueryRow(`SELECT user_id FROM notes WHERE id = ?`, id).Scan(&ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		security.WriteJSONError(w, http.StatusNotFound, "note not found")
		return
	}
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "lookup failed")
		return
	}
	if u.Role != "admin" && ownerID != u.ID {
		security.WriteJSONError(w, http.StatusForbidden, "forbidden: you do not own this note")
		return
	}

	if _, err := h.DB.Exec(`DELETE FROM notes WHERE id = ?`, id); err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to delete note")
		return
	}
	security.WriteJSON(w, http.StatusOK, map[string]any{"deleted_id": id})
}

func (h *Handler) loadNoteDetail(id int64) (*NoteDetail, string, error) {
	var d NoteDetail
	var extractedText string
	var pubInt int
	err := h.DB.QueryRow(
		`SELECT n.id, n.user_id, u.username, n.title, n.content, n.source_filename, n.source_type,
		        n.extracted_text, n.is_public, n.created_at, n.updated_at
		 FROM notes n
		 JOIN users u ON u.id = n.user_id
		 WHERE n.id = ?`,
		id,
	).Scan(
		&d.ID, &d.UserID, &d.OwnerUsername, &d.Title, &d.Content,
		&d.SourceFilename, &d.SourceType, &extractedText, &pubInt,
		&d.CreatedAt, &d.UpdatedAt,
	)
	if err != nil {
		return nil, "", err
	}
	d.IsPublic = pubInt == 1
	d.HasSourceText = strings.TrimSpace(extractedText) != ""
	d.Excerpt = makeExcerpt(d.Content, 160)
	return &d, extractedText, nil
}

func collectFileHeaders(form *multipart.Form) []*multipart.FileHeader {
	if form == nil {
		return nil
	}
	var out []*multipart.FileHeader
	out = append(out, form.File["files"]...)
	out = append(out, form.File["file"]...)
	return out
}

func readAndExtractFiles(headers []*multipart.FileHeader) ([]ExtractedFile, []string, string) {
	extracted := make([]ExtractedFile, 0, len(headers))
	filenames := make([]string, 0, len(headers))

	for _, fh := range headers {
		name := SanitizeFilename(fh.Filename)
		if fh.Size > MaxFileBytes {
			return nil, nil, "file \"" + name + "\" exceeds the 5 MB per-file limit"
		}
		f, err := fh.Open()
		if err != nil {
			return nil, nil, "failed to open uploaded file \"" + name + "\""
		}
		data, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
		_ = f.Close()
		if err != nil {
			return nil, nil, "failed to read uploaded file \"" + name + "\""
		}
		if len(data) > MaxFileBytes {
			return nil, nil, "file \"" + name + "\" exceeds the 5 MB per-file limit"
		}
		text, err := ExtractTextFromFile(name, data)
		if err != nil {
			return nil, nil, err.Error()
		}
		extracted = append(extracted, ExtractedFile{Filename: name, Text: text})
		filenames = append(filenames, name)
	}
	return extracted, filenames, ""
}

func combineExtractedText(files []ExtractedFile) string {
	var b strings.Builder
	for i, f := range files {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("=== File: " + f.Filename + " ===\n")
		b.WriteString(f.Text)
	}
	return truncateRunes(b.String(), MaxExtractedChars)
}

func validateNoteWrite(req *noteWriteRequest) string {
	req.Title = strings.TrimSpace(req.Title)
	req.Content = strings.TrimSpace(req.Content)
	if len([]rune(req.Title)) < 2 || len([]rune(req.Title)) > maxNoteTitleRunes {
		return "title must be 2-160 characters"
	}
	if len([]rune(req.Content)) == 0 || len([]rune(req.Content)) > maxNoteBodyRunes {
		return "content must be 1-100000 characters"
	}
	return ""
}

func parseID(raw string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid id")
	}
	return id, nil
}

func parseBoolForm(v string) bool {
	s := strings.ToLower(strings.TrimSpace(v))
	return s == "true" || s == "1" || s == "yes" || s == "on"
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func makeExcerpt(s string, maxRunes int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

func truncateRunesPlain(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}
