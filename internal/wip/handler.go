package wip

import (
	"net/http"

	"studyhub/internal/security"
)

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
