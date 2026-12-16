package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadFromValidation(t *testing.T) {
	baseEnv := map[string]string{
		"BASE_URL":   "https://api.example.com",
		"MODEL_NAME": "gpt-4o",
		"AUTH_TOKEN": "Bearer my-token",
		"API_KEY":    "Bearer sk-123",
	}
	getenv := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	cfg, err := loadFrom(getenv(baseEnv))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.BaseURL != "https://api.example.com/v1" {
		t.Fatalf("expected auto /v1, got %q", cfg.BaseURL)
	}
	if cfg.AuthToken != "my-token" || cfg.APIKey != "sk-123" {
		t.Fatalf("expected Bearer prefix trimmed, got auth=%q api=%q", cfg.AuthToken, cfg.APIKey)
	}
	if cfg.ComposeModelName != "gpt-4o" || cfg.VisionModelName != "gpt-4o" {
		t.Fatalf("expected per-feature models to default to MODEL_NAME")
	}

	if got := NormalizeBaseURL("https://relay.test/v1/chat/completions/"); got != "https://relay.test/v1" {
		t.Fatalf("NormalizeBaseURL did not strip /chat/completions: got %q", got)
	}

	noAuth := map[string]string{"BASE_URL": "https://api.example.com/v1", "MODEL_NAME": "m"}
	if _, err := loadFrom(getenv(noAuth)); err == nil {
		t.Fatalf("expected error when AUTH_TOKEN is missing")
	}
	noAuth["ALLOW_UNAUTHENTICATED"] = "true"
	if _, err := loadFrom(getenv(noAuth)); err != nil {
		t.Fatalf("expected success when ALLOW_UNAUTHENTICATED=true: %v", err)
	}
}

func TestReadDotEnvAndOSPrecedence(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	content := "# comment\nBASE_URL=https://from-file.test/v1\nMODEL_NAME=\"file-model\"\nAUTH_TOKEN='file-token'\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MODEL_NAME", "os-override-model")
	cfg, err := Load(envPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.BaseURL != "https://from-file.test/v1" {
		t.Fatalf("expected BASE_URL from file, got %q", cfg.BaseURL)
	}
	if cfg.ModelName != "os-override-model" {
		t.Fatalf("expected OS env MODEL_NAME to override .env, got %q", cfg.ModelName)
	}
	if cfg.AuthToken != "file-token" {
		t.Fatalf("expected quoted AUTH_TOKEN trimmed, got %q", cfg.AuthToken)
	}
}
