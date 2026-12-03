package config

import (
	"os"
	"strings"
)

// Config holds runtime configuration loaded from environment variables.
type Config struct {
	Port         string
	DBPath       string
	GLMAPIURL    string
	GLMAPIKey    string
	GLMModel     string
	GLMProvider  string
	CookieSecure bool
}

// Load returns configuration with sensible local development defaults.
func Load() Config {
	return Config{
		Port:         getEnv("PORT", "8090"),
		DBPath:       getEnv("DB_PATH", "studyhub.db"),
		GLMAPIURL:    getEnv("GLM_API_URL", "http://localhost:1337/v1/chat/completions"),
		GLMAPIKey:    os.Getenv("GLM_API_KEY"),
		GLMModel:     getEnv("GLM_MODEL", "GLM-5.3-Flash"),
		GLMProvider:  getEnv("GLM_PROVIDER", "GLM"),
		CookieSecure: strings.EqualFold(os.Getenv("COOKIE_SECURE"), "true"),
	}
}

func getEnv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
