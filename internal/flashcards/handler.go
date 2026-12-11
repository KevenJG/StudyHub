package flashcards

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"studyhub/internal/auth"
	"studyhub/internal/quiz"
	"studyhub/internal/security"
)

type Handler struct {
	DB  *sql.DB
	GLM *quiz.GLMClient
}
type Card struct {
	ID        int64  `json:"id"`
	DeckID    int64  `json:"deck_id"`
	Front     string `json:"front"`
	Back      string `json:"back"`
	CreatedAt string `json:"created_at"`
}
type Deck struct {
	ID          int64  `json:"id"`
	UserID      int64  `json:"user_id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	CreatedAt   string `json:"created_at"`
	Cards       []Card `json:"cards,omitempty"`
	CardCount   int    `json:"card_count,omitempty"`
}

func user(r *http.Request) (*auth.User, bool) { return auth.CurrentUser(r.Context()) }
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	u, ok := user(r)
	if !ok {
		security.WriteJSONError(w, 401, "unauthorized")
		return
	}
	rows, e := h.DB.Query(`SELECT d.id,d.user_id,d.title,d.description,d.created_at,COUNT(c.id) FROM flashcard_decks d LEFT JOIN flashcards c ON c.deck_id=d.id WHERE d.user_id=? GROUP BY d.id ORDER BY d.created_at DESC`, u.ID)
	if e != nil {
		security.WriteJSONError(w, 500, "failed to load decks")
		return
	}
	defer rows.Close()
	out := []Deck{}
	for rows.Next() {
		var d Deck
		if e = rows.Scan(&d.ID, &d.UserID, &d.Title, &d.Description, &d.CreatedAt, &d.CardCount); e != nil {
			security.WriteJSONError(w, 500, "failed to read decks")
			return
		}
		out = append(out, d)
	}
	security.WriteJSON(w, 200, map[string]any{"decks": out})
}
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	u, ok := user(r)
	if !ok {
		security.WriteJSONError(w, 401, "unauthorized")
		return
	}
	var q struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		Cards       []struct {
			Front string `json:"front"`
			Back  string `json:"back"`
		} `json:"cards"`
	}
	if json.NewDecoder(r.Body).Decode(&q) != nil {
		security.WriteJSONError(w, 400, "invalid JSON")
		return
	}
	q.Title = strings.TrimSpace(q.Title)
	if q.Title == "" || len(q.Title) > 120 || len(q.Cards) > 100 {
		security.WriteJSONError(w, 400, "title is required (max 120 characters); maximum 100 cards")
		return
	}
	tx, e := h.DB.Begin()
	if e != nil {
		security.WriteJSONError(w, 500, "database error")
		return
	}
	defer tx.Rollback()
	res, e := tx.Exec(`INSERT INTO flashcard_decks(user_id,title,description) VALUES(?,?,?)`, u.ID, q.Title, strings.TrimSpace(q.Description))
	if e != nil {
		security.WriteJSONError(w, 500, "could not create deck")
		return
	}
	id, _ := res.LastInsertId()
	for _, c := range q.Cards {
		f, b := strings.TrimSpace(c.Front), strings.TrimSpace(c.Back)
		if f == "" || b == "" || len(f) > 2000 || len(b) > 2000 {
			security.WriteJSONError(w, 400, "each card needs a front and back (max 2000 characters)")
			return
		}
		if _, e = tx.Exec(`INSERT INTO flashcards(deck_id,front,back) VALUES(?,?,?)`, id, f, b); e != nil {
			security.WriteJSONError(w, 500, "could not save cards")
			return
		}
	}
	if e = tx.Commit(); e != nil {
		security.WriteJSONError(w, 500, "could not save deck")
		return
	}
	security.WriteJSON(w, 201, map[string]any{"id": id, "message": "deck created"})
}
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	u, ok := user(r)
	if !ok {
		security.WriteJSONError(w, 401, "unauthorized")
		return
	}
	id, e := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if e != nil || id < 1 {
		security.WriteJSONError(w, 400, "invalid deck id")
		return
	}
	var d Deck
	e = h.DB.QueryRow(`SELECT id,user_id,title,description,created_at FROM flashcard_decks WHERE id=? AND user_id=?`, id, u.ID).Scan(&d.ID, &d.UserID, &d.Title, &d.Description, &d.CreatedAt)
	if e == sql.ErrNoRows {
		security.WriteJSONError(w, 404, "deck not found")
		return
	}
	if e != nil {
		security.WriteJSONError(w, 500, "database error")
		return
	}
	rows, e := h.DB.Query(`SELECT id,deck_id,front,back,created_at FROM flashcards WHERE deck_id=? ORDER BY id`, id)
	if e != nil {
		security.WriteJSONError(w, 500, "could not load cards")
		return
	}
	defer rows.Close()
	d.Cards = []Card{}
	for rows.Next() {
		var c Card
		if rows.Scan(&c.ID, &c.DeckID, &c.Front, &c.Back, &c.CreatedAt) == nil {
			d.Cards = append(d.Cards, c)
		}
	}
	security.WriteJSON(w, 200, map[string]any{"deck": d})
}
func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	u, ok := user(r)
	if !ok {
		security.WriteJSONError(w, 401, "unauthorized")
		return
	}
	id, e := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if e != nil || id < 1 {
		security.WriteJSONError(w, 400, "invalid deck id")
		return
	}
	var q struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		Cards       []Card `json:"cards"`
	}
	if json.NewDecoder(r.Body).Decode(&q) != nil {
		security.WriteJSONError(w, 400, "invalid JSON")
		return
	}
	if strings.TrimSpace(q.Title) == "" || len(q.Title) > 120 || len(q.Cards) > 100 {
		security.WriteJSONError(w, 400, "invalid title or too many cards")
		return
	}
	tx, e := h.DB.Begin()
	if e != nil {
		security.WriteJSONError(w, 500, "database error")
		return
	}
	defer tx.Rollback()
	res, e := tx.Exec(`UPDATE flashcard_decks SET title=?,description=? WHERE id=? AND user_id=?`, strings.TrimSpace(q.Title), strings.TrimSpace(q.Description), id, u.ID)
	if e != nil {
		security.WriteJSONError(w, 500, "could not update deck")
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		security.WriteJSONError(w, 404, "deck not found")
		return
	}
	if _, e = tx.Exec(`DELETE FROM flashcards WHERE deck_id=?`, id); e != nil {
		security.WriteJSONError(w, 500, "could not update cards")
		return
	}
	for _, c := range q.Cards {
		f, b := strings.TrimSpace(c.Front), strings.TrimSpace(c.Back)
		if f == "" || b == "" {
			security.WriteJSONError(w, 400, "card front and back are required")
			return
		}
		if _, e = tx.Exec(`INSERT INTO flashcards(deck_id,front,back) VALUES(?,?,?)`, id, f, b); e != nil {
			security.WriteJSONError(w, 500, "could not save cards")
			return
		}
	}
	if tx.Commit() != nil {
		security.WriteJSONError(w, 500, "could not save changes")
		return
	}
	security.WriteJSON(w, 200, map[string]string{"message": "deck updated"})
}
func (h *Handler) Delete(w http.ResponseWriter, r *http.Request) {
	u, ok := user(r)
	if !ok {
		security.WriteJSONError(w, 401, "unauthorized")
		return
	}
	id, e := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if e != nil || id < 1 {
		security.WriteJSONError(w, 400, "invalid deck id")
		return
	}
	res, e := h.DB.Exec(`DELETE FROM flashcard_decks WHERE id=? AND user_id=?`, id, u.ID)
	if e != nil {
		security.WriteJSONError(w, 500, "could not delete deck")
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		security.WriteJSONError(w, 404, "deck not found")
		return
	}
	security.WriteJSON(w, 200, map[string]string{"message": "deck deleted"})
}
func (h *Handler) Generate(w http.ResponseWriter, r *http.Request) {
	u, ok := user(r)
	if !ok {
		security.WriteJSONError(w, 401, "unauthorized")
		return
	}
	var q struct {
		Topic      string `json:"topic"`
		Material   string `json:"material"`
		Count      int    `json:"count"`
		Difficulty string `json:"difficulty"`
	}
	if json.NewDecoder(r.Body).Decode(&q) != nil {
		security.WriteJSONError(w, 400, "invalid JSON")
		return
	}
	source := strings.TrimSpace(q.Topic)
	if strings.TrimSpace(q.Material) != "" {
		source += "\nStudy material: " + strings.TrimSpace(q.Material)
	}
	if len(source) < 3 || len(source) > 12000 {
		security.WriteJSONError(w, 400, "enter a topic or study material (maximum 12000 characters)")
		return
	}
	if q.Count < 5 {
		q.Count = 10
	}
	if q.Count > 30 {
		q.Count = 30
	}
	if q.Difficulty != "easy" && q.Difficulty != "hard" {
		q.Difficulty = "medium"
	}
	gen, e := h.GLM.GenerateQuizWithOptions(r.Context(), source, q.Difficulty, q.Count, "auto", "", "")
	if e != nil {
		security.WriteJSONError(w, 502, "AI generation failed: "+e.Error())
		return
	}
	cards := make([]struct {
		Front string `json:"front"`
		Back  string `json:"back"`
	}, 0, len(gen.Questions))
	for _, item := range gen.Questions {
		if item.CorrectIndex >= 0 && item.CorrectIndex < len(item.Options) {
			cards = append(cards, struct {
				Front string `json:"front"`
				Back  string `json:"back"`
			}{item.Prompt, item.Options[item.CorrectIndex]})
		}
	}
	if len(cards) == 0 {
		security.WriteJSONError(w, 502, "AI returned no usable flashcards")
		return
	}
	title := strings.TrimSpace(gen.Title)
	if title == "" {
		title = "Flashcards: " + strings.TrimSpace(q.Topic)
	}
	tx, e := h.DB.Begin()
	if e != nil {
		security.WriteJSONError(w, 500, "database error")
		return
	}
	defer tx.Rollback()
	res, e := tx.Exec(`INSERT INTO flashcard_decks(user_id,title,description) VALUES(?,?,?)`, u.ID, title, "AI generated study cards")
	if e != nil {
		security.WriteJSONError(w, 500, "could not save generated deck")
		return
	}
	id, _ := res.LastInsertId()
	for _, c := range cards {
		if _, e = tx.Exec(`INSERT INTO flashcards(deck_id,front,back) VALUES(?,?,?)`, id, c.Front, c.Back); e != nil {
			security.WriteJSONError(w, 500, "could not save generated cards")
			return
		}
	}
	if tx.Commit() != nil {
		security.WriteJSONError(w, 500, "could not save generated deck")
		return
	}
	security.WriteJSON(w, 201, map[string]any{"id": id, "title": title, "cards": cards, "generated_by": gen.GeneratedBy})
}
