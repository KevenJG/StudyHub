package main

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

// AIModel represents one model discovered from a live OpenAI-compatible source.
type AIModel struct {
	ID       string `json:"id"`
	Source   string `json:"source"`
	Endpoint string `json:"-"`
	APIKey   string `json:"-"`
}

type aiSourceConfig struct {
	name      string
	modelsURL string
	chatURL   string
	apiKey    string
	timeout   time.Duration
}

var (
	aiHTTP      = &http.Client{Timeout: 45 * time.Second}
	modelsMu    sync.Mutex
	cachedAt    time.Time
	cachedList  []AIModel
	cachedSrcs  []string
)

func configuredSources() []aiSourceConfig {
	ocChat := getEnv("OPENCODE_PROXY_URL", "http://127.0.0.1:8080/v1/chat/completions")
	ocKey := getEnv("OPENCODE_PROXY_KEY", "local-test-key")
	g4fChat := getEnv("GLM_API_URL", "http://localhost:1337/v1/chat/completions")
	g4fKey := getEnv("GLM_API_KEY", "")

	return []aiSourceConfig{
		{
			name:      "opencode-unlimited-proxy",
			modelsURL: strings.TrimSuffix(ocChat, "/chat/completions") + "/models",
			chatURL:   ocChat,
			apiKey:    ocKey,
			timeout:   2 * time.Second,
		},
		{
			name:      "g4f (local)",
			modelsURL: strings.TrimSuffix(g4fChat, "/chat/completions") + "/models",
			chatURL:   g4fChat,
			apiKey:    g4fKey,
			timeout:   2 * time.Second,
		},
		{
			name:      "Kilo Gateway",
			modelsURL: "https://api.kilo.ai/api/gateway/models",
			chatURL:   "https://api.kilo.ai/api/gateway/chat/completions",
			timeout:   6 * time.Second,
		},
		{
			name:      "OVH AI Endpoints",
			modelsURL: "https://oai.endpoints.kepler.ai.cloud.ovh.net/v1/models",
			chatURL:   "https://oai.endpoints.kepler.ai.cloud.ovh.net/v1/chat/completions",
			timeout:   6 * time.Second,
		},
	}
}

// getModels fetches live models from all reachable sources (cached for 5 minutes).
func getModels(force bool) ([]AIModel, []string) {
	modelsMu.Lock()
	if !force && len(cachedList) > 0 && time.Since(cachedAt) < 5*time.Minute {
		list, srcs := cachedList, cachedSrcs
		modelsMu.Unlock()
		return list, srcs
	}
	modelsMu.Unlock()

	var all []AIModel
	var srcs []string

	for _, src := range configuredSources() {
		ids := fetchModelIDs(src)
		if len(ids) == 0 {
			continue
		}
		srcs = append(srcs, src.name)
		for _, id := range ids {
			all = append(all, AIModel{
				ID:       id,
				Source:   src.name,
				Endpoint: src.chatURL,
				APIKey:   src.apiKey,
			})
		}
	}

	modelsMu.Lock()
	cachedList = all
	cachedSrcs = srcs
	cachedAt = time.Now()
	modelsMu.Unlock()
	return all, srcs
}

func fetchModelIDs(src aiSourceConfig) []string {
	ctx, cancel := context.WithTimeout(context.Background(), src.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.modelsURL, nil)
	if err != nil {
		return nil
	}
	if src.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+src.apiKey)
	}
	resp, err := aiHTTP.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload) != nil {
		return nil
	}

	var ids []string
	for _, item := range payload.Data {
		id := strings.TrimSpace(item.ID)
		low := strings.ToLower(id)
		if id == "" {
			continue
		}
		if src.name == "Kilo Gateway" && (!strings.Contains(low, "free") || strings.Contains(low, "toolcall")) {
			continue
		}
		if src.name == "OVH AI Endpoints" && (strings.Contains(low, "embed") || strings.Contains(low, "whisper") || strings.Contains(low, "guard") || strings.Contains(low, "bge-")) {
			continue
		}
		ids = append(ids, id)
		if len(ids) >= 25 {
			break
		}
	}
	return ids
}

func apiListModels(w http.ResponseWriter, r *http.Request, s Session) {
	force := r.URL.Query().Get("refresh") == "true"
	models, sources := getModels(force)
	writeJSON(w, http.StatusOK, map[string]any{
		"models":  models,
		"sources": sources,
	})
}

// callAIJSON sends a system + user prompt and returns the extracted JSON object + model label.
// If source/model is empty or "auto", it tries one live model from each reachable source in order.
func callAIJSON(ctx context.Context, systemPrompt, userPrompt, wantSource, wantModel string) (string, []byte, error) {
	models, _ := getModels(false)
	wantSource = strings.TrimSpace(wantSource)
	wantModel = strings.TrimSpace(wantModel)

	var candidates []AIModel

	// 1. Exact model selected by user
	if wantModel != "" && wantModel != "auto" {
		for _, m := range models {
			if m.ID == wantModel && (wantSource == "" || m.Source == wantSource) {
				candidates = append(candidates, m)
				break
			}
		}
		if len(candidates) == 0 {
			return "", nil, fmt.Errorf("selected model %q is not available", wantModel)
		}
	} else {
		// 2. Auto mode: pick up to 1 model per source (or up to 3 from a chosen source)
		seenSource := map[string]bool{}
		for _, m := range models {
			if wantSource != "" && m.Source != wantSource {
				continue
			}
			if wantSource == "" && seenSource[m.Source] {
				continue
			}
			seenSource[m.Source] = true
			candidates = append(candidates, m)
			if len(candidates) >= 4 {
				break
			}
		}
	}

	if len(candidates) == 0 {
		return "", nil, fmt.Errorf("no AI models available; check your internet connection or local proxy")
	}

	var errs []string
	for _, m := range candidates {
		raw, err := postChat(ctx, m, systemPrompt, userPrompt)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s (%s): %v", m.ID, m.Source, err))
			continue
		}
		clean := extractJSON(raw)
		if json.Valid([]byte(clean)) {
			return fmt.Sprintf("%s (%s)", m.ID, m.Source), []byte(clean), nil
		}
		errs = append(errs, fmt.Sprintf("%s (%s): invalid JSON", m.ID, m.Source))
	}
	return "", nil, fmt.Errorf("all AI models failed: %s", strings.Join(errs, " | "))
}

func postChat(ctx context.Context, m AIModel, systemPrompt, userPrompt string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	body, _ := json.Marshal(map[string]any{
		"model":       m.ID,
		"temperature": 0.4,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": userPrompt},
		},
	})

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, m.Endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if m.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+m.APIKey)
	}

	resp, err := aiHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBytes, &out); err != nil {
		return "", err
	}
	if len(out.Choices) == 0 || strings.TrimSpace(out.Choices[0].Message.Content) == "" {
		return "", fmt.Errorf("empty response")
	}
	return out.Choices[0].Message.Content, nil
}

func extractJSON(s string) string {
	if i := strings.LastIndex(s, "</think>"); i != -1 {
		s = s[i+len("</think>"):]
	}
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return strings.TrimSpace(s)
}
