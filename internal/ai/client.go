package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Client calls an OpenAI-compatible GLM endpoint (e.g., g4f api --port 1337 with GLM-5.3-Flash)
// and races fast keyless fallbacks or routes to a dynamically discovered model when running without an API key.
type Client struct {
	APIURL          string
	APIKey          string
	Model           string
	Provider        string
	DisableFallback bool
	HTTPClient      *http.Client
	Registry        *ModelRegistry
	rr              atomic.Uint64
}

// NewClient creates an AI Client with safe timeouts and a live ModelRegistry.
func NewClient(apiURL, apiKey, model, provider string) *Client {
	return &Client{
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
func (c *Client) SetOpenCodeProxy(proxyURL, apiKey string) {
	if c.Registry != nil {
		c.Registry.SetOpenCodeProxy(proxyURL, apiKey)
	}
}

type targetSpec struct {
	label    string
	url      string
	model    string
	provider string
	apiKey   string
	timeout  time.Duration
}

// CompleteJSON sends a system+user prompt using default auto routing.
func (c *Client) CompleteJSON(ctx context.Context, systemPrompt, userPrompt string, temperature float64, validate func(jsonBytes []byte) error) (string, []byte, error) {
	return c.CompleteJSONWithOptions(ctx, systemPrompt, userPrompt, temperature, "auto", "", "", validate)
}

// CompleteJSONWithOptions supports explicit model selection, source/brand filtering, or fast auto racing.
func (c *Client) CompleteJSONWithOptions(
	ctx context.Context,
	systemPrompt, userPrompt string,
	temperature float64,
	modelID, source, brand string,
	validate func(jsonBytes []byte) error,
) (string, []byte, error) {
	primary := targetSpec{
		label:    fmt.Sprintf("%s (%s)", c.Model, nonEmpty(c.Provider, "direct")),
		url:      c.APIURL,
		model:    c.Model,
		provider: c.Provider,
		apiKey:   c.APIKey,
		timeout:  18 * time.Second,
	}

	modelID = strings.TrimSpace(modelID)
	source = strings.TrimSpace(source)
	brand = strings.TrimSpace(brand)

	// Explicit model selection always wins, even when a configured API key is
	// set: the dynamic catalog exposes live third-party endpoints such as the
	// local opencode-unlimited-proxy.
	if !c.DisableFallback && modelID != "" && !strings.EqualFold(modelID, "auto") && c.Registry != nil {
		if mi, ok := c.Registry.ResolveModel(ctx, source, modelID); ok {
			tgt := targetSpec{
				label:    fmt.Sprintf("%s (%s)", mi.ID, nonEmpty(mi.Source, mi.Provider)),
				url:      mi.Endpoint,
				model:    mi.ID,
				provider: mi.G4FProv,
				apiKey:   mi.APIKey,
				timeout:  55 * time.Second,
			}
			raw, err := c.tryTarget(ctx, tgt, systemPrompt, userPrompt, temperature, validate)
			if err != nil {
				return "", nil, fmt.Errorf("%s failed (%w) - upstream may be slow or rate-limited; switch Model to Auto or pick another model", tgt.label, err)
			}
			return tgt.label, raw, nil
		}
		// Custom deployments may accept model names the catalog does not list;
		// let the configured endpoint try them before giving up.
		if strings.TrimSpace(c.APIKey) == "" {
			return "", nil, fmt.Errorf("selected model %q is no longer available; refresh models and try again", modelID)
		}
		primary.model = modelID
		primary.label = fmt.Sprintf("%s (%s)", modelID, nonEmpty(c.Provider, "direct"))
	}

	if strings.TrimSpace(c.APIKey) != "" || c.DisableFallback {
		raw, err := c.tryTarget(ctx, primary, systemPrompt, userPrompt, temperature, validate)
		if err != nil {
			return "", nil, err
		}
		return primary.label, raw, nil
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
			return "", nil, fmt.Errorf("no live models match source=%q brand=%q", source, brand)
		}
		winner, raw, errs := c.raceTargets(ctx, filtered, systemPrompt, userPrompt, temperature, validate)
		if winner != "" {
			return winner, raw, nil
		}
		return "", nil, fmt.Errorf("all matching models failed (%s)", strings.Join(errs, " | "))
	}

	// Build Stage 1 and Stage 2 dynamically from the live catalog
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
			timeout: 45 * time.Second,
		})
	}

	if len(localModels) > 0 {
		fastStage = append(fastStage, targetSpec{
			label:    primary.label,
			url:      primary.url,
			model:    primary.model,
			provider: primary.provider,
			timeout:  22 * time.Second,
		})
	}

	if len(ovhModels) > 0 {
		m := pickPreferred(ovhModels, []string{"Mistral-Small-3.2-24B-Instruct-2506", "Qwen3.5-9B", "Meta-Llama-3_3-70B-Instruct", "Qwen3.6-27B"}, pick)
		fastStage = append(fastStage, targetSpec{
			label:   fmt.Sprintf("%s (%s)", m.ID, nonEmpty(m.Source, m.Provider)),
			url:     m.Endpoint,
			model:   m.ID,
			timeout: 25 * time.Second,
		})
	}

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

	winner, raw, stage1Errs := c.raceTargets(ctx, fastStage, systemPrompt, userPrompt, temperature, validate)
	if winner != "" {
		return winner, raw, nil
	}

	backupStage := make([]targetSpec, 0, 6)
	proxyBackups := 0
	for _, m := range openCodeModels {
		if m.ID == firstOpenCodeID {
			continue
		}
		backupStage = append(backupStage, targetSpec{
			label:   fmt.Sprintf("%s (%s)", m.ID, nonEmpty(m.Source, m.Provider)),
			url:     m.Endpoint,
			model:   m.ID,
			apiKey:  m.APIKey,
			timeout: 45 * time.Second,
		})
		proxyBackups++
		// The free proxy rotates across many upstream models; racing a few of
		// them is far more reliable than giving up after a single 429/timeout.
		if proxyBackups >= 3 {
			break
		}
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
		winner, raw, stage2Errs := c.raceTargets(ctx, backupStage, systemPrompt, userPrompt, temperature, validate)
		if winner != "" {
			return winner, raw, nil
		}
		stage1Errs = append(stage1Errs, stage2Errs...)
	}

	return "", nil, fmt.Errorf("all keyless endpoints failed or rate-limited (%s). Tip: start local g4f on port 1337 or set GLM_API_KEY", strings.Join(stage1Errs, " | "))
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

func (c *Client) raceTargets(ctx context.Context, targets []targetSpec, systemPrompt, userPrompt string, temperature float64, validate func([]byte) error) (string, []byte, []string) {
	raceCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type raceResult struct {
		winner string
		raw    []byte
		err    string
	}

	results := make(chan raceResult, len(targets))
	var wg sync.WaitGroup
	for _, tgt := range targets {
		wg.Add(1)
		go func(t targetSpec) {
			defer wg.Done()
			raw, err := c.tryTarget(raceCtx, t, systemPrompt, userPrompt, temperature, validate)
			if err == nil {
				results <- raceResult{winner: t.label, raw: raw}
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
		if res.winner != "" {
			return res.winner, res.raw, nil
		}
		if res.err != "" {
			errs = append(errs, res.err)
		}
	}
	return "", nil, errs
}

func (c *Client) tryTarget(ctx context.Context, tgt targetSpec, systemPrompt, userPrompt string, temperature float64, validate func([]byte) error) ([]byte, error) {
	messages := []map[string]string{
		{"role": "system", "content": systemPrompt},
		{"role": "user", "content": userPrompt},
	}

	timeout := tgt.timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		rawContent, err := c.chatWithRetry(ctx, tgt, messages, temperature, timeout)
		if err != nil {
			return nil, err
		}

		content := []byte(ExtractJSONObject(rawContent))
		if err := validate(content); err == nil {
			return content, nil
		} else {
			preview := strings.TrimSpace(rawContent)
			if len(preview) > 120 {
				preview = preview[:120] + "..."
			}
			lastErr = fmt.Errorf("invalid AI response: %w (raw: %q)", err, preview)
		}

		messages = append(messages,
			map[string]string{"role": "assistant", "content": rawContent},
			map[string]string{"role": "user", "content": "Your response was not valid JSON. Output ONLY the raw JSON object matching the schema, starting with { and ending with }."},
		)
	}
	return nil, lastErr
}

// httpStatusError captures a non-2xx response so callers can decide whether a
// retry is worthwhile (e.g. 429 rate limits and transient 5xx errors).
type httpStatusError struct {
	Status int
	Body   string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Body)
}

func isRetryable(err error) bool {
	var se *httpStatusError
	if errors.As(err, &se) {
		switch se.Status {
		case http.StatusTooManyRequests,
			http.StatusInternalServerError,
			http.StatusBadGateway,
			http.StatusServiceUnavailable,
			http.StatusGatewayTimeout:
			return true
		}
	}
	return false
}

// chatWithRetry performs one bounded request, retrying once with a short
// backoff when the upstream is rate-limited or transiently unavailable. Both
// attempts share the same deadline so a slow target never exceeds its budget.
func (c *Client) chatWithRetry(ctx context.Context, tgt targetSpec, messages []map[string]string, temperature float64, timeout time.Duration) (string, error) {
	deadlineCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		raw, err := c.callChat(deadlineCtx, tgt, messages, temperature)
		if err == nil {
			return raw, nil
		}
		lastErr = err
		if attempt == 0 && isRetryable(err) {
			select {
			case <-deadlineCtx.Done():
				return "", deadlineCtx.Err()
			case <-time.After(1500 * time.Millisecond):
			}
			continue
		}
		break
	}
	return "", lastErr
}

func (c *Client) callChat(ctx context.Context, tgt targetSpec, messages []map[string]string, temperature float64) (string, error) {
	reqBody := map[string]any{
		"model":       tgt.model,
		"messages":    messages,
		"temperature": temperature,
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

	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("request failed (%s): %w", tgt.url, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &httpStatusError{Status: resp.StatusCode, Body: strings.TrimSpace(string(respBytes))}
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

// ExtractJSONObject strips thinking tags and markdown fences and slices the outermost JSON object.
func ExtractJSONObject(s string) string {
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

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}
