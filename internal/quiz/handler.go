package quiz

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"studyhub/internal/auth"
	"studyhub/internal/security"
)

// Handler serves Quiz CRUD, attempt grading, and GLM AI quiz generation.
type Handler struct {
	DB  *sql.DB
	GLM *GLMClient
}

type QuizSummary struct {
	ID            int64  `json:"id"`
	UserID        int64  `json:"user_id"`
	OwnerUsername string `json:"owner_username"`
	Title         string `json:"title"`
	Topic         string `json:"topic"`
	Difficulty    string `json:"difficulty"`
	Source        string `json:"source"`
	IsPublic      bool   `json:"is_public"`
	QuestionCount int    `json:"question_count"`
	CreatedAt     string `json:"created_at"`
	UpdatedAt     string `json:"updated_at"`
}

type QuestionDTO struct {
	ID           int64    `json:"id,omitempty"`
	Prompt       string   `json:"prompt"`
	Options      []string `json:"options"`
	CorrectIndex *int     `json:"correct_index,omitempty"`
	Explanation  string   `json:"explanation,omitempty"`
	Position     int      `json:"position"`
}

type QuizDetail struct {
	QuizSummary
	Questions []QuestionDTO `json:"questions"`
}

type quizWriteRequest struct {
	Title      string        `json:"title"`
	Topic      string        `json:"topic"`
	Difficulty string        `json:"difficulty"`
	IsPublic   bool          `json:"is_public"`
	Questions  []QuestionDTO `json:"questions"`
}

// ListQuizzes handles GET /api/quizzes.
func (h *Handler) ListQuizzes(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	query := `
		SELECT q.id, q.user_id, u.username, q.title, q.topic, q.difficulty, q.source, q.is_public,
		       COUNT(qq.id) AS question_count, q.created_at, q.updated_at
		FROM quizzes q
		JOIN users u ON u.id = q.user_id
		LEFT JOIN quiz_questions qq ON qq.quiz_id = q.id
		WHERE (? = 'admin' OR q.user_id = ? OR q.is_public = 1)
		GROUP BY q.id
		ORDER BY q.updated_at DESC, q.id DESC`

	rows, err := h.DB.Query(query, u.Role, u.ID)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to query quizzes")
		return
	}
	defer rows.Close()

	quizzes := make([]QuizSummary, 0)
	for rows.Next() {
		var q QuizSummary
		var pubInt int
		if err := rows.Scan(
			&q.ID, &q.UserID, &q.OwnerUsername, &q.Title, &q.Topic,
			&q.Difficulty, &q.Source, &pubInt, &q.QuestionCount, &q.CreatedAt, &q.UpdatedAt,
		); err != nil {
			security.WriteJSONError(w, http.StatusInternalServerError, "failed to scan quiz")
			return
		}
		q.IsPublic = pubInt == 1
		quizzes = append(quizzes, q)
	}

	security.WriteJSON(w, http.StatusOK, map[string]any{"quizzes": quizzes})
}

// CreateQuiz handles POST /api/quizzes.
func (h *Handler) CreateQuiz(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	var req quizWriteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if errMsg := validateQuizWrite(&req); errMsg != "" {
		security.WriteJSONError(w, http.StatusBadRequest, errMsg)
		return
	}

	id, err := h.insertQuiz(u.ID, req.Title, req.Topic, req.Difficulty, "manual", req.IsPublic, req.Questions)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to save quiz")
		return
	}

	detail, err := h.loadQuizDetail(id, true)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to load saved quiz")
		return
	}
	security.WriteJSON(w, http.StatusCreated, map[string]any{"quiz": detail})
}

// GetQuiz handles GET /api/quizzes/{id}.
func (h *Handler) GetQuiz(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid quiz id")
		return
	}

	detail, err := h.loadQuizDetail(id, true)
	if errors.Is(err, sql.ErrNoRows) {
		security.WriteJSONError(w, http.StatusNotFound, "quiz not found")
		return
	}
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to load quiz")
		return
	}

	isOwnerOrAdmin := u.Role == "admin" || detail.UserID == u.ID
	if !detail.IsPublic && !isOwnerOrAdmin {
		security.WriteJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	// Hide answers from non-owners unless they are the creator/admin.
	if !isOwnerOrAdmin {
		for i := range detail.Questions {
			detail.Questions[i].CorrectIndex = nil
			detail.Questions[i].Explanation = ""
		}
	}

	security.WriteJSON(w, http.StatusOK, map[string]any{"quiz": detail})
}

// UpdateQuiz handles PUT /api/quizzes/{id}.
func (h *Handler) UpdateQuiz(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid quiz id")
		return
	}

	var ownerID int64
	err = h.DB.QueryRow(`SELECT user_id FROM quizzes WHERE id = ?`, id).Scan(&ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		security.WriteJSONError(w, http.StatusNotFound, "quiz not found")
		return
	}
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "lookup failed")
		return
	}
	if u.Role != "admin" && ownerID != u.ID {
		security.WriteJSONError(w, http.StatusForbidden, "forbidden: you do not own this quiz")
		return
	}

	var req quizWriteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if errMsg := validateQuizWrite(&req); errMsg != "" {
		security.WriteJSONError(w, http.StatusBadRequest, errMsg)
		return
	}

	tx, err := h.DB.Begin()
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "transaction error")
		return
	}
	defer func() { _ = tx.Rollback() }()

	pubInt := 0
	if req.IsPublic {
		pubInt = 1
	}
	if _, err := tx.Exec(
		`UPDATE quizzes SET title = ?, topic = ?, difficulty = ?, is_public = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		req.Title, req.Topic, req.Difficulty, pubInt, id,
	); err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to update quiz")
		return
	}

	if _, err := tx.Exec(`DELETE FROM quiz_questions WHERE quiz_id = ?`, id); err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to replace questions")
		return
	}

	for idx, q := range req.Questions {
		optBytes, _ := json.Marshal(q.Options)
		if _, err := tx.Exec(
			`INSERT INTO quiz_questions (quiz_id, prompt, options_json, correct_index, explanation, position) VALUES (?, ?, ?, ?, ?, ?)`,
			id, q.Prompt, string(optBytes), *q.CorrectIndex, q.Explanation, idx,
		); err != nil {
			security.WriteJSONError(w, http.StatusInternalServerError, "failed to insert question")
			return
		}
	}

	if err := tx.Commit(); err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "commit failed")
		return
	}

	detail, err := h.loadQuizDetail(id, true)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to reload quiz")
		return
	}
	security.WriteJSON(w, http.StatusOK, map[string]any{"quiz": detail})
}

// DeleteQuiz handles DELETE /api/quizzes/{id}.
func (h *Handler) DeleteQuiz(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid quiz id")
		return
	}

	var ownerID int64
	err = h.DB.QueryRow(`SELECT user_id FROM quizzes WHERE id = ?`, id).Scan(&ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		security.WriteJSONError(w, http.StatusNotFound, "quiz not found")
		return
	}
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "lookup failed")
		return
	}
	if u.Role != "admin" && ownerID != u.ID {
		security.WriteJSONError(w, http.StatusForbidden, "forbidden: you do not own this quiz")
		return
	}

	if _, err := h.DB.Exec(`DELETE FROM quizzes WHERE id = ?`, id); err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to delete quiz")
		return
	}
	security.WriteJSON(w, http.StatusOK, map[string]any{"deleted_id": id})
}

// SubmitAttempt handles POST /api/quizzes/{id}/attempt.
func (h *Handler) SubmitAttempt(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid quiz id")
		return
	}

	detail, err := h.loadQuizDetail(id, true)
	if errors.Is(err, sql.ErrNoRows) {
		security.WriteJSONError(w, http.StatusNotFound, "quiz not found")
		return
	}
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to load quiz")
		return
	}
	if !detail.IsPublic && u.Role != "admin" && detail.UserID != u.ID {
		security.WriteJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	var req struct {
		Answers []int `json:"answers"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if len(req.Answers) != len(detail.Questions) {
		security.WriteJSONError(w, http.StatusBadRequest, "answers length must match question count")
		return
	}

	type reviewItem struct {
		QuestionID    int64  `json:"question_id"`
		SelectedIndex int    `json:"selected_index"`
		CorrectIndex  int    `json:"correct_index"`
		IsCorrect     bool   `json:"is_correct"`
		Explanation   string `json:"explanation"`
	}

	score := 0
	reviews := make([]reviewItem, len(detail.Questions))
	for i, q := range detail.Questions {
		sel := req.Answers[i]
		corr := 0
		if q.CorrectIndex != nil {
			corr = *q.CorrectIndex
		}
		correct := sel == corr
		if correct {
			score++
		}
		reviews[i] = reviewItem{
			QuestionID:    q.ID,
			SelectedIndex: sel,
			CorrectIndex:  corr,
			IsCorrect:     correct,
			Explanation:   q.Explanation,
		}
	}

	ansBytes, _ := json.Marshal(req.Answers)
	res, err := h.DB.Exec(
		`INSERT INTO quiz_attempts (quiz_id, user_id, score, total, answers_json) VALUES (?, ?, ?, ?, ?)`,
		id, u.ID, score, len(detail.Questions), string(ansBytes),
	)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to record attempt")
		return
	}
	attemptID, _ := res.LastInsertId()

	security.WriteJSON(w, http.StatusCreated, map[string]any{
		"attempt_id": attemptID,
		"quiz_id":    id,
		"score":      score,
		"total":      len(detail.Questions),
		"review":     reviews,
	})
}

// ListAttempts handles GET /api/quizzes/{id}/attempts.
func (h *Handler) ListAttempts(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid quiz id")
		return
	}

	rows, err := h.DB.Query(
		`SELECT a.id, u.username, a.score, a.total, a.completed_at
		 FROM quiz_attempts a
		 JOIN users u ON u.id = a.user_id
		 WHERE a.quiz_id = ? AND (? = 'admin' OR a.user_id = ?)
		 ORDER BY a.completed_at DESC, a.id DESC
		 LIMIT 25`,
		id, u.Role, u.ID,
	)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to query attempts")
		return
	}
	defer rows.Close()

	type attemptItem struct {
		ID          int64  `json:"id"`
		Username    string `json:"username"`
		Score       int    `json:"score"`
		Total       int    `json:"total"`
		CompletedAt string `json:"completed_at"`
	}
	attempts := make([]attemptItem, 0)
	for rows.Next() {
		var a attemptItem
		if err := rows.Scan(&a.ID, &a.Username, &a.Score, &a.Total, &a.CompletedAt); err != nil {
			security.WriteJSONError(w, http.StatusInternalServerError, "scan error")
			return
		}
		attempts = append(attempts, a)
	}
	security.WriteJSON(w, http.StatusOK, map[string]any{"attempts": attempts})
}

// ListModels handles GET /api/quizzes/models, dynamically fetching live models with optional source/brand filters.
func (h *Handler) ListModels(w http.ResponseWriter, r *http.Request) {
	if _, ok := auth.CurrentUser(r.Context()); !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	force := strings.EqualFold(r.URL.Query().Get("refresh"), "true")
	brand := strings.TrimSpace(r.URL.Query().Get("brand"))
	source := strings.TrimSpace(r.URL.Query().Get("source"))
	if source == "" {
		source = strings.TrimSpace(r.URL.Query().Get("provider"))
	}

	cat := h.GLM.Registry.GetCatalog(r.Context(), force)
	filtered := make([]ModelInfo, 0, len(cat.Models))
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

// GenerateQuiz handles POST /api/quizzes/generate using the external GLM / dynamic model API.
func (h *Handler) GenerateQuiz(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	var req struct {
		Topic        string `json:"topic"`
		Difficulty   string `json:"difficulty"`
		NumQuestions int    `json:"num_questions"`
		IsPublic     bool   `json:"is_public"`
		Save         *bool  `json:"save"`
		Model        string `json:"model"`
		Source       string `json:"source"`
		Provider     string `json:"provider"`
		Brand        string `json:"brand"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	req.Topic = strings.TrimSpace(req.Topic)
	if len(req.Topic) < 2 || len(req.Topic) > 120 {
		security.WriteJSONError(w, http.StatusBadRequest, "topic must be 2-120 characters")
		return
	}
	if req.Difficulty == "" {
		req.Difficulty = "medium"
	}
	if req.Difficulty != "easy" && req.Difficulty != "medium" && req.Difficulty != "hard" {
		security.WriteJSONError(w, http.StatusBadRequest, "difficulty must be easy, medium, or hard")
		return
	}
	if req.NumQuestions <= 0 {
		req.NumQuestions = 5
	}
	if req.NumQuestions > 10 {
		security.WriteJSONError(w, http.StatusBadRequest, "num_questions must be 1-10")
		return
	}

	source := strings.TrimSpace(req.Source)
	if source == "" {
		source = strings.TrimSpace(req.Provider)
	}
	gen, err := h.GLM.GenerateQuizWithOptions(r.Context(), req.Topic, req.Difficulty, req.NumQuestions, req.Model, source, req.Brand)
	if err != nil {
		security.WriteJSONError(w, http.StatusBadGateway, "GLM generator error: "+err.Error())
		return
	}

	questions := make([]QuestionDTO, len(gen.Questions))
	for i, gq := range gen.Questions {
		c := gq.CorrectIndex
		questions[i] = QuestionDTO{
			Prompt:       gq.Prompt,
			Options:      gq.Options,
			CorrectIndex: &c,
			Explanation:  gq.Explanation,
			Position:     i,
		}
	}

	shouldSave := req.Save == nil || *req.Save
	if !shouldSave {
		security.WriteJSON(w, http.StatusOK, map[string]any{
			"generated_by": gen.GeneratedBy,
			"generated": map[string]any{
				"title":      gen.Title,
				"topic":      req.Topic,
				"difficulty": req.Difficulty,
				"source":     "glm_ai",
				"questions":  questions,
			},
		})
		return
	}

	id, err := h.insertQuiz(u.ID, gen.Title, req.Topic, req.Difficulty, "glm_ai", req.IsPublic, questions)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to save generated quiz")
		return
	}
	detail, err := h.loadQuizDetail(id, true)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to load generated quiz")
		return
	}
	security.WriteJSON(w, http.StatusCreated, map[string]any{
		"quiz":         detail,
		"generated_by": gen.GeneratedBy,
	})
}

func (h *Handler) insertQuiz(userID int64, title, topic, difficulty, source string, isPublic bool, questions []QuestionDTO) (int64, error) {
	tx, err := h.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	pubInt := 0
	if isPublic {
		pubInt = 1
	}
	res, err := tx.Exec(
		`INSERT INTO quizzes (user_id, title, topic, difficulty, source, is_public) VALUES (?, ?, ?, ?, ?, ?)`,
		userID, title, topic, difficulty, source, pubInt,
	)
	if err != nil {
		return 0, err
	}
	quizID, _ := res.LastInsertId()

	for idx, q := range questions {
		optBytes, _ := json.Marshal(q.Options)
		if _, err := tx.Exec(
			`INSERT INTO quiz_questions (quiz_id, prompt, options_json, correct_index, explanation, position) VALUES (?, ?, ?, ?, ?, ?)`,
			quizID, q.Prompt, string(optBytes), *q.CorrectIndex, q.Explanation, idx,
		); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return quizID, nil
}

func (h *Handler) loadQuizDetail(id int64, includeAnswers bool) (*QuizDetail, error) {
	var d QuizDetail
	var pubInt int
	err := h.DB.QueryRow(
		`SELECT q.id, q.user_id, u.username, q.title, q.topic, q.difficulty, q.source, q.is_public, q.created_at, q.updated_at
		 FROM quizzes q
		 JOIN users u ON u.id = q.user_id
		 WHERE q.id = ?`,
		id,
	).Scan(&d.ID, &d.UserID, &d.OwnerUsername, &d.Title, &d.Topic, &d.Difficulty, &d.Source, &pubInt, &d.CreatedAt, &d.UpdatedAt)
	if err != nil {
		return nil, err
	}
	d.IsPublic = pubInt == 1

	rows, err := h.DB.Query(
		`SELECT id, prompt, options_json, correct_index, explanation, position
		 FROM quiz_questions
		 WHERE quiz_id = ?
		 ORDER BY position ASC, id ASC`,
		id,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	d.Questions = make([]QuestionDTO, 0)
	for rows.Next() {
		var q QuestionDTO
		var optJSON string
		var corr int
		if err := rows.Scan(&q.ID, &q.Prompt, &optJSON, &corr, &q.Explanation, &q.Position); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(optJSON), &q.Options)
		if includeAnswers {
			c := corr
			q.CorrectIndex = &c
		} else {
			q.Explanation = ""
		}
		d.Questions = append(d.Questions, q)
	}
	d.QuestionCount = len(d.Questions)
	return &d, nil
}

func validateQuizWrite(req *quizWriteRequest) string {
	req.Title = strings.TrimSpace(req.Title)
	req.Topic = strings.TrimSpace(req.Topic)
	if len(req.Title) < 2 || len(req.Title) > 120 {
		return "title must be 2-120 characters"
	}
	if len(req.Topic) < 2 || len(req.Topic) > 120 {
		return "topic must be 2-120 characters"
	}
	if req.Difficulty == "" {
		req.Difficulty = "medium"
	}
	if req.Difficulty != "easy" && req.Difficulty != "medium" && req.Difficulty != "hard" {
		return "difficulty must be easy, medium, or hard"
	}
	if len(req.Questions) == 0 || len(req.Questions) > 25 {
		return "questions must contain 1-25 items"
	}
	for i := range req.Questions {
		q := &req.Questions[i]
		q.Prompt = strings.TrimSpace(q.Prompt)
		q.Explanation = strings.TrimSpace(q.Explanation)
		if q.Prompt == "" || len(q.Prompt) > 500 {
			return "each question prompt must be 1-500 characters"
		}
		if len(q.Options) != 4 {
			return "each question must have exactly 4 options"
		}
		for j := range q.Options {
			q.Options[j] = strings.TrimSpace(q.Options[j])
			if q.Options[j] == "" || len(q.Options[j]) > 250 {
				return "each option must be 1-250 characters"
			}
		}
		if q.CorrectIndex == nil || *q.CorrectIndex < 0 || *q.CorrectIndex > 3 {
			return "each question must specify correct_index between 0 and 3"
		}
	}
	return ""
}
