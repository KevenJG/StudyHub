package quiz

import "studyhub/internal/ai"

// ModelInfo describes a dynamically discovered model available for quiz generation.
type ModelInfo = ai.ModelInfo

// ModelCatalog holds the cached dynamic model list and metadata.
type ModelCatalog = ai.ModelCatalog

// ModelRegistry dynamically fetches and caches free/configured models from live endpoints.
type ModelRegistry = ai.ModelRegistry

// NewModelRegistry creates a registry with a 5-minute cache TTL.
func NewModelRegistry(glmAPIURL, glmAPIKey, glmModel, glmProvider string) *ModelRegistry {
	return ai.NewModelRegistry(glmAPIURL, glmAPIKey, glmModel, glmProvider)
}

// InferBrand maps a model ID to a human-readable brand name for filtering.
func InferBrand(modelID string) string {
	return ai.InferBrand(modelID)
}
