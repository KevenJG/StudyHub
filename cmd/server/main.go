package main

import (
	"io/fs"
	"log"
	"net/http"
	"strings"
	"time"

	"studyhub/internal/ai"
	"studyhub/internal/auth"
	"studyhub/internal/config"
	"studyhub/internal/db"
	"studyhub/internal/flashcards"
	"studyhub/internal/notes"
	"studyhub/internal/quiz"
	"studyhub/internal/security"
	"studyhub/web"
)

func main() {
	cfg := config.Load()

	conn, err := db.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("database init failed: %v", err)
	}
	defer conn.Close()

	authSvc := &auth.Service{
		DB:           conn,
		CookieSecure: cfg.CookieSecure,
	}

	aiClient := ai.NewClient(cfg.GLMAPIURL, cfg.GLMAPIKey, cfg.GLMModel, cfg.GLMProvider)
	aiClient.SetOpenCodeProxy(cfg.OpenCodeProxyURL, cfg.OpenCodeProxyKey)

	glmClient := quiz.NewGLMClient(cfg.GLMAPIURL, cfg.GLMAPIKey, cfg.GLMModel, cfg.GLMProvider)
	glmClient.Registry = aiClient.Registry

	quizHandler := &quiz.Handler{
		DB:  conn,
		GLM: glmClient,
	}
	notesHandler := &notes.Handler{
		DB: conn,
		AI: aiClient,
	}
	flashcardsHandler := &flashcards.Handler{
		DB: conn,
		AI: aiClient,
	}

	authLimiter := security.NewRateLimiter(20, time.Minute)
	genLimiter := security.NewRateLimiter(15, time.Minute)
	apiLimiter := security.NewRateLimiter(120, time.Minute)

	mux := http.NewServeMux()

	// Health check
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		security.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	// Shared User Management (Login, Register, Logout, Role RBAC)
	mux.HandleFunc("POST /api/auth/register", authLimiter.Middleware(authSvc.Register))
	mux.HandleFunc("POST /api/auth/login", authLimiter.Middleware(authSvc.Login))
	mux.HandleFunc("POST /api/auth/logout", authSvc.Logout)
	mux.HandleFunc("GET /api/auth/me", authSvc.RequireAuth(authSvc.Me))
	mux.HandleFunc("GET /api/admin/users", authSvc.RequireRole("admin", authSvc.ListUsers))
	mux.HandleFunc("PATCH /api/admin/users/{id}/role", authSvc.RequireRole("admin", authSvc.UpdateUserRole))

	// Member 1: Quiz CRUD + Attempt + GLM-5.3-Flash Generator + Dynamic Models
	mux.HandleFunc("GET /api/quizzes", apiLimiter.Middleware(authSvc.RequireAuth(quizHandler.ListQuizzes)))
	mux.HandleFunc("POST /api/quizzes", apiLimiter.Middleware(authSvc.RequireAuth(quizHandler.CreateQuiz)))
	mux.HandleFunc("GET /api/quizzes/models", apiLimiter.Middleware(authSvc.RequireAuth(quizHandler.ListModels)))
	mux.HandleFunc("POST /api/quizzes/generate", genLimiter.Middleware(authSvc.RequireAuth(quizHandler.GenerateQuiz)))
	mux.HandleFunc("GET /api/quizzes/{id}", apiLimiter.Middleware(authSvc.RequireAuth(quizHandler.GetQuiz)))
	mux.HandleFunc("PUT /api/quizzes/{id}", apiLimiter.Middleware(authSvc.RequireAuth(quizHandler.UpdateQuiz)))
	mux.HandleFunc("DELETE /api/quizzes/{id}", apiLimiter.Middleware(authSvc.RequireAuth(quizHandler.DeleteQuiz)))
	mux.HandleFunc("POST /api/quizzes/{id}/attempt", apiLimiter.Middleware(authSvc.RequireAuth(quizHandler.SubmitAttempt)))
	mux.HandleFunc("GET /api/quizzes/{id}/attempts", apiLimiter.Middleware(authSvc.RequireAuth(quizHandler.ListAttempts)))

	// Member 2: Notes CRUD + File Upload to AI Notes + AI Prompt Editor + Dynamic Models
	mux.HandleFunc("GET /api/notes", apiLimiter.Middleware(authSvc.RequireAuth(notesHandler.ListNotes)))
	mux.HandleFunc("POST /api/notes", apiLimiter.Middleware(authSvc.RequireAuth(notesHandler.CreateNote)))
	mux.HandleFunc("GET /api/notes/models", apiLimiter.Middleware(authSvc.RequireAuth(notesHandler.ListModels)))
	mux.HandleFunc("POST /api/notes/upload", genLimiter.Middleware(authSvc.RequireAuth(notesHandler.UploadNotes)))
	mux.HandleFunc("GET /api/notes/{id}", apiLimiter.Middleware(authSvc.RequireAuth(notesHandler.GetNote)))
	mux.HandleFunc("PUT /api/notes/{id}", apiLimiter.Middleware(authSvc.RequireAuth(notesHandler.UpdateNote)))
	mux.HandleFunc("POST /api/notes/{id}/ai-edit", genLimiter.Middleware(authSvc.RequireAuth(notesHandler.AIEditNote)))
	mux.HandleFunc("DELETE /api/notes/{id}", apiLimiter.Middleware(authSvc.RequireAuth(notesHandler.DeleteNote)))

	// Member 3: Flashcards CRUD + AI generation
	mux.HandleFunc("GET /api/flashcards", apiLimiter.Middleware(authSvc.RequireAuth(flashcardsHandler.List)))
	mux.HandleFunc("POST /api/flashcards", apiLimiter.Middleware(authSvc.RequireAuth(flashcardsHandler.Create)))
	mux.HandleFunc("POST /api/flashcards/generate", genLimiter.Middleware(authSvc.RequireAuth(flashcardsHandler.Generate)))
	mux.HandleFunc("GET /api/flashcards/{id}", apiLimiter.Middleware(authSvc.RequireAuth(flashcardsHandler.Get)))
	mux.HandleFunc("PUT /api/flashcards/{id}", apiLimiter.Middleware(authSvc.RequireAuth(flashcardsHandler.Update)))
	mux.HandleFunc("DELETE /api/flashcards/{id}", apiLimiter.Middleware(authSvc.RequireAuth(flashcardsHandler.Delete)))

	// Frontend SPA
	staticFS, err := fs.Sub(web.Assets, ".")
	if err != nil {
		log.Fatalf("embed static fs: %v", err)
	}
	fileServer := http.FileServer(http.FS(staticFS))
	mux.Handle("/", fileServer)

	handler := security.SecurityHeaders(security.MaxBodyFunc(func(r *http.Request) int64 {
		if r.URL.Path == "/api/notes/upload" || (strings.HasPrefix(r.URL.Path, "/api/notes/") && strings.HasSuffix(r.URL.Path, "/ai-edit") && strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/form-data")) {
			return notes.MaxUploadBodyBytes
		}
		return 1 << 20
	}, mux))

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      150 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	log.Printf("StudyHub listening on http://localhost:%s (GLM endpoint: %s, model: %s)", cfg.Port, cfg.GLMAPIURL, cfg.GLMModel)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("server error: %v", err)
	}
}
