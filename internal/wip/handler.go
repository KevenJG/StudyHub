package wip

import (
	"net/http"

	"studyhub/internal/security"
)

// NotesWIP handles WIP endpoints for Member 2's Notes feature.
func NotesWIP(w http.ResponseWriter, r *http.Request) {
	security.WriteJSON(w, http.StatusNotImplemented, map[string]any{
		"status":  "wip",
		"feature": "notes",
		"owner":   "Member 2",
		"table":   "notes (id, user_id, title, content, created_at, updated_at)",
		"message": "Notes CRUD + AI summarizer is currently Work In Progress.",
	})
}

// FlashcardsWIP handles WIP endpoints for Member 3's Flashcards feature.
func FlashcardsWIP(w http.ResponseWriter, r *http.Request) {
	security.WriteJSON(w, http.StatusNotImplemented, map[string]any{
		"status":  "wip",
		"feature": "flashcards",
		"owner":   "Member 3",
		"tables":  []string{"flashcard_decks", "flashcards"},
		"message": "Flashcards CRUD + spaced-repetition generator is currently Work In Progress.",
	})
}
