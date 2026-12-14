package ai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// ModelInfo describes a dynamically discovered model available for AI generation.
type ModelInfo struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Brand    string `json:"brand"`
	Source   string `json:"source"`
	Provider string `json:"provider"`
	Endpoint string `json:"-"` // never exposed/accepted from client (SSRF-safe)
	APIKey   string `json:"-"` // per-source bearer key, never exposed to client
	G4FProv  string `json:"-"`
}

// ModelCatalog holds the cached dynamic model list and metadata.
type ModelCatalog struct {
	Models    []ModelInfo `json:"models"`
	Brands    []string    `json:"brands"`
	Sources   []string    `json:"sources"`
	Providers []string    `json:"providers"`
	UpdatedAt string      `json:"updated_at"`
}

// ModelRegistry dynamically fetches and caches free/configured models from live endpoints.
type ModelRegistry struct {
	GLMAPIURL        string
	GLMAPIKey        string
	GLMModel         string
	GLMProvider      string
	OpenCodeProxyURL string
	OpenCodeProxyKey string
	HTTPClient       *http.Client
	TTL              time.Duration

	mu        sync.RWMutex
	cached    *ModelCatalog
	fetchedAt time.Time
}

// NewModelRegistry creates a registry with a 5-minute cache TTL.
func NewModelRegistry(glmAPIURL, glmAPIKey, glmModel, glmProvider string) *ModelRegistry {
	return &ModelRegistry{
		GLMAPIURL:        glmAPIURL,
		GLMAPIKey:        glmAPIKey,
		GLMModel:         glmModel,
		GLMProvider:      glmProvider,
		OpenCodeProxyURL: "http://127.0.0.1:8080/v1/chat/completions",
		OpenCodeProxyKey: "local-test-key",
		HTTPClient:       &http.Client{Timeout: 8 * time.Second},
		TTL:              5 * time.Minute,
	}
}

// SetOpenCodeProxy configures the local opencode-unlimited-proxy endpoint and bearer key.
func (r *ModelRegistry) SetOpenCodeProxy(proxyURL, apiKey string) {
	r.mu.Lock()
	r.OpenCodeProxyURL = strings.TrimSpace(proxyURL)
	r.OpenCodeProxyKey = strings.TrimSpace(apiKey)
	r.cached = nil
	r.mu.Unlock()
}

// SeedCatalog populates the cache directly (used by unit tests to avoid live network calls).
func (r *ModelRegistry) SeedCatalog(cat *ModelCatalog) {
	r.mu.Lock()
	r.cached = cat
	r.fetchedAt = time.Now()
	r.mu.Unlock()
}

// GetCatalog returns cached models or refreshes them if expired or force=true.
func (r *ModelRegistry) GetCatalog(ctx context.Context, force bool) *ModelCatalog {
	if !force {
		r.mu.RLock()
		if r.cached != nil && time.Since(r.fetchedAt) < r.TTL {
			c := r.cached
			r.mu.RUnlock()
			return c
		}
		r.mu.RUnlock()
	}

	fresh := r.fetchAll(ctx)
	r.mu.Lock()
	r.cached = fresh
	r.fetchedAt = time.Now()
	r.mu.Unlock()
	return fresh
}

// ResolveModel looks up an exact (source, modelID) from the live allowlisted catalog.
func (r *ModelRegistry) ResolveModel(ctx context.Context, source, modelID string) (ModelInfo, bool) {
	cat := r.GetCatalog(ctx, false)
	for _, m := range cat.Models {
		if m.ID == modelID && (source == "" || strings.EqualFold(m.Source, source) || strings.EqualFold(m.Provider, source)) {
			return m, true
		}
	}
	// Refresh once in case the model was just added upstream.
	cat = r.GetCatalog(ctx, true)
	for _, m := range cat.Models {
		if m.ID == modelID && (source == "" || strings.EqualFold(m.Source, source) || strings.EqualFold(m.Provider, source)) {
			return m, true
		}
	}
	return ModelInfo{}, false
}

func (r *ModelRegistry) fetchAll(ctx context.Context) *ModelCatalog {
	type res struct {
		models []ModelInfo
	}
	ch := make(chan res, 5)
	var wg sync.WaitGroup

	// 1. Kilo Gateway (:free models)
	wg.Add(1)
	go func() {
		defer wg.Done()
		ch <- res{models: r.fetchKiloModels(ctx)}
	}()

	// 2. OVH AI Endpoints (chat models)
	wg.Add(1)
	go func() {
		defer wg.Done()
		ch <- res{models: r.fetchOVHModels(ctx)}
	}()

	// 3. AI Horde (volunteer OpenAI-compatible cloud models, sorted by lowest queue)
	wg.Add(1)
	go func() {
		defer wg.Done()
		ch <- res{models: r.fetchAIHordeModels(ctx)}
	}()

	// 4. Configured GLM / local g4f endpoint
	wg.Add(1)
	go func() {
		defer wg.Done()
		ch <- res{models: r.fetchConfiguredModels(ctx)}
	}()

	// 5. Local opencode-unlimited-proxy endpoint
	wg.Add(1)
	go func() {
		defer wg.Done()
		ch <- res{models: r.FetchOpenCodeProxyModels(ctx)}
	}()

	go func() {
		wg.Wait()
		close(ch)
	}()

	seen := make(map[string]bool)
	models := make([]ModelInfo, 0, 64)
	brandSet := make(map[string]bool)
	sourceSet := make(map[string]bool)

	for item := range ch {
		for _, m := range item.models {
			if m.Source == "" {
				m.Source = m.Provider
			}
			if m.Provider == "" {
				m.Provider = m.Source
			}
			key := m.Source + "|" + m.ID
			if seen[key] {
				continue
			}
			seen[key] = true
			models = append(models, m)
			brandSet[m.Brand] = true
			sourceSet[m.Source] = true
		}
	}

	sort.Slice(models, func(i, j int) bool {
		if models[i].Source != models[j].Source {
			return models[i].Source < models[j].Source
		}
		if models[i].Brand != models[j].Brand {
			return models[i].Brand < models[j].Brand
		}
		return models[i].ID < models[j].ID
	})

	brands := make([]string, 0, len(brandSet))
	for b := range brandSet {
		brands = append(brands, b)
	}
	sort.Strings(brands)

	sources := make([]string, 0, len(sourceSet))
	for s := range sourceSet {
		sources = append(sources, s)
	}
	sort.Strings(sources)

	return &ModelCatalog{
		Models:    models,
		Brands:    brands,
		Sources:   sources,
		Providers: sources,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}
}

func (r *ModelRegistry) fetchKiloModels(ctx context.Context) []ModelInfo {
	ids, err := r.fetchModelIDs(ctx, "https://api.kilo.ai/api/gateway/models", "")
	if err != nil {
		return nil
	}
	out := make([]ModelInfo, 0)
	for _, id := range ids {
		low := strings.ToLower(id)
		if !strings.Contains(low, "free") {
			continue
		}
		// Skip toolcall-only model that rejects plain chat completions.
		if strings.Contains(low, "toolcall") {
			continue
		}
		out = append(out, ModelInfo{
			ID:       id,
			Name:     displayModelName(id),
			Brand:    InferBrand(id),
			Provider: "Kilo Gateway",
			Endpoint: "https://api.kilo.ai/api/gateway/chat/completions",
		})
	}
	return out
}

func (r *ModelRegistry) fetchOVHModels(ctx context.Context) []ModelInfo {
	ids, err := r.fetchModelIDs(ctx, "https://oai.endpoints.kepler.ai.cloud.ovh.net/v1/models", "")
	if err != nil {
		return nil
	}
	out := make([]ModelInfo, 0)
	for _, id := range ids {
		low := strings.ToLower(id)
		// Skip non-chat utility/guard/audio/embedding models.
		if strings.Contains(low, "guard") || strings.Contains(low, "embed") ||
			strings.Contains(low, "whisper") || strings.Contains(low, "translate") ||
			strings.Contains(low, "summarise") || strings.Contains(low, "tts") ||
			strings.Contains(low, "bge-") {
			continue
		}
		out = append(out, ModelInfo{
			ID:       id,
			Name:     displayModelName(id),
			Brand:    InferBrand(id),
			Provider: "OVH AI Endpoints",
			Endpoint: "https://oai.endpoints.kepler.ai.cloud.ovh.net/v1/chat/completions",
		})
	}
	return out
}

func (r *ModelRegistry) fetchAIHordeModels(ctx context.Context) []ModelInfo {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://oai.aihorde.net/v1/models", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", "StudyHub/1.0")
	resp, err := r.HTTPClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil
	}
	var payload struct {
		Data []struct {
			ID     string `json:"id"`
			XHorde struct {
				Workers int     `json:"workers"`
				Queued  float64 `json:"queued"`
			} `json:"x_horde"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil
	}
	sort.Slice(payload.Data, func(i, j int) bool {
		return payload.Data[i].XHorde.Queued < payload.Data[j].XHorde.Queued
	})
	out := make([]ModelInfo, 0, len(payload.Data))
	for _, item := range payload.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" || item.XHorde.Workers <= 0 {
			continue
		}
		out = append(out, ModelInfo{
			ID:       id,
			Name:     displayModelName(id),
			Brand:    InferBrand(id),
			Provider: "AI Horde",
			Endpoint: "https://oai.aihorde.net/v1/chat/completions",
		})
	}
	return out
}

func (r *ModelRegistry) fetchConfiguredModels(ctx context.Context) []ModelInfo {
	modelsURL := deriveModelsURL(r.GLMAPIURL)
	if modelsURL == "" {
		return nil
	}
	// Short timeout so an offline local g4f server never slows down model listing.
	shortCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	ids, err := r.fetchModelIDs(shortCtx, modelsURL, r.GLMAPIKey)
	if err != nil {
		return nil
	}

	provLabel := "g4f (local)"
	if strings.TrimSpace(r.GLMAPIKey) != "" {
		provLabel = "Configured API"
	}

	out := make([]ModelInfo, 0, len(ids)+1)
	if strings.TrimSpace(r.GLMModel) != "" {
		out = append(out, ModelInfo{
			ID:       r.GLMModel,
			Name:     displayModelName(r.GLMModel),
			Brand:    InferBrand(r.GLMModel),
			Source:   provLabel,
			Provider: provLabel,
			Endpoint: r.GLMAPIURL,
			APIKey:   r.GLMAPIKey,
			G4FProv:  r.GLMProvider,
		})
	}
	// Include up to 60 discovered models from the local/configured endpoint.
	limit := 60
	for _, id := range ids {
		if len(out) >= limit {
			break
		}
		out = append(out, ModelInfo{
			ID:       id,
			Name:     displayModelName(id),
			Brand:    InferBrand(id),
			Source:   provLabel,
			Provider: provLabel,
			Endpoint: r.GLMAPIURL,
			APIKey:   r.GLMAPIKey,
		})
	}
	return out
}

// FetchOpenCodeProxyModels discovers models from a local opencode-unlimited-proxy instance.
func (r *ModelRegistry) FetchOpenCodeProxyModels(ctx context.Context) []ModelInfo {
	r.mu.RLock()
	proxyURL := r.OpenCodeProxyURL
	apiKey := r.OpenCodeProxyKey
	r.mu.RUnlock()

	modelsURL := deriveModelsURL(proxyURL)
	if modelsURL == "" {
		return nil
	}
	// Short timeout so an offline local opencode-unlimited-proxy never slows down model listing.
	shortCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	ids, err := r.fetchModelIDs(shortCtx, modelsURL, apiKey)
	if err != nil || len(ids) == 0 {
		return nil
	}

	const sourceLabel = "opencode-unlimited-proxy"
	out := make([]ModelInfo, 0, len(ids))
	for _, id := range ids {
		out = append(out, ModelInfo{
			ID:       id,
			Name:     displayModelName(id),
			Brand:    InferBrand(id),
			Source:   sourceLabel,
			Provider: sourceLabel,
			Endpoint: proxyURL,
			APIKey:   apiKey,
		})
	}
	return out
}

func (r *ModelRegistry) fetchModelIDs(ctx context.Context, endpoint, apiKey string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "StudyHub/1.0")
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := r.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(payload.Data))
	for _, item := range payload.Data {
		id := strings.TrimSpace(item.ID)
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func deriveModelsURL(chatURL string) string {
	u, err := url.Parse(strings.TrimSpace(chatURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	p := strings.TrimSuffix(u.Path, "/chat/completions")
	if p == u.Path {
		p = strings.TrimSuffix(u.Path, "/")
	}
	u.Path = p + "/models"
	return u.String()
}

func displayModelName(id string) string {
	if idx := strings.IndexByte(id, '/'); idx != -1 && idx+1 < len(id) {
		return id[idx+1:]
	}
	return id
}

// InferBrand maps a model ID to a human-readable brand name for filtering.
func InferBrand(modelID string) string {
	low := strings.ToLower(modelID)
	switch {
	case strings.Contains(low, "openai") || strings.Contains(low, "gpt-") || strings.HasPrefix(low, "o1") || strings.HasPrefix(low, "o3") || strings.HasPrefix(low, "o4"):
		return "OpenAI"
	case strings.Contains(low, "gemini") || strings.Contains(low, "gemma") || strings.HasPrefix(low, "google/"):
		return "Google"
	case strings.Contains(low, "claude") || strings.HasPrefix(low, "anthropic/"):
		return "Anthropic"
	case strings.Contains(low, "glm") || strings.HasPrefix(low, "z-ai/") || strings.Contains(low, "zhipu"):
		return "Z.ai (GLM)"
	case strings.Contains(low, "qwen") || strings.Contains(low, "qwq"):
		return "Qwen"
	case strings.Contains(low, "deepseek"):
		return "DeepSeek"
	case strings.Contains(low, "nvidia/") || strings.Contains(low, "nemotron"):
		return "NVIDIA"
	case strings.Contains(low, "mistral") || strings.Contains(low, "codestral") || strings.Contains(low, "devstral") || strings.Contains(low, "ministral") || strings.Contains(low, "voxtral"):
		return "Mistral"
	case strings.Contains(low, "llama") || strings.HasPrefix(low, "meta/") || strings.Contains(low, "muse"):
		return "Meta"
	case strings.Contains(low, "kimi") || strings.Contains(low, "moonshot"):
		return "Moonshot"
	case strings.Contains(low, "baidu/") || strings.Contains(low, "ernie"):
		return "Baidu"
	case strings.HasPrefix(low, "kilo-auto") || strings.HasPrefix(low, "openrouter"):
		return "Router"
	case strings.Contains(low, "liquid/") || strings.Contains(low, "lfm"):
		return "Liquid"
	case strings.Contains(low, "recursive/") || strings.Contains(low, "flint"):
		return "Recursive"
	case strings.Contains(low, "particle"):
		return "Particle"
	case strings.Contains(low, "mimo"):
		return "Xiaomi"
	default:
		return "Other"
	}
}
