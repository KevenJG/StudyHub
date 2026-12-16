package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

type Quiz struct {
	ID            int64          `json:"id"`
	UserID        int64          `json:"user_id"`
	OwnerUsername string         `json:"owner_username"`
	Title         string         `json:"title"`
	Difficulty    string         `json:"difficulty"`
	QuestionCount int            `json:"question_count"`
	Questions     []QuizQuestion `json:"questions,omitempty"`
}

type QuizQuestion struct {
	ID           int64    `json:"id,omitempty"`
	Prompt       string   `json:"prompt"`
	Options      []string `json:"options"`
	CorrectIndex *int     `json:"correct_index,omitempty"`
	Explanation  string   `json:"explanation,omitempty"`
}

func quizzesPageHandler(w http.ResponseWriter, r *http.Request, s Session) {
	_ = tpl.ExecuteTemplate(w, "quizzes.html", map[string]any{
		"User":   s,
		"Active": "quizzes",
	})
}

func apiListQuizzes(w http.ResponseWriter, r *http.Request, s Session) {
	rows, err := db.Query(`
		SELECT q.id, q.user_id, u.username, q.title, q.difficulty, COUNT(qq.id)
		FROM quizzes q
		JOIN users u ON u.id = q.user_id
		LEFT JOIN quiz_questions qq ON qq.quiz_id = q.id
		GROUP BY q.id
		ORDER BY q.updated_at DESC, q.id DESC`,
	)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to load quizzes")
		return
	}
	defer rows.Close()

	list := []Quiz{}
	for rows.Next() {
		var q Quiz
		if err := rows.Scan(&q.ID, &q.UserID, &q.OwnerUsername, &q.Title, &q.Difficulty, &q.QuestionCount); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to read quizzes")
			return
		}
		list = append(list, q)
	}
	writeJSON(w, http.StatusOK, map[string]any{"quizzes": list})
}

func apiGetQuiz(w http.ResponseWriter, r *http.Request, s Session) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid quiz id")
		return
	}
	q, err := loadQuiz(id)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSONError(w, http.StatusNotFound, "quiz not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to load quiz")
		return
	}
	isOwner := s.IsAdmin() || q.UserID == s.UserID
	if !isOwner {
		for i := range q.Questions {
			q.Questions[i].CorrectIndex = nil
			q.Questions[i].Explanation = ""
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"quiz": q})
}

func apiUpdateQuiz(w http.ResponseWriter, r *http.Request, s Session) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid quiz id")
		return
	}
	var ownerID int64
	if err := db.QueryRow(`SELECT user_id FROM quizzes WHERE id = ?`, id).Scan(&ownerID); err != nil {
		writeJSONError(w, http.StatusNotFound, "quiz not found")
		return
	}
	if !s.IsAdmin() && ownerID != s.UserID {
		writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	var req struct {
		Title      string `json:"title"`
		Difficulty string `json:"difficulty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	if len(req.Title) < 2 || len(req.Title) > 120 {
		writeJSONError(w, http.StatusBadRequest, "title must be 2-120 characters")
		return
	}
	if req.Difficulty != "easy" && req.Difficulty != "hard" {
		req.Difficulty = "medium"
	}

	if _, err := db.Exec(
		`UPDATE quizzes SET title = ?, difficulty = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		req.Title, req.Difficulty, id,
	); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to update quiz")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "quiz updated"})
}

func apiDeleteQuiz(w http.ResponseWriter, r *http.Request, s Session) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid quiz id")
		return
	}
	var ownerID int64
	err = db.QueryRow(`SELECT user_id FROM quizzes WHERE id = ?`, id).Scan(&ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSONError(w, http.StatusNotFound, "quiz not found")
		return
	}
	if !s.IsAdmin() && ownerID != s.UserID {
		writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	_, _ = db.Exec(`DELETE FROM quizzes WHERE id = ?`, id)
	writeJSON(w, http.StatusOK, map[string]any{"deleted_id": id})
}

func apiSubmitAttempt(w http.ResponseWriter, r *http.Request, s Session) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid quiz id")
		return
	}
	q, err := loadQuiz(id)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "quiz not found")
		return
	}

	var req struct {
		Answers []int `json:"answers"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Answers) != len(q.Questions) {
		writeJSONError(w, http.StatusBadRequest, "please answer every question")
		return
	}

	type reviewItem struct {
		IsCorrect    bool   `json:"is_correct"`
		CorrectIndex int    `json:"correct_index"`
		Explanation  string `json:"explanation"`
	}
	score := 0
	review := make([]reviewItem, len(q.Questions))
	for i, qq := range q.Questions {
		corr := 0
		if qq.CorrectIndex != nil {
			corr = *qq.CorrectIndex
		}
		ok := req.Answers[i] == corr
		if ok {
			score++
		}
		review[i] = reviewItem{IsCorrect: ok, CorrectIndex: corr, Explanation: qq.Explanation}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"score":  score,
		"total":  len(q.Questions),
		"review": review,
	})
}

func apiGenerateQuiz(w http.ResponseWriter, r *http.Request, s Session) {
	var req struct {
		Topic        string `json:"topic"`
		Difficulty   string `json:"difficulty"`
		NumQuestions int    `json:"num_questions"`
		Source       string `json:"source"`
		Model        string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	req.Topic = strings.TrimSpace(req.Topic)
	if len(req.Topic) < 2 || len(req.Topic) > 120 {
		writeJSONError(w, http.StatusBadRequest, "topic must be 2-120 characters")
		return
	}
	if req.Difficulty != "easy" && req.Difficulty != "hard" {
		req.Difficulty = "medium"
	}
	if req.NumQuestions < 1 || req.NumQuestions > 10 {
		req.NumQuestions = 5
	}

	sysPrompt := `Return ONLY valid JSON with no markdown fences:
{"title":"Quiz title","questions":[{"prompt":"Question","options":["A","B","C","D"],"correct_index":0,"explanation":"Why"}]}`
	userPrompt := fmt.Sprintf("Generate %d %s multiple-choice questions (4 options each) about: %s", req.NumQuestions, req.Difficulty, req.Topic)

	by, raw, err := callAIJSON(r.Context(), sysPrompt, userPrompt, req.Source, req.Model)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	var gen struct {
		Title     string         `json:"title"`
		Questions []QuizQuestion `json:"questions"`
	}
	if err := json.Unmarshal(raw, &gen); err != nil || len(gen.Questions) == 0 {
		writeJSONError(w, http.StatusBadGateway, "AI returned invalid quiz format")
		return
	}
	title := strings.TrimSpace(gen.Title)
	if title == "" {
		title = req.Topic + " Quiz"
	}

	id, err := saveQuiz(s.UserID, title, req.Difficulty, gen.Questions)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "AI returned unusable questions: "+err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "title": title, "generated_by": by})
}

func saveQuiz(userID int64, title, difficulty string, questions []QuizQuestion) (int64, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(
		`INSERT INTO quizzes (user_id, title, topic, difficulty) VALUES (?, ?, '', ?)`,
		userID, title, difficulty,
	)
	if err != nil {
		return 0, err
	}
	quizID, _ := res.LastInsertId()

	for i, q := range questions {
		if strings.TrimSpace(q.Prompt) == "" || len(q.Options) != 4 || q.CorrectIndex == nil || *q.CorrectIndex < 0 || *q.CorrectIndex > 3 {
			return 0, fmt.Errorf("question %d must have a prompt, 4 options, and correct_index 0-3", i+1)
		}
		optJSON, _ := json.Marshal(q.Options)
		if _, err := tx.Exec(
			`INSERT INTO quiz_questions (quiz_id, prompt, options_json, correct_index, explanation, position) VALUES (?, ?, ?, ?, ?, ?)`,
			quizID, strings.TrimSpace(q.Prompt), string(optJSON), *q.CorrectIndex, strings.TrimSpace(q.Explanation), i,
		); err != nil {
			return 0, err
		}
	}
	return quizID, tx.Commit()
}

func loadQuiz(id int64) (*Quiz, error) {
	var q Quiz
	err := db.QueryRow(`SELECT id, user_id, title, difficulty FROM quizzes WHERE id = ?`, id).
		Scan(&q.ID, &q.UserID, &q.Title, &q.Difficulty)
	if err != nil {
		return nil, err
	}

	rows, err := db.Query(`SELECT id, prompt, options_json, correct_index, explanation FROM quiz_questions WHERE quiz_id = ? ORDER BY position, id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var qq QuizQuestion
		var optJSON string
		var corr int
		if err := rows.Scan(&qq.ID, &qq.Prompt, &optJSON, &corr, &qq.Explanation); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(optJSON), &qq.Options)
		c := corr
		qq.CorrectIndex = &c
		q.Questions = append(q.Questions, qq)
	}
	q.QuestionCount = len(q.Questions)
	return &q, nil
}
