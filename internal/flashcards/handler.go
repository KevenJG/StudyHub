package flashcards

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"studyhub/internal/ai"
	"studyhub/internal/auth"
	"studyhub/internal/security"
)

// Handler serves Flashcards CRUD and AI flashcard deck generation.
type Handler struct {
	DB *sql.DB
	AI *ai.Client
}

type Card struct {
	ID        int64  `json:"id,omitempty"`
	DeckID    int64  `json:"deck_id,omitempty"`
	Front     string `json:"front"`
	Back      string `json:"back"`
	CreatedAt string `json:"created_at,omitempty"`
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

type generatedDeck struct {
	Title string `json:"title"`
	Cards []struct {
		Front string `json:"front"`
		Back  string `json:"back"`
	} `json:"cards"`
}

// List handles GET /api/flashcards.
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	rows, err := h.DB.Query(
		`SELECT d.id, d.user_id, d.title, d.description, d.created_at, COUNT(c.id)
		 FROM flashcard_decks d
		 LEFT JOIN flashcards c ON c.deck_id = d.id
		 WHERE d.user_id = ?
		 GROUP BY d.id
		 ORDER BY d.created_at DESC, d.id DESC`,
		u.ID,
	)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to load decks")
		return
	}
	defer rows.Close()

	out := make([]Deck, 0)
	for rows.Next() {
		var d Deck
		if err := rows.Scan(&d.ID, &d.UserID, &d.Title, &d.Description, &d.CreatedAt, &d.CardCount); err != nil {
			security.WriteJSONError(w, http.StatusInternalServerError, "failed to read decks")
			return
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "failed to read decks")
		return
	}
	security.WriteJSON(w, http.StatusOK, map[string]any{"decks": out})
}

// Create handles POST /api/flashcards.
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var req struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		Cards       []Card `json:"cards"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	title, desc, cards, errMsg := validateDeckInput(req.Title, req.Description, req.Cards)
	if errMsg != "" {
		security.WriteJSONError(w, http.StatusBadRequest, errMsg)
		return
	}

	tx, err := h.DB.Begin()
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "database error")
		return
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(
		`INSERT INTO flashcard_decks (user_id, title, description) VALUES (?, ?, ?)`,
		u.ID, title, desc,
	)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "could not create deck")
		return
	}
	id, _ := res.LastInsertId()
	for _, c := range cards {
		if _, err := tx.Exec(
			`INSERT INTO flashcards (deck_id, front, back) VALUES (?, ?, ?)`,
			id, c.Front, c.Back,
		); err != nil {
			security.WriteJSONError(w, http.StatusInternalServerError, "could not save cards")
			return
		}
	}
	if err := tx.Commit(); err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "could not save deck")
		return
	}
	security.WriteJSON(w, http.StatusCreated, map[string]any{"id": id, "message": "deck created"})
}

// Get handles GET /api/flashcards/{id}.
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid deck id")
		return
	}

	var d Deck
	err = h.DB.QueryRow(
		`SELECT id, user_id, title, description, created_at
		 FROM flashcard_decks
		 WHERE id = ? AND user_id = ?`,
		id, u.ID,
	).Scan(&d.ID, &d.UserID, &d.Title, &d.Description, &d.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		security.WriteJSONError(w, http.StatusNotFound, "deck not found")
		return
	}
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "database error")
		return
	}

	rows, err := h.DB.Query(
		`SELECT id, deck_id, front, back, created_at
		 FROM flashcards
		 WHERE deck_id = ?
		 ORDER BY id ASC`,
		id,
	)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "could not load cards")
		return
	}
	defer rows.Close()

	d.Cards = make([]Card, 0)
	for rows.Next() {
		var c Card
		if err := rows.Scan(&c.ID, &c.DeckID, &c.Front, &c.Back, &c.CreatedAt); err != nil {
			security.WriteJSONError(w, http.StatusInternalServerError, "could not read cards")
			return
		}
		d.Cards = append(d.Cards, c)
	}
	if err := rows.Err(); err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "could not read cards")
		return
	}
	d.CardCount = len(d.Cards)
	security.WriteJSON(w, http.StatusOK, map[string]any{"deck": d})
}

// Update handles PUT /api/flashcards/{id}.
func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid deck id")
		return
	}

	var req struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		Cards       []Card `json:"cards"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	title, desc, cards, errMsg := validateDeckInput(req.Title, req.Description, req.Cards)
	if errMsg != "" {
		security.WriteJSONError(w, http.StatusBadRequest, errMsg)
		return
	}

	tx, err := h.DB.Begin()
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "database error")
		return
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(
		`UPDATE flashcard_decks SET title = ?, description = ? WHERE id = ? AND user_id = ?`,
		title, desc, id, u.ID,
	)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "could not update deck")
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		security.WriteJSONError(w, http.StatusNotFound, "deck not found")
		return
	}
	if _, err := tx.Exec(`DELETE FROM flashcards WHERE deck_id = ?`, id); err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "could not update cards")
		return
	}
	for _, c := range cards {
		if _, err := tx.Exec(
			`INSERT INTO flashcards (deck_id, front, back) VALUES (?, ?, ?)`,
			id, c.Front, c.Back,
		); err != nil {
			security.WriteJSONError(w, http.StatusInternalServerError, "could not save cards")
			return
		}
	}
	if err := tx.Commit(); err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "could not save changes")
		return
	}
	security.WriteJSON(w, http.StatusOK, map[string]string{"message": "deck updated"})
}

// Delete handles DELETE /api/flashcards/{id}.
func (h *Handler) Delete(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid deck id")
		return
	}
	res, err := h.DB.Exec(`DELETE FROM flashcard_decks WHERE id = ? AND user_id = ?`, id, u.ID)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "could not delete deck")
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		security.WriteJSONError(w, http.StatusNotFound, "deck not found")
		return
	}
	security.WriteJSON(w, http.StatusOK, map[string]string{"message": "deck deleted"})
}

// Generate handles POST /api/flashcards/generate using the shared AI client.
func (h *Handler) Generate(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.CurrentUser(r.Context())
	if !ok {
		security.WriteJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if h.AI == nil {
		security.WriteJSONError(w, http.StatusServiceUnavailable, "AI client is not configured")
		return
	}

	var req struct {
		Topic      string `json:"topic"`
		Material   string `json:"material"`
		Count      int    `json:"count"`
		Difficulty string `json:"difficulty"`
		Model      string `json:"model"`
		Source     string `json:"source"`
		Provider   string `json:"provider"`
		Brand      string `json:"brand"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		security.WriteJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	topic := strings.TrimSpace(req.Topic)
	material := strings.TrimSpace(req.Material)
	promptInput := topic
	if material != "" {
		if promptInput != "" {
			promptInput += "\n\nStudy material:\n" + material
		} else {
			promptInput = "Study material:\n" + material
		}
	}
	if len(promptInput) < 3 || len(promptInput) > 12000 {
		security.WriteJSONError(w, http.StatusBadRequest, "enter a topic or study material (3-12000 characters)")
		return
	}

	if req.Count < 5 {
		req.Count = 10
	}
	if req.Count > 30 {
		req.Count = 30
	}
	if req.Difficulty != "easy" && req.Difficulty != "hard" {
		req.Difficulty = "medium"
	}

	modelID := strings.TrimSpace(req.Model)
	if modelID == "" {
		modelID = "auto"
	}
	source := strings.TrimSpace(req.Source)
	if source == "" {
		source = strings.TrimSpace(req.Provider)
	}

	systemPrompt := `You are a study flashcard generator API. Return ONLY valid JSON with no markdown fences or extra commentary.
Schema:
{
  "title": "Concise deck title",
  "cards": [
    {
      "front": "Clear, concise question, term, or prompt",
      "back": "Accurate, concise answer or explanation"
    }
  ]
}
Rules:
- Each card must have non-empty "front" and "back" strings.
- Do not write multiple-choice phrasing like "Which of the following".`

	userPrompt := fmt.Sprintf(
		`Generate %d %s-difficulty study flashcards for:
%s

Return ONLY a valid JSON object matching {"title":"Concise deck title","cards":[{"front":"Question or concept","back":"Clear answer"}]}.`,
		req.Count, req.Difficulty, promptInput,
	)

	fallbackTitle := "Study Flashcards"
	if topic != "" {
		fallbackTitle = "Flashcards: " + topic
	}

	winner, raw, err := h.AI.CompleteJSONWithOptions(
		r.Context(), systemPrompt, userPrompt, 0.4,
		modelID, source, strings.TrimSpace(req.Brand),
		func(b []byte) error {
			var candidate generatedDeck
			if err := json.Unmarshal(b, &candidate); err != nil {
				return err
			}
			_, err := normalizeGeneratedDeck(&candidate, fallbackTitle)
			return err
		},
	)
	if err != nil {
		security.WriteJSONError(w, http.StatusBadGateway, "AI generation failed: "+err.Error())
		return
	}

	var gen generatedDeck
	if err := json.Unmarshal(raw, &gen); err != nil {
		security.WriteJSONError(w, http.StatusBadGateway, "AI returned invalid flashcard JSON")
		return
	}
	cards, err := normalizeGeneratedDeck(&gen, fallbackTitle)
	if err != nil {
		security.WriteJSONError(w, http.StatusBadGateway, "AI returned no usable flashcards")
		return
	}

	tx, err := h.DB.Begin()
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "database error")
		return
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(
		`INSERT INTO flashcard_decks (user_id, title, description) VALUES (?, ?, ?)`,
		u.ID, gen.Title, "AI generated study cards",
	)
	if err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "could not save generated deck")
		return
	}
	id, _ := res.LastInsertId()
	for _, c := range cards {
		if _, err := tx.Exec(
			`INSERT INTO flashcards (deck_id, front, back) VALUES (?, ?, ?)`,
			id, c.Front, c.Back,
		); err != nil {
			security.WriteJSONError(w, http.StatusInternalServerError, "could not save generated cards")
			return
		}
	}
	if err := tx.Commit(); err != nil {
		security.WriteJSONError(w, http.StatusInternalServerError, "could not save generated deck")
		return
	}
	security.WriteJSON(w, http.StatusCreated, map[string]any{
		"id":           id,
		"title":        gen.Title,
		"cards":        cards,
		"generated_by": winner,
	})
}

func validateDeckInput(rawTitle, rawDesc string, rawCards []Card) (string, string, []Card, string) {
	title := strings.TrimSpace(rawTitle)
	desc := strings.TrimSpace(rawDesc)
	if title == "" || len([]rune(title)) > 120 {
		return "", "", nil, "title is required (max 120 characters)"
	}
	if len([]rune(desc)) > 500 {
		return "", "", nil, "description must be 500 characters or fewer"
	}
	if len(rawCards) > 100 {
		return "", "", nil, "maximum 100 cards per deck"
	}
	cards := make([]Card, 0, len(rawCards))
	for _, c := range rawCards {
		f := strings.TrimSpace(c.Front)
		b := strings.TrimSpace(c.Back)
		if f == "" || b == "" || len([]rune(f)) > 2000 || len([]rune(b)) > 2000 {
			return "", "", nil, "each card needs a front and back (1-2000 characters)"
		}
		cards = append(cards, Card{Front: f, Back: b})
	}
	return title, desc, cards, ""
}

func normalizeGeneratedDeck(gen *generatedDeck, fallbackTitle string) ([]Card, error) {
	gen.Title = strings.TrimSpace(gen.Title)
	if gen.Title == "" {
		gen.Title = fallbackTitle
	}
	if runes := []rune(gen.Title); len(runes) > 120 {
		gen.Title = string(runes[:120])
	}
	cards := make([]Card, 0, len(gen.Cards))
	for _, item := range gen.Cards {
		f := strings.TrimSpace(item.Front)
		b := strings.TrimSpace(item.Back)
		if f == "" || b == "" {
			continue
		}
		if runes := []rune(f); len(runes) > 2000 {
			f = string(runes[:2000])
		}
		if runes := []rune(b); len(runes) > 2000 {
			b = string(runes[:2000])
		}
		cards = append(cards, Card{Front: f, Back: b})
	}
	if len(cards) == 0 {
		return nil, fmt.Errorf("AI returned 0 usable flashcards")
	}
	return cards, nil
}
