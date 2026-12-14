package quiz

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"studyhub/internal/ai"
)

// GLMClient calls an OpenAI-compatible GLM endpoint (e.g., g4f api --port 1337 with GLM-5.3-Flash)
// and races fast keyless fallbacks or routes to a dynamically discovered model when running without an API key.
type GLMClient struct {
	APIURL          string
	APIKey          string
	Model           string
	Provider        string
	DisableFallback bool
	HTTPClient      *http.Client
	Registry        *ModelRegistry
}

// NewGLMClient creates a GLMClient with safe timeouts and a live ModelRegistry.
func NewGLMClient(apiURL, apiKey, model, provider string) *GLMClient {
	return &GLMClient{
		APIURL:   apiURL,
		APIKey:   apiKey,
		Model:    model,
		Provider: provider,
		HTTPClient: &http.Client{
			Timeout: 60 * time.Second,
		},
		Registry: NewModelRegistry(apiURL, apiKey, model, provider),
	}
}

// SetOpenCodeProxy configures the local opencode-unlimited-proxy endpoint and bearer key.
func (c *GLMClient) SetOpenCodeProxy(proxyURL, apiKey string) {
	if c.Registry != nil {
		c.Registry.SetOpenCodeProxy(proxyURL, apiKey)
	}
}

// GeneratedQuestion represents one multiple-choice question returned by the generator.
type GeneratedQuestion struct {
	Prompt       string   `json:"prompt"`
	Options      []string `json:"options"`
	CorrectIndex int      `json:"correct_index"`
	Explanation  string   `json:"explanation"`
}

// GeneratedQuiz represents the structured quiz returned by the generator.
type GeneratedQuiz struct {
	Title       string              `json:"title"`
	GeneratedBy string              `json:"generated_by,omitempty"`
	Questions   []GeneratedQuestion `json:"questions"`
}

// GenerateQuiz calls the external GLM API using default auto routing.
func (c *GLMClient) GenerateQuiz(ctx context.Context, topic, difficulty string, count int) (*GeneratedQuiz, error) {
	return c.GenerateQuizWithOptions(ctx, topic, difficulty, count, "auto", "", "")
}

// GenerateQuizWithOptions supports explicit model selection, brand/provider filtering, or fast auto racing.
func (c *GLMClient) GenerateQuizWithOptions(ctx context.Context, topic, difficulty string, count int, modelID, provider, brand string) (*GeneratedQuiz, error) {
	systemPrompt := `You are a quiz generator API. Return ONLY valid JSON with no markdown fences or extra commentary.
Schema:
{
  "title": "Concise quiz title",
  "questions": [
    {
      "prompt": "Question text",
      "options": ["Option A", "Option B", "Option C", "Option D"],
      "correct_index": 0,
      "explanation": "Brief explanation of why the answer is correct"
    }
  ]
}
Rules:
- Exactly 4 options per question.
- correct_index must be an integer 0, 1, 2, or 3.`

	userPrompt := fmt.Sprintf(
		`Generate a %s-difficulty multiple-choice quiz with %d questions about: %s

Return ONLY a valid JSON object (no markdown, no prose) matching this exact schema:
{"title":"Concise quiz title","questions":[{"prompt":"Question text","options":["Option A","Option B","Option C","Option D"],"correct_index":0,"explanation":"Brief explanation"}]}`,
		difficulty, count, topic,
	)

	aiClient := &ai.Client{
		APIURL:          c.APIURL,
		APIKey:          c.APIKey,
		Model:           c.Model,
		Provider:        c.Provider,
		DisableFallback: c.DisableFallback,
		HTTPClient:      c.HTTPClient,
		Registry:        c.Registry,
	}

	winner, raw, err := aiClient.CompleteJSONWithOptions(ctx, systemPrompt, userPrompt, 0.4, modelID, provider, brand, func(b []byte) error {
		var candidate GeneratedQuiz
		if err := json.Unmarshal(b, &candidate); err != nil {
			return err
		}
		return validateGenerated(&candidate, topic)
	})
	if err != nil {
		return nil, err
	}

	var gen GeneratedQuiz
	if err := json.Unmarshal(raw, &gen); err != nil {
		return nil, err
	}
	if err := validateGenerated(&gen, topic); err != nil {
		return nil, err
	}
	gen.GeneratedBy = winner
	return &gen, nil
}

func validateGenerated(gen *GeneratedQuiz, topic string) error {
	gen.Title = strings.TrimSpace(gen.Title)
	if gen.Title == "" {
		gen.Title = topic + " Quiz"
	}
	if len(gen.Questions) == 0 {
		return fmt.Errorf("returned 0 questions")
	}
	for i := range gen.Questions {
		q := &gen.Questions[i]
		q.Prompt = strings.TrimSpace(q.Prompt)
		q.Explanation = strings.TrimSpace(q.Explanation)
		if q.Prompt == "" {
			return fmt.Errorf("question %d has empty prompt", i+1)
		}
		if len(q.Options) != 4 {
			return fmt.Errorf("question %d must have 4 options, got %d", i+1, len(q.Options))
		}
		for j := range q.Options {
			q.Options[j] = strings.TrimSpace(q.Options[j])
			if q.Options[j] == "" {
				return fmt.Errorf("question %d option %d is empty", i+1, j+1)
			}
		}
		if q.CorrectIndex < 0 || q.CorrectIndex > 3 {
			return fmt.Errorf("question %d has invalid correct_index %d", i+1, q.CorrectIndex)
		}
	}
	return nil
}
