package notes

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"studyhub/internal/ai"
	"studyhub/internal/auth"
	"studyhub/internal/db"
)

func buildTestZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func TestExtractTextFromFileFormats(t *testing.T) {
	txt, err := ExtractTextFromFile("lecture.md", []byte("# OS Scheduling\nRound robin uses time quanta."))
	if err != nil || !strings.Contains(txt, "Round robin") {
		t.Fatalf("markdown extract failed: %v, %q", err, txt)
	}

	htmlOut, err := ExtractTextFromFile("page.html", []byte(`<html><head><script>alert(1)</script></head><body><h1>TCP</h1><p>Three-way handshake &amp; ACK</p></body></html>`))
	if err != nil {
		t.Fatalf("html extract failed: %v", err)
	}
	if strings.Contains(htmlOut, "alert(1)") || !strings.Contains(htmlOut, "Three-way handshake & ACK") {
		t.Fatalf("unexpected html output: %q", htmlOut)
	}

	docxBytes := buildTestZip(t, map[string]string{
		"word/document.xml": `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Memory Paging</w:t></w:r></w:p><w:p><w:r><w:t>TLB caches page table entries.</w:t></w:r></w:p></w:body></w:document>`,
	})
	docxOut, err := ExtractTextFromFile("notes.docx", docxBytes)
	if err != nil {
		t.Fatalf("docx extract failed: %v", err)
	}
	if !strings.Contains(docxOut, "Memory Paging") || !strings.Contains(docxOut, "TLB caches page table entries.") {
		t.Fatalf("unexpected docx output: %q", docxOut)
	}

	pptxBytes := buildTestZip(t, map[string]string{
		"ppt/slides/slide2.xml": `<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><a:p><a:r><a:t>Second Slide Content</a:t></a:r></a:p></p:sld>`,
		"ppt/slides/slide1.xml": `<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><a:p><a:r><a:t>First Slide Title</a:t></a:r></a:p></p:sld>`,
	})
	pptxOut, err := ExtractTextFromFile("slides.pptx", pptxBytes)
	if err != nil {
		t.Fatalf("pptx extract failed: %v", err)
	}
	idx1 := strings.Index(pptxOut, "First Slide Title")
	idx2 := strings.Index(pptxOut, "Second Slide Content")
	if idx1 < 0 || idx2 < 0 || idx1 > idx2 {
		t.Fatalf("unexpected pptx slide ordering/output: %q", pptxOut)
	}

	if _, err := ExtractTextFromFile("malware.exe", []byte("MZ")); err == nil {
		t.Fatalf("expected unsupported extension error")
	}
	if _, err := ExtractTextFromFile("bad.txt", []byte("abc\x00def")); err == nil {
		t.Fatalf("expected binary null-byte error")
	}
}

func TestAINoteGenerationAndPromptEdit(t *testing.T) {
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode AI request: %v", err)
		}

		w.Header().Set("Content-Type", "application/json")
		if callCount == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]string{
						"content": "<think>organizing</think>\n```json\n{\"title\":\"HTTP Caching\",\"content\":\"## Key Concepts\\n- Cache-Control headers\\n- ETag validation\"}\n```",
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]string{
					"content": `{"title":"HTTP Caching Summary","content":"## Summary\n- Use Cache-Control and ETag."}`,
				},
			}},
		})
	}))
	defer srv.Close()

	client := ai.NewClient(srv.URL, "", "GLM-5.3-Flash", "GLM")
	client.DisableFallback = true

	gen, err := GenerateNoteFromFiles(context.Background(), client, []ExtractedFile{
		{Filename: "http.txt", Text: "Cache-Control max-age and ETag conditional requests"},
	}, "", "Use bullet points", AIOptions{})
	if err != nil {
		t.Fatalf("GenerateNoteFromFiles failed: %v", err)
	}
	if gen.Title != "HTTP Caching" || !strings.Contains(gen.Content, "ETag validation") {
		t.Fatalf("unexpected generated note: %+v", gen)
	}

	edited, err := EditNoteWithPrompt(context.Background(), client, gen.Title, gen.Content, "Summarize concisely", "Cache-Control max-age", AIOptions{})
	if err != nil {
		t.Fatalf("EditNoteWithPrompt failed: %v", err)
	}
	if edited.Title != "HTTP Caching Summary" || !strings.Contains(edited.Content, "## Summary") {
		t.Fatalf("unexpected edited note: %+v", edited)
	}
}

func TestNotesHTTPWorkflowAndAuthorization(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer conn.Close()

	aiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		userMsg := body.Messages[len(body.Messages)-1].Content

		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(userMsg, "Edit instruction from student:") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]string{
						"content": `{"title":"SQL Notes (Simplified)","content":"## Simplified\n- Use parameterized queries."}`,
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]string{
					"content": `{"title":"SQL Basics","content":"## Notes\n- SELECT queries read rows\n- Prepared statements prevent SQLi"}`,
				},
			}},
		})
	}))
	defer aiSrv.Close()

	aiClient := ai.NewClient(aiSrv.URL, "", "GLM-5.3-Flash", "GLM")
	aiClient.DisableFallback = true

	authSvc := &auth.Service{DB: conn}
	notesHandler := &Handler{DB: conn, AI: aiClient}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/auth/register", authSvc.Register)
	mux.HandleFunc("POST /api/auth/login", authSvc.Login)
	mux.HandleFunc("GET /api/notes", authSvc.RequireAuth(notesHandler.ListNotes))
	mux.HandleFunc("POST /api/notes", authSvc.RequireAuth(notesHandler.CreateNote))
	mux.HandleFunc("POST /api/notes/upload", authSvc.RequireAuth(notesHandler.UploadNotes))
	mux.HandleFunc("GET /api/notes/{id}", authSvc.RequireAuth(notesHandler.GetNote))
	mux.HandleFunc("PUT /api/notes/{id}", authSvc.RequireAuth(notesHandler.UpdateNote))
	mux.HandleFunc("POST /api/notes/{id}/ai-edit", authSvc.RequireAuth(notesHandler.AIEditNote))
	mux.HandleFunc("DELETE /api/notes/{id}", authSvc.RequireAuth(notesHandler.DeleteNote))

	login := func(ident, pass string) string {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"identifier":"`+ident+`","password":"`+pass+`"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("login %s failed: %d %s", ident, rec.Code, rec.Body.String())
		}
		var out struct {
			Token string `json:"token"`
		}
		_ = json.NewDecoder(rec.Body).Decode(&out)
		return out.Token
	}

	aliceToken := login("alice", "Member123!")

	// Register and login second member bob
	regReq := httptest.NewRequest(http.MethodPost, "/api/auth/register", strings.NewReader(`{"username":"bob","email":"bob@studyhub.local","password":"Password123!"}`))
	regReq.Header.Set("Content-Type", "application/json")
	regRec := httptest.NewRecorder()
	mux.ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register bob failed: %d %s", regRec.Code, regRec.Body.String())
	}
	bobToken := login("bob", "Password123!")

	// 1. Alice uploads a file -> AI converts it into a note
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	fw, err := mw.CreateFormFile("files", "sql_lecture.txt")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	_, _ = fw.Write([]byte("SQL SELECT retrieves data. Always use prepared statements."))
	_ = mw.WriteField("prompt", "Focus on security")
	_ = mw.Close()

	upReq := httptest.NewRequest(http.MethodPost, "/api/notes/upload", &mpBuf)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upReq.Header.Set("Authorization", "Bearer "+aliceToken)
	upRec := httptest.NewRecorder()
	mux.ServeHTTP(upRec, upReq)
	if upRec.Code != http.StatusCreated {
		t.Fatalf("upload failed: %d %s", upRec.Code, upRec.Body.String())
	}

	var upResp struct {
		Note NoteDetail `json:"note"`
	}
	_ = json.NewDecoder(upRec.Body).Decode(&upResp)
	if upResp.Note.Title != "SQL Basics" || upResp.Note.SourceFilename != "sql_lecture.txt" || !upResp.Note.HasSourceText {
		t.Fatalf("unexpected uploaded note: %+v", upResp.Note)
	}

	noteIDStr := strings.TrimSpace(strconvFormat(upResp.Note.ID))

	// 2. Bob cannot read, edit, or delete Alice's private note (IDOR protection)
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/notes/" + noteIDStr, ""},
		{http.MethodPut, "/api/notes/" + noteIDStr, `{"title":"Hacked","content":"nope"}`},
		{http.MethodPost, "/api/notes/" + noteIDStr + "/ai-edit", `{"prompt":"rewrite"}`},
		{http.MethodDelete, "/api/notes/" + noteIDStr, ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+bobToken)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for bob %s %s, got %d (%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// 3. Alice manually edits the note
	putReq := httptest.NewRequest(http.MethodPut, "/api/notes/"+noteIDStr, strings.NewReader(`{"title":"SQL Basics (Edited)","content":"Manual edit content","is_public":false}`))
	putReq.Header.Set("Content-Type", "application/json")
	putReq.Header.Set("Authorization", "Bearer "+aliceToken)
	putRec := httptest.NewRecorder()
	mux.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("manual edit failed: %d %s", putRec.Code, putRec.Body.String())
	}

	// 4. Alice prompts AI to edit the note
	aiReq := httptest.NewRequest(http.MethodPost, "/api/notes/"+noteIDStr+"/ai-edit", strings.NewReader(`{"prompt":"Simplify this note"}`))
	aiReq.Header.Set("Content-Type", "application/json")
	aiReq.Header.Set("Authorization", "Bearer "+aliceToken)
	aiRec := httptest.NewRecorder()
	mux.ServeHTTP(aiRec, aiReq)
	if aiRec.Code != http.StatusOK {
		t.Fatalf("ai edit failed: %d %s", aiRec.Code, aiRec.Body.String())
	}
	var aiResp struct {
		Note            NoteDetail `json:"note"`
		PreviousContent string     `json:"previous_content"`
	}
	_ = json.NewDecoder(aiRec.Body).Decode(&aiResp)
	if aiResp.Note.Title != "SQL Notes (Simplified)" || aiResp.Note.SourceType != "ai_edited" || aiResp.PreviousContent != "Manual edit content" {
		t.Fatalf("unexpected ai edit response: %+v", aiResp)
	}

	// 5. Alice deletes the note
	delReq := httptest.NewRequest(http.MethodDelete, "/api/notes/"+noteIDStr, nil)
	delReq.Header.Set("Authorization", "Bearer "+aliceToken)
	delRec := httptest.NewRecorder()
	mux.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete failed: %d %s", delRec.Code, delRec.Body.String())
	}
}

func strconvFormat(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestNotesModelSelectorRouting(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "models.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer conn.Close()

	var sawModels []string
	var sawAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		sawModels = append(sawModels, body.Model)

		w.Header().Set("Content-Type", "application/json")
		userMsg := body.Messages[len(body.Messages)-1].Content
		if strings.Contains(userMsg, "Edit instruction from student:") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]string{
						"content": `{"title":"OS Notes Updated","content":"## Updated\n- Virtual memory"}`,
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]string{
					"content": `{"title":"OS Notes","content":"## Paging\n- Page tables"}`,
				},
			}},
		})
	}))
	defer srv.Close()

	aiClient := ai.NewClient("http://127.0.0.1:1/v1/chat/completions", "", "GLM-5.3-Flash", "GLM")
	aiClient.Registry.SeedCatalog(&ai.ModelCatalog{
		Models: []ai.ModelInfo{
			{
				ID:       "deepseek-v4.1-flash-free",
				Name:     "deepseek-v4.1-flash-free",
				Brand:    "DeepSeek",
				Source:   "opencode-unlimited-proxy",
				Provider: "opencode-unlimited-proxy",
				Endpoint: srv.URL + "/v1/chat/completions",
				APIKey:   "proxy-secret",
			},
		},
		Brands:    []string{"DeepSeek"},
		Sources:   []string{"opencode-unlimited-proxy"},
		Providers: []string{"opencode-unlimited-proxy"},
	})

	authSvc := &auth.Service{DB: conn}
	notesHandler := &Handler{DB: conn, AI: aiClient}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/auth/login", authSvc.Login)
	mux.HandleFunc("GET /api/notes/models", authSvc.RequireAuth(notesHandler.ListModels))
	mux.HandleFunc("POST /api/notes/upload", authSvc.RequireAuth(notesHandler.UploadNotes))
	mux.HandleFunc("POST /api/notes/{id}/ai-edit", authSvc.RequireAuth(notesHandler.AIEditNote))

	loginReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"identifier":"alice","password":"Member123!"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	mux.ServeHTTP(loginRec, loginReq)
	var loginOut struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(loginRec.Body).Decode(&loginOut)

	// 1. List models
	mReq := httptest.NewRequest(http.MethodGet, "/api/notes/models?source=opencode-unlimited-proxy", nil)
	mReq.Header.Set("Authorization", "Bearer "+loginOut.Token)
	mRec := httptest.NewRecorder()
	mux.ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK || !strings.Contains(mRec.Body.String(), "deepseek-v4.1-flash-free") {
		t.Fatalf("unexpected ListModels response: %d %s", mRec.Code, mRec.Body.String())
	}

	// 2. Upload with explicit model & source
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	fw, _ := mw.CreateFormFile("files", "os.txt")
	_, _ = fw.Write([]byte("Paging maps virtual addresses to physical frames."))
	_ = mw.WriteField("model", "deepseek-v4.1-flash-free")
	_ = mw.WriteField("source", "opencode-unlimited-proxy")
	_ = mw.Close()

	upReq := httptest.NewRequest(http.MethodPost, "/api/notes/upload", &mpBuf)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upReq.Header.Set("Authorization", "Bearer "+loginOut.Token)
	upRec := httptest.NewRecorder()
	mux.ServeHTTP(upRec, upReq)
	if upRec.Code != http.StatusCreated {
		t.Fatalf("upload failed: %d %s", upRec.Code, upRec.Body.String())
	}
	var upOut struct {
		Note        NoteDetail `json:"note"`
		GeneratedBy string     `json:"generated_by"`
	}
	_ = json.NewDecoder(upRec.Body).Decode(&upOut)
	if upOut.GeneratedBy != "deepseek-v4.1-flash-free (opencode-unlimited-proxy)" {
		t.Fatalf("unexpected generated_by: %q", upOut.GeneratedBy)
	}

	// 3. AI edit with explicit model & source
	idStr := strconvFormat(upOut.Note.ID)
	aiReq := httptest.NewRequest(http.MethodPost, "/api/notes/"+idStr+"/ai-edit", strings.NewReader(`{"prompt":"Summarize","model":"deepseek-v4.1-flash-free","source":"opencode-unlimited-proxy"}`))
	aiReq.Header.Set("Content-Type", "application/json")
	aiReq.Header.Set("Authorization", "Bearer "+loginOut.Token)
	aiRec := httptest.NewRecorder()
	mux.ServeHTTP(aiRec, aiReq)
	if aiRec.Code != http.StatusOK {
		t.Fatalf("ai-edit failed: %d %s", aiRec.Code, aiRec.Body.String())
	}
	if sawAuth != "Bearer proxy-secret" || len(sawModels) != 2 || sawModels[0] != "deepseek-v4.1-flash-free" || sawModels[1] != "deepseek-v4.1-flash-free" {
		t.Fatalf("unexpected model routing: auth=%q models=%v", sawAuth, sawModels)
	}
}
