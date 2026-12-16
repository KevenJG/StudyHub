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

type Flashcard struct {
	ID    int64  `json:"id,omitempty"`
	Front string `json:"front"`
	Back  string `json:"back"`
}

type FlashcardDeck struct {
	ID          int64       `json:"id"`
	UserID      int64       `json:"user_id"`
	Title       string      `json:"title"`
	Description string      `json:"description"`
	CreatedAt   string      `json:"created_at"`
	CardCount   int         `json:"card_count"`
	Cards       []Flashcard `json:"cards,omitempty"`
}

func flashcardsPageHandler(w http.ResponseWriter, r *http.Request, s Session) {
	_ = tpl.ExecuteTemplate(w, "flashcards.html", map[string]any{
		"User":   s,
		"Active": "flashcards",
	})
}

func apiListFlashcards(w http.ResponseWriter, r *http.Request, s Session) {
	rows, err := db.Query(`
		SELECT d.id, d.user_id, d.title, d.description, d.created_at, COUNT(c.id)
		FROM flashcard_decks d
		LEFT JOIN flashcards c ON c.deck_id = d.id
		WHERE d.user_id = ?
		GROUP BY d.id
		ORDER BY d.created_at DESC, d.id DESC`,
		s.UserID,
	)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to load decks")
		return
	}
	defer rows.Close()

	decks := []FlashcardDeck{}
	for rows.Next() {
		var d FlashcardDeck
		if err := rows.Scan(&d.ID, &d.UserID, &d.Title, &d.Description, &d.CreatedAt, &d.CardCount); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to read decks")
			return
		}
		decks = append(decks, d)
	}
	writeJSON(w, http.StatusOK, map[string]any{"decks": decks})
}

func apiCreateFlashcard(w http.ResponseWriter, r *http.Request, s Session) {
	var req struct {
		Title       string      `json:"title"`
		Description string      `json:"description"`
		Cards       []Flashcard `json:"cards"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	if req.Title == "" || len(req.Title) > 120 || len(req.Cards) > 100 {
		writeJSONError(w, http.StatusBadRequest, "title (max 120 chars) required; max 100 cards")
		return
	}
	id, err := saveFlashcardDeck(s.UserID, req.Title, strings.TrimSpace(req.Description), req.Cards)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "title": req.Title})
}

func apiGetFlashcard(w http.ResponseWriter, r *http.Request, s Session) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid deck id")
		return
	}
	var d FlashcardDeck
	err = db.QueryRow(
		`SELECT id, user_id, title, description, created_at FROM flashcard_decks WHERE id = ? AND user_id = ?`,
		id, s.UserID,
	).Scan(&d.ID, &d.UserID, &d.Title, &d.Description, &d.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSONError(w, http.StatusNotFound, "deck not found")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "database error")
		return
	}

	rows, err := db.Query(`SELECT id, front, back FROM flashcards WHERE deck_id = ? ORDER BY id ASC`, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to load cards")
		return
	}
	defer rows.Close()

	d.Cards = []Flashcard{}
	for rows.Next() {
		var c Flashcard
		if err := rows.Scan(&c.ID, &c.Front, &c.Back); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to read cards")
			return
		}
		d.Cards = append(d.Cards, c)
	}
	d.CardCount = len(d.Cards)
	writeJSON(w, http.StatusOK, map[string]any{"deck": d})
}

func apiUpdateFlashcard(w http.ResponseWriter, r *http.Request, s Session) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid deck id")
		return
	}
	var req struct {
		Title       string      `json:"title"`
		Description string      `json:"description"`
		Cards       []Flashcard `json:"cards"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	if req.Title == "" || len(req.Title) > 120 || len(req.Cards) > 100 {
		writeJSONError(w, http.StatusBadRequest, "invalid title or too many cards")
		return
	}

	tx, err := db.Begin()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "database error")
		return
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(
		`UPDATE flashcard_decks SET title = ?, description = ? WHERE id = ? AND user_id = ?`,
		req.Title, strings.TrimSpace(req.Description), id, s.UserID,
	)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to update deck")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeJSONError(w, http.StatusNotFound, "deck not found")
		return
	}

	_, _ = tx.Exec(`DELETE FROM flashcards WHERE deck_id = ?`, id)
	for _, c := range req.Cards {
		f, b := strings.TrimSpace(c.Front), strings.TrimSpace(c.Back)
		if f == "" || b == "" {
			writeJSONError(w, http.StatusBadRequest, "card front and back are required")
			return
		}
		if _, err := tx.Exec(`INSERT INTO flashcards (deck_id, front, back) VALUES (?, ?, ?)`, id, f, b); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to save cards")
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save changes")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "deck updated"})
}

func apiDeleteFlashcard(w http.ResponseWriter, r *http.Request, s Session) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid deck id")
		return
	}
	res, err := db.Exec(`DELETE FROM flashcard_decks WHERE id = ? AND user_id = ?`, id, s.UserID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to delete deck")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeJSONError(w, http.StatusNotFound, "deck not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "deck deleted"})
}

func apiGenerateFlashcards(w http.ResponseWriter, r *http.Request, s Session) {
	var req struct {
		Topic      string `json:"topic"`
		Material   string `json:"material"`
		Count      int    `json:"count"`
		Difficulty string `json:"difficulty"`
		Source     string `json:"source"`
		Model      string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	input := strings.TrimSpace(req.Topic)
	if m := strings.TrimSpace(req.Material); m != "" {
		input += "\n\nStudy material:\n" + m
	}
	if len(input) < 3 || len(input) > 12000 {
		writeJSONError(w, http.StatusBadRequest, "enter a topic or study material (3-12000 chars)")
		return
	}
	if req.Count < 5 || req.Count > 30 {
		req.Count = 10
	}
	if req.Difficulty != "easy" && req.Difficulty != "hard" {
		req.Difficulty = "medium"
	}

	sysPrompt := `Return ONLY valid JSON with no markdown fences:
{"title":"Deck title","cards":[{"front":"Question or term","back":"Clear concise answer"}]}`
	userPrompt := fmt.Sprintf("Generate %d %s study flashcards for:\n%s", req.Count, req.Difficulty, input)

	by, raw, err := callAIJSON(r.Context(), sysPrompt, userPrompt, req.Source, req.Model)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	var gen struct {
		Title string      `json:"title"`
		Cards []Flashcard `json:"cards"`
	}
	if err := json.Unmarshal(raw, &gen); err != nil || len(gen.Cards) == 0 {
		writeJSONError(w, http.StatusBadGateway, "AI returned invalid flashcard format")
		return
	}
	title := strings.TrimSpace(gen.Title)
	if title == "" {
		title = "Flashcards: " + strings.TrimSpace(req.Topic)
	}

	id, err := saveFlashcardDeck(s.UserID, title, "AI generated study cards", gen.Cards)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "title": title, "cards": gen.Cards, "generated_by": by})
}

func saveFlashcardDeck(userID int64, title, desc string, cards []Flashcard) (int64, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(`INSERT INTO flashcard_decks (user_id, title, description) VALUES (?, ?, ?)`, userID, title, desc)
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	for _, c := range cards {
		f, b := strings.TrimSpace(c.Front), strings.TrimSpace(c.Back)
		if f == "" || b == "" {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO flashcards (deck_id, front, back) VALUES (?, ?, ?)`, id, f, b); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}
