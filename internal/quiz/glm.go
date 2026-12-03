package quiz

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// GLMClient calls an OpenAI-compatible GLM endpoint (e.g., g4f api --port 1337 with GLM-5.3-Flash)
// and races fast keyless fallbacks when running without an API key.
type GLMClient struct {
	APIURL          string
	APIKey          string
	Model           string
	Provider        string
	DisableFallback bool
	HTTPClient      *http.Client
}

// NewGLMClient creates a GLMClient with safe timeouts.
func NewGLMClient(apiURL, apiKey, model, provider string) *GLMClient {
	return &GLMClient{
		APIURL:   apiURL,
		APIKey:   apiKey,
		Model:    model,
		Provider: provider,
		HTTPClient: &http.Client{
			Timeout: 20 * time.Second,
		},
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

type targetSpec struct {
	label    string
	url      string
	model    string
	provider string
	apiKey   string
	timeout  time.Duration
}

// GenerateQuiz calls the external GLM API (and races fast keyless fallbacks if no API key is set).
func (c *GLMClient) GenerateQuiz(ctx context.Context, topic, difficulty string, count int) (*GeneratedQuiz, error) {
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

	primary := targetSpec{
		label:    fmt.Sprintf("%s (%s)", c.Model, nonEmpty(c.Provider, "direct")),
		url:      c.APIURL,
		model:    c.Model,
		provider: c.Provider,
		apiKey:   c.APIKey,
		timeout:  15 * time.Second,
	}

	if strings.TrimSpace(c.APIKey) != "" || c.DisableFallback {
		gen, err := c.tryTarget(ctx, primary, systemPrompt, userPrompt, topic)
		if err != nil {
			return nil, err
		}
		gen.GeneratedBy = primary.label
		return gen, nil
	}

	// Stage 1: Race the fastest endpoints concurrently; first valid JSON wins and cancels the rest.
	fastStage := []targetSpec{
		{
			label:   "kilo-auto/free (Kilo Gateway)",
			url:     "https://api.kilo.ai/api/gateway/chat/completions",
			model:   "kilo-auto/free",
			timeout: 12 * time.Second,
		},
		{
			label:   "nemotron-3-nano-30b:free (Kilo Gateway)",
			url:     "https://api.kilo.ai/api/gateway/chat/completions",
			model:   "nvidia/nemotron-3-nano-omni-30b-a3b-reasoning:free",
			timeout: 12 * time.Second,
		},
		{
			label:   "openrouter/free (Kilo Gateway)",
			url:     "https://api.kilo.ai/api/gateway/chat/completions",
			model:   "openrouter/free",
			timeout: 12 * time.Second,
		},
		{
			label:    primary.label,
			url:      primary.url,
			model:    primary.model,
			provider: primary.provider,
			timeout:  10 * time.Second,
		},
	}

	gen, stage1Errs := c.raceTargets(ctx, fastStage, systemPrompt, userPrompt, topic)
	if gen != nil {
		return gen, nil
	}

	// Stage 2: Backup race only if all Stage 1 fast endpoints failed or rate-limited.
	backupStage := []targetSpec{
		{
			label:   "ernie-5.5-flash-preview:free (Kilo Gateway)",
			url:     "https://api.kilo.ai/api/gateway/chat/completions",
			model:   "baidu/ernie-5.5-flash-preview:free",
			timeout: 12 * time.Second,
		},
		{
			label:   "nemotron-3.5-super-vl:free (Kilo Gateway)",
			url:     "https://api.kilo.ai/api/gateway/chat/completions",
			model:   "nvidia/nemotron-3.5-super-vl:free",
			timeout: 12 * time.Second,
		},
		{
			label:   "gpt-oss-120b (OVH AI Endpoints)",
			url:     "https://oai.endpoints.kepler.ai.cloud.ovh.net/v1/chat/completions",
			model:   "gpt-oss-120b",
			timeout: 12 * time.Second,
		},
	}

	gen, stage2Errs := c.raceTargets(ctx, backupStage, systemPrompt, userPrompt, topic)
	if gen != nil {
		return gen, nil
	}

	allErrs := append(stage1Errs, stage2Errs...)
	return nil, fmt.Errorf("all quiz generation endpoints failed (%s)", strings.Join(allErrs, " | "))
}

func (c *GLMClient) raceTargets(ctx context.Context, targets []targetSpec, systemPrompt, userPrompt, topic string) (*GeneratedQuiz, []string) {
	raceCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type raceResult struct {
		gen *GeneratedQuiz
		err string
	}

	results := make(chan raceResult, len(targets))
	var wg sync.WaitGroup
	for _, tgt := range targets {
		wg.Add(1)
		go func(t targetSpec) {
			defer wg.Done()
			gen, err := c.tryTarget(raceCtx, t, systemPrompt, userPrompt, topic)
			if err == nil {
				gen.GeneratedBy = t.label
				results <- raceResult{gen: gen}
				cancel()
				return
			}
			results <- raceResult{err: fmt.Sprintf("%s: %v", t.label, err)}
		}(tgt)
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	var errs []string
	for res := range results {
		if res.gen != nil {
			return res.gen, nil
		}
		if res.err != "" {
			errs = append(errs, res.err)
		}
	}
	return nil, errs
}

func (c *GLMClient) tryTarget(ctx context.Context, tgt targetSpec, systemPrompt, userPrompt, topic string) (*GeneratedQuiz, error) {
	messages := []map[string]string{
		{"role": "system", "content": systemPrompt},
		{"role": "user", "content": userPrompt},
	}

	timeout := tgt.timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, timeout)
		rawContent, err := c.callChat(attemptCtx, tgt, messages)
		cancel()
		if err != nil {
			return nil, err
		}

		content := extractJSONObject(rawContent)
		var gen GeneratedQuiz
		if err := json.Unmarshal([]byte(content), &gen); err == nil {
			if err := validateGenerated(&gen, topic); err == nil {
				return &gen, nil
			} else {
				lastErr = err
			}
		} else {
			preview := strings.TrimSpace(rawContent)
			if len(preview) > 120 {
				preview = preview[:120] + "..."
			}
			lastErr = fmt.Errorf("parse JSON: %w (raw: %q)", err, preview)
		}

		messages = append(messages,
			map[string]string{"role": "assistant", "content": rawContent},
			map[string]string{"role": "user", "content": "Your response was not valid JSON. Output ONLY the raw JSON object matching the schema, starting with { and ending with }."},
		)
	}
	return nil, lastErr
}

func (c *GLMClient) callChat(ctx context.Context, tgt targetSpec, messages []map[string]string) (string, error) {
	reqBody := map[string]any{
		"model":       tgt.model,
		"messages":    messages,
		"temperature": 0.4,
	}
	if strings.TrimSpace(tgt.provider) != "" {
		reqBody["provider"] = tgt.provider
	}

	rawBody, err := json.Marshal(reqBody)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tgt.url, bytes.NewReader(rawBody))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "StudyHub/1.0")
	if strings.TrimSpace(tgt.apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+tgt.apiKey)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("request failed (%s): %w", tgt.url, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var chatResp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(respBytes, &chatResp); err != nil {
		return "", fmt.Errorf("decode envelope: %w", err)
	}
	if chatResp.Error != nil && chatResp.Error.Message != "" {
		return "", fmt.Errorf("upstream error: %s", chatResp.Error.Message)
	}
	if len(chatResp.Choices) == 0 || strings.TrimSpace(chatResp.Choices[0].Message.Content) == "" {
		return "", fmt.Errorf("empty choices")
	}
	return chatResp.Choices[0].Message.Content, nil
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func extractJSONObject(s string) string {
	if endThink := strings.LastIndex(s, "</think>"); endThink != -1 {
		s = s[endThink+len("</think>"):]
	}
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	s = strings.TrimSpace(s)
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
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
