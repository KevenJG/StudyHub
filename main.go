package main

import (
	"html/template"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

var tpl = template.Must(
	template.New("").Funcs(template.FuncMap{
		"inc": func(i int) int { return i + 1 },
	}).ParseGlob("templates/*.html"),
)

func getEnv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func main() {
	connectDB(getEnv("DB_PATH", "studyhub.db"))
	defer db.Close()
	go cleanupSessions()

	mux := http.NewServeMux()

	// Health check
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	// Public auth pages
	mux.HandleFunc("/login", loginHandler)
	mux.HandleFunc("/register", registerHandler)
	mux.HandleFunc("/logout", logoutHandler)

	// Logged-in HTML pages
	mux.HandleFunc("GET /{$}", requireLogin(quizzesPageHandler))
	mux.HandleFunc("GET /notes", requireLogin(notesPageHandler))
	mux.HandleFunc("GET /flashcards", requireLogin(flashcardsPageHandler))
	mux.HandleFunc("/users", requireAdmin(usersPageHandler))

	// Shared AI models API
	mux.HandleFunc("GET /api/models", apiRequireLogin(apiListModels))

	// Quizzes JSON API
	mux.HandleFunc("GET /api/quizzes", apiRequireLogin(apiListQuizzes))
	mux.HandleFunc("POST /api/quizzes", apiRequireLogin(apiCreateQuiz))
	mux.HandleFunc("POST /api/quizzes/generate", apiRequireLogin(apiGenerateQuiz))
	mux.HandleFunc("GET /api/quizzes/{id}", apiRequireLogin(apiGetQuiz))
	mux.HandleFunc("PUT /api/quizzes/{id}", apiRequireLogin(apiUpdateQuiz))
	mux.HandleFunc("DELETE /api/quizzes/{id}", apiRequireLogin(apiDeleteQuiz))
	mux.HandleFunc("POST /api/quizzes/{id}/attempt", apiRequireLogin(apiSubmitAttempt))

	// Notes JSON API
	mux.HandleFunc("GET /api/notes", apiRequireLogin(apiListNotes))
	mux.HandleFunc("POST /api/notes", apiRequireLogin(apiCreateNote))
	mux.HandleFunc("POST /api/notes/upload", apiRequireLogin(apiUploadNote))
	mux.HandleFunc("GET /api/notes/{id}", apiRequireLogin(apiGetNote))
	mux.HandleFunc("PUT /api/notes/{id}", apiRequireLogin(apiUpdateNote))
	mux.HandleFunc("POST /api/notes/{id}/ai-edit", apiRequireLogin(apiAIEditNote))
	mux.HandleFunc("DELETE /api/notes/{id}", apiRequireLogin(apiDeleteNote))

	// Flashcards JSON API
	mux.HandleFunc("GET /api/flashcards", apiRequireLogin(apiListFlashcards))
	mux.HandleFunc("POST /api/flashcards", apiRequireLogin(apiCreateFlashcard))
	mux.HandleFunc("POST /api/flashcards/generate", apiRequireLogin(apiGenerateFlashcards))
	mux.HandleFunc("GET /api/flashcards/{id}", apiRequireLogin(apiGetFlashcard))
	mux.HandleFunc("PUT /api/flashcards/{id}", apiRequireLogin(apiUpdateFlashcard))
	mux.HandleFunc("DELETE /api/flashcards/{id}", apiRequireLogin(apiDeleteFlashcard))

	port := getEnv("PORT", "8090")
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           securityHeaders(limitBody(mux)),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Printf("StudyHub running at http://localhost:%s", port)
	log.Fatal(srv.ListenAndServe())
}
