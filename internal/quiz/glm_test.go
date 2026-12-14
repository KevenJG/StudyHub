package quiz

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGLMClientGenerateQuiz(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if body["model"] != "GLM-5.3-Flash" {
			t.Fatalf("expected model GLM-5.3-Flash, got %v", body["model"])
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]string{
						"content": "<think>planning</think>\n```json\n{\"title\":\"HTTP Security\",\"questions\":[{\"prompt\":\"Which header stops MIME sniffing?\",\"options\":[\"X-Content-Type-Options\",\"Host\",\"Accept\",\"Date\"],\"correct_index\":0,\"explanation\":\"nosniff\"}]}\n```",
					},
				},
			},
		})
	}))
	defer srv.Close()

	client := NewGLMClient(srv.URL, "", "GLM-5.3-Flash", "GLM")
	client.DisableFallback = true
	gen, err := client.GenerateQuiz(context.Background(), "HTTP Security", "easy", 1)
	if err != nil {
		t.Fatalf("GenerateQuiz failed: %v", err)
	}
	if gen.Title != "HTTP Security" || len(gen.Questions) != 1 || gen.Questions[0].CorrectIndex != 0 {
		t.Fatalf("unexpected generated quiz: %+v", gen)
	}
}

func TestInferBrand(t *testing.T) {
	cases := map[string]string{
		"google/gemma-4-31b-it:free":          "Google",
		"openai/gpt-5.4-nano":                 "OpenAI",
		"anthropic/claude-sonnet-5.5":         "Anthropic",
		"GLM-5.3-Flash":                       "Z.ai (GLM)",
		"Qwen3.5-9B":                          "Qwen",
		"nvidia/nemotron-3.5-super-vl:free":   "NVIDIA",
		"Mistral-Small-3.2-24B-Instruct-2506": "Mistral",
		"Meta-Llama-3_3-70B-Instruct":         "Meta",
		"kilo-auto/free":                      "Router",
		"mimo-v2.6-flash-free":                "Xiaomi",
	}
	for id, want := range cases {
		if got := InferBrand(id); got != want {
			t.Errorf("InferBrand(%q) = %q, want %q", id, got, want)
		}
	}
}

func TestOpenCodeProxyDiscoveryAndAuth(t *testing.T) {
	var sawModelsAuth, sawChatAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			sawModelsAuth = r.Header.Get("Authorization")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]string{
					{"id": "deepseek-v4.1-flash-free"},
				},
			})
		case "/v1/chat/completions":
			sawChatAuth = r.Header.Get("Authorization")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{
						"message": map[string]string{
							"content": `{"title":"Go Basics","questions":[{"prompt":"What keyword starts a goroutine?","options":["go","run","async","spawn"],"correct_index":0,"explanation":"go starts a goroutine"}]}`,
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewGLMClient("http://127.0.0.1:1/v1/chat/completions", "", "GLM-5.3-Flash", "GLM")
	client.SetOpenCodeProxy(srv.URL+"/v1/chat/completions", "test-proxy-key")

	models := client.Registry.FetchOpenCodeProxyModels(context.Background())
	if len(models) != 1 || models[0].Source != "opencode-unlimited-proxy" || models[0].ID != "deepseek-v4.1-flash-free" {
		t.Fatalf("unexpected opencode models: %+v", models)
	}
	if sawModelsAuth != "Bearer test-proxy-key" {
		t.Fatalf("expected Bearer test-proxy-key on /v1/models, got %q", sawModelsAuth)
	}

	// Seed catalog directly to avoid live network calls in unit test.
	client.Registry.SeedCatalog(&ModelCatalog{
		Models:    models,
		Brands:    []string{"DeepSeek"},
		Sources:   []string{"opencode-unlimited-proxy"},
		Providers: []string{"opencode-unlimited-proxy"},
	})

	gen, err := client.GenerateQuizWithOptions(context.Background(), "Go Basics", "easy", 1, "deepseek-v4.1-flash-free", "opencode-unlimited-proxy", "")
	if err != nil {
		t.Fatalf("GenerateQuizWithOptions failed: %v", err)
	}
	if sawChatAuth != "Bearer test-proxy-key" {
		t.Fatalf("expected Bearer test-proxy-key on /v1/chat/completions, got %q", sawChatAuth)
	}
	if gen.GeneratedBy != "deepseek-v4.1-flash-free (opencode-unlimited-proxy)" {
		t.Fatalf("unexpected GeneratedBy: %q", gen.GeneratedBy)
	}
}

func TestExplicitProxyModelWinsOverConfiguredAPIKey(t *testing.T) {
	var sawProxyChat bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		sawProxyChat = true
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]string{
						"content": `{"title":"Proxy Wins","questions":[{"prompt":"q","options":["a","b","c","d"],"correct_index":0,"explanation":"e"}]}`,
					},
				},
			},
		})
	}))
	defer srv.Close()

	// A configured API key normally forces the primary endpoint, which is dead here.
	client := NewGLMClient("http://127.0.0.1:1/v1/chat/completions", "configured-key", "GLM-5.3-Flash", "GLM")
	client.Registry.SeedCatalog(&ModelCatalog{
		Models: []ModelInfo{{
			ID:       "deepseek-v4.1-flash-free",
			Name:     "deepseek-v4.1-flash-free",
			Brand:    "DeepSeek",
			Source:   "opencode-unlimited-proxy",
			Provider: "opencode-unlimited-proxy",
			Endpoint: srv.URL + "/v1/chat/completions",
			APIKey:   "proxy-key",
		}},
		Brands:    []string{"DeepSeek"},
		Sources:   []string{"opencode-unlimited-proxy"},
		Providers: []string{"opencode-unlimited-proxy"},
	})

	gen, err := client.GenerateQuizWithOptions(context.Background(), "Go Basics", "easy", 1, "deepseek-v4.1-flash-free", "opencode-unlimited-proxy", "")
	if err != nil {
		t.Fatalf("GenerateQuizWithOptions failed: %v", err)
	}
	if !sawProxyChat {
		t.Fatal("expected request to go to the proxy model endpoint, not the configured primary")
	}
	if gen.GeneratedBy != "deepseek-v4.1-flash-free (opencode-unlimited-proxy)" {
		t.Fatalf("unexpected GeneratedBy: %q", gen.GeneratedBy)
	}
}

func TestProxyModelRetriesAfterRateLimit(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]string{
						"content": `{"title":"After Retry","questions":[{"prompt":"q","options":["a","b","c","d"],"correct_index":0,"explanation":"e"}]}`,
					},
				},
			},
		})
	}))
	defer srv.Close()

	client := NewGLMClient("http://127.0.0.1:1/v1/chat/completions", "", "GLM-5.3-Flash", "GLM")
	client.Registry.SeedCatalog(&ModelCatalog{
		Models: []ModelInfo{{
			ID:       "deepseek-v4.1-flash-free",
			Name:     "deepseek-v4.1-flash-free",
			Brand:    "DeepSeek",
			Source:   "opencode-unlimited-proxy",
			Provider: "opencode-unlimited-proxy",
			Endpoint: srv.URL + "/v1/chat/completions",
			APIKey:   "proxy-key",
		}},
		Brands:    []string{"DeepSeek"},
		Sources:   []string{"opencode-unlimited-proxy"},
		Providers: []string{"opencode-unlimited-proxy"},
	})

	gen, err := client.GenerateQuizWithOptions(context.Background(), "Go Basics", "easy", 1, "deepseek-v4.1-flash-free", "opencode-unlimited-proxy", "")
	if err != nil {
		t.Fatalf("expected retry to succeed after a 429, got: %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected 2 upstream calls (429 then 200), got %d", calls)
	}
	if gen.GeneratedBy != "deepseek-v4.1-flash-free (opencode-unlimited-proxy)" {
		t.Fatalf("unexpected GeneratedBy: %q", gen.GeneratedBy)
	}
}
