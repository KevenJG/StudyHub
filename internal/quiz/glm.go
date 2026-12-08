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
	"sync/atomic"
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
	Registry        *ModelRegistry
	rr              atomic.Uint64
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

type targetSpec struct {
	label    string
	url      string
	model    string
	provider string
	apiKey   string
	timeout  time.Duration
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

	primary := targetSpec{
		label:    fmt.Sprintf("%s (%s)", c.Model, nonEmpty(c.Provider, "direct")),
		url:      c.APIURL,
		model:    c.Model,
		provider: c.Provider,
		apiKey:   c.APIKey,
		timeout:  18 * time.Second,
	}

	if strings.TrimSpace(c.APIKey) != "" || c.DisableFallback {
		if m := strings.TrimSpace(modelID); m != "" && !strings.EqualFold(m, "auto") {
			primary.model = m
			primary.label = fmt.Sprintf("%s (%s)", m, nonEmpty(c.Provider, "direct"))
		}
		gen, err := c.tryTarget(ctx, primary, systemPrompt, userPrompt, topic)
		if err != nil {
			return nil, err
		}
		gen.GeneratedBy = primary.label
		return gen, nil
	}

	modelID = strings.TrimSpace(modelID)
	source := strings.TrimSpace(provider)
	brand = strings.TrimSpace(brand)

	// Explicit model selected by user: route strictly to that allowlisted model from the dynamic catalog.
	if modelID != "" && !strings.EqualFold(modelID, "auto") && c.Registry != nil {
		mi, ok := c.Registry.ResolveModel(ctx, source, modelID)
		if !ok {
			return nil, fmt.Errorf("selected model %q is no longer available; refresh models and try again", modelID)
		}
		tgt := targetSpec{
			label:    fmt.Sprintf("%s (%s)", mi.ID, nonEmpty(mi.Source, mi.Provider)),
			url:      mi.Endpoint,
			model:    mi.ID,
			provider: mi.G4FProv,
			apiKey:   mi.APIKey,
			timeout:  55 * time.Second,
		}
		gen, err := c.tryTarget(ctx, tgt, systemPrompt, userPrompt, topic)
		if err != nil {
			return nil, fmt.Errorf("%s failed (%w) - upstream may be slow or rate-limited; switch Model to Auto or pick another model", tgt.label, err)
		}
		gen.GeneratedBy = tgt.label
		return gen, nil
	}

	// Auto mode with brand or source filter: race up to 4 matching live models from the dynamic catalog.
	if (brand != "" || source != "") && c.Registry != nil {
		cat := c.Registry.GetCatalog(ctx, false)
		filtered := make([]targetSpec, 0, 4)
		for _, m := range cat.Models {
			if brand != "" && !strings.EqualFold(m.Brand, brand) {
				continue
			}
			if source != "" && !strings.EqualFold(m.Source, source) && !strings.EqualFold(m.Provider, source) {
				continue
			}
			filtered = append(filtered, targetSpec{
				label:    fmt.Sprintf("%s (%s)", m.ID, nonEmpty(m.Source, m.Provider)),
				url:      m.Endpoint,
				model:    m.ID,
				provider: m.G4FProv,
				apiKey:   m.APIKey,
				timeout:  25 * time.Second,
			})
			if len(filtered) >= 4 {
				break
			}
		}
		if len(filtered) == 0 {
			return nil, fmt.Errorf("no live models match source=%q brand=%q", source, brand)
		}
		gen, errs := c.raceTargets(ctx, filtered, systemPrompt, userPrompt, topic)
		if gen != nil {
			return gen, nil
		}
		return nil, fmt.Errorf("all matching models failed (%s)", strings.Join(errs, " | "))
	}

	// Build Stage 1 and Stage 2 dynamically from the live catalog (zero hardcoded stale model IDs)
	// and limit OVH to at most 1 request per generation to avoid tripping its 2 RPM IP limit.
	var openCodeModels, ovhModels, kiloModels, hordeModels, localModels []ModelInfo
	if c.Registry != nil {
		cat := c.Registry.GetCatalog(ctx, false)
		for _, m := range cat.Models {
			switch nonEmpty(m.Source, m.Provider) {
			case "opencode-unlimited-proxy":
				openCodeModels = append(openCodeModels, m)
			case "OVH AI Endpoints":
				ovhModels = append(ovhModels, m)
			case "Kilo Gateway":
				kiloModels = append(kiloModels, m)
			case "AI Horde":
				hordeModels = append(hordeModels, m)
			default:
				localModels = append(localModels, m)
			}
		}
	}

	pick := c.rr.Add(1)
	fastStage := make([]targetSpec, 0, 4)

	// Pick 1 live opencode-unlimited-proxy model if the local proxy is running.
	var firstOpenCodeID string
	if len(openCodeModels) > 0 {
		m := pickPreferred(openCodeModels, []string{
			"deepseek-v4.1-flash-free",
			"mimo-v2.6-flash-free",
			"nemotron-3.5-lightning-free",
			"nemotron-3.5-super-vl-free",
			"big-pickle",
		}, pick)
		firstOpenCodeID = m.ID
		fastStage = append(fastStage, targetSpec{
			label:   fmt.Sprintf("%s (%s)", m.ID, nonEmpty(m.Source, m.Provider)),
			url:     m.Endpoint,
			model:   m.ID,
			apiKey:  m.APIKey,
			timeout: 25 * time.Second,
		})
	}

	// Include local g4f/GLM only if the local catalog probe found it online (avoids wasted connection refused errors).
	if len(localModels) > 0 {
		fastStage = append(fastStage, targetSpec{
			label:    primary.label,
			url:      primary.url,
			model:    primary.model,
			provider: primary.provider,
			timeout:  22 * time.Second,
		})
	}

	// Pick 1 live OVH model (prefer fast chat models, rotating each call).
	if len(ovhModels) > 0 {
		m := pickPreferred(ovhModels, []string{"Mistral-Small-3.2-24B-Instruct-2506", "Qwen3.5-9B", "Meta-Llama-3_3-70B-Instruct", "Qwen3.6-27B"}, pick)
		fastStage = append(fastStage, targetSpec{
			label:   fmt.Sprintf("%s (%s)", m.ID, nonEmpty(m.Source, m.Provider)),
			url:     m.Endpoint,
			model:   m.ID,
			timeout: 25 * time.Second,
		})
	}

	// Pick 1 live Kilo Gateway model (prefer kilo-auto/free or super-vl).
	var firstKiloID string
	if len(kiloModels) > 0 {
		m := pickPreferred(kiloModels, []string{"kilo-auto/free", "nvidia/nemotron-3.5-super-vl:free", "nvidia/nemotron-3-nano-omni-30b-a3b-reasoning:free"}, pick)
		firstKiloID = m.ID
		fastStage = append(fastStage, targetSpec{
			label:   fmt.Sprintf("%s (%s)", m.ID, nonEmpty(m.Source, m.Provider)),
			url:     m.Endpoint,
			model:   m.ID,
			timeout: 28 * time.Second,
		})
	}

	if len(fastStage) == 0 {
		fastStage = append(fastStage, primary)
	}

	gen, stage1Errs := c.raceTargets(ctx, fastStage, systemPrompt, userPrompt, topic)
	if gen != nil {
		return gen, nil
	}

	// Stage 2: Try a backup opencode-unlimited-proxy model, a different live Kilo model, + 1 low-queue AI Horde model.
	backupStage := make([]targetSpec, 0, 4)
	for _, m := range openCodeModels {
		if m.ID == firstOpenCodeID {
			continue
		}
		backupStage = append(backupStage, targetSpec{
			label:   fmt.Sprintf("%s (%s)", m.ID, nonEmpty(m.Source, m.Provider)),
			url:     m.Endpoint,
			model:   m.ID,
			apiKey:  m.APIKey,
			timeout: 30 * time.Second,
		})
		break
	}
	for _, m := range kiloModels {
		if m.ID == firstKiloID {
			continue
		}
		if strings.Contains(m.ID, "nemotron-3.5-super-vl") || strings.Contains(m.ID, "nemotron-3-nano") || m.ID == "kilo-auto/free" || m.ID == "openrouter/free" {
			backupStage = append(backupStage, targetSpec{
				label:   fmt.Sprintf("%s (%s)", m.ID, nonEmpty(m.Source, m.Provider)),
				url:     m.Endpoint,
				model:   m.ID,
				timeout: 30 * time.Second,
			})
			if len(backupStage) >= 3 {
				break
			}
		}
	}
	if len(hordeModels) > 0 {
		hm := pickAIHordeModel(hordeModels, pick)
		backupStage = append(backupStage, targetSpec{
			label:   fmt.Sprintf("%s (%s)", hm.ID, nonEmpty(hm.Source, hm.Provider)),
			url:     hm.Endpoint,
			model:   hm.ID,
			timeout: 35 * time.Second,
		})
	}

	if len(backupStage) > 0 {
		gen, stage2Errs := c.raceTargets(ctx, backupStage, systemPrompt, userPrompt, topic)
		if gen != nil {
			return gen, nil
		}
		stage1Errs = append(stage1Errs, stage2Errs...)
	}

	return nil, fmt.Errorf("all keyless endpoints failed or rate-limited (%s). Tip: start local g4f on port 1337 or set GLM_API_KEY", strings.Join(stage1Errs, " | "))
}

func pickPreferred(models []ModelInfo, preferred []string, seed uint64) ModelInfo {
	avail := make([]ModelInfo, 0, len(preferred))
	for _, want := range preferred {
		for _, m := range models {
			if m.ID == want {
				avail = append(avail, m)
				break
			}
		}
	}
	if len(avail) > 0 {
		return avail[seed%uint64(len(avail))]
	}
	return models[seed%uint64(len(models))]
}

func pickAIHordeModel(models []ModelInfo, seed uint64) ModelInfo {
	good := make([]ModelInfo, 0, len(models))
	for _, m := range models {
		low := strings.ToLower(m.ID)
		if strings.Contains(low, "debug-") || strings.Contains(low, "0.6b") || strings.Contains(low, "1.7b") {
			continue
		}
		good = append(good, m)
	}
	if len(good) > 0 {
		return good[seed%uint64(len(good))]
	}
	return models[seed%uint64(len(models))]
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
