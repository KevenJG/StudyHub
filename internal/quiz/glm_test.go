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
