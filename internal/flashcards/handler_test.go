package flashcards

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"

	"studyhub/internal/ai"
	"studyhub/internal/auth"
	"studyhub/internal/db"
)

func loginUser(t *testing.T, mux http.Handler, username, password string) ([]*http.Cookie, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"identifier": username, "password": password})
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login %s failed: %d %s", username, rec.Code, rec.Body.String())
	}
	var resp struct {
		CSRFToken string `json:"csrf_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	return rec.Result().Cookies(), resp.CSRFToken
}

func doAuthReq(mux http.Handler, method, path, body string, cookies []*http.Cookie, csrf string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	if csrf != "" && method != http.MethodGet {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func newTestMux(t *testing.T, aiClient *ai.Client) http.Handler {
	t.Helper()
	conn, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	authSvc := &auth.Service{DB: conn}
	h := &Handler{DB: conn, AI: aiClient}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/auth/login", authSvc.Login)
	mux.HandleFunc("GET /api/flashcards", authSvc.RequireAuth(h.List))
	mux.HandleFunc("POST /api/flashcards", authSvc.RequireAuth(h.Create))
	mux.HandleFunc("POST /api/flashcards/generate", authSvc.RequireAuth(h.Generate))
	mux.HandleFunc("GET /api/flashcards/{id}", authSvc.RequireAuth(h.Get))
	mux.HandleFunc("PUT /api/flashcards/{id}", authSvc.RequireAuth(h.Update))
	mux.HandleFunc("DELETE /api/flashcards/{id}", authSvc.RequireAuth(h.Delete))
	return mux
}

func TestFlashcardsCRUDAndOwnership(t *testing.T) {
	mux := newTestMux(t, nil)
	aliceCookies, aliceCSRF := loginUser(t, mux, "alice", "Member123!")
	adminCookies, _ := loginUser(t, mux, "admin", "Admin123!")

	// Create deck as alice
	createBody := `{"title":"Go Basics","description":"Core syntax","cards":[{"front":"Goroutine keyword?","back":"go"}]}`
	rec := doAuthReq(mux, http.MethodPost, "/api/flashcards", createBody, aliceCookies, aliceCSRF)
	if rec.Code != http.StatusCreated {
		t.Fatalf("Create status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID < 1 {
		t.Fatalf("unexpected create response: %s", rec.Body.String())
	}

	// List as alice should include 1 deck with card_count=1
	rec = doAuthReq(mux, http.MethodGet, "/api/flashcards", "", aliceCookies, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("List status=%d", rec.Code)
	}
	var listed struct {
		Decks []Deck `json:"decks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil || len(listed.Decks) != 1 || listed.Decks[0].CardCount != 1 {
		t.Fatalf("unexpected list response: %s", rec.Body.String())
	}

	// Another user cannot read alice's deck (IDOR check)
	idStr := strconv.FormatInt(created.ID, 10)
	rec = doAuthReq(mux, http.MethodGet, "/api/flashcards/"+idStr, "", adminCookies, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for non-owner Get, got %d", rec.Code)
	}

	// Update deck as alice
	updBody := `{"title":"Go Updated","description":"Updated desc","cards":[{"front":"Q1","back":"A1"},{"front":"Q2","back":"A2"}]}`
	rec = doAuthReq(mux, http.MethodPut, "/api/flashcards/"+idStr, updBody, aliceCookies, aliceCSRF)
	if rec.Code != http.StatusOK {
		t.Fatalf("Update status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Delete deck as alice
	rec = doAuthReq(mux, http.MethodDelete, "/api/flashcards/"+idStr, "", aliceCookies, aliceCSRF)
	if rec.Code != http.StatusOK {
		t.Fatalf("Delete status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestFlashcardsGenerate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]string{
						"content": `{"title":"HTTP Basics","cards":[{"front":"What is HTTP 404?","back":"Not Found"},{"front":"What is HTTP 200?","back":"OK"}]}`,
					},
				},
			},
		})
	}))
	defer srv.Close()

	aiClient := ai.NewClient(srv.URL, "", "test-model", "test")
	aiClient.DisableFallback = true

	mux := newTestMux(t, aiClient)
	aliceCookies, aliceCSRF := loginUser(t, mux, "alice", "Member123!")

	body := `{"topic":"HTTP status codes","count":5,"difficulty":"easy"}`
	rec := doAuthReq(mux, http.MethodPost, "/api/flashcards/generate", body, aliceCookies, aliceCSRF)
	if rec.Code != http.StatusCreated {
		t.Fatalf("Generate status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		ID          int64  `json:"id"`
		Title       string `json:"title"`
		Cards       []Card `json:"cards"`
		GeneratedBy string `json:"generated_by"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode generate response: %v", err)
	}
	if resp.ID < 1 || resp.Title != "HTTP Basics" || len(resp.Cards) != 2 {
		t.Fatalf("unexpected generate response: %+v", resp)
	}
}
