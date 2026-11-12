package llm

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFromOpenCodeConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.json")
	config := `{
  "model": "volcengine-coding-plan/deepseek-chat",
  "provider": {
    "volcengine-coding-plan": {
      "options": {"baseURL": "https://example.test/v3", "apiKey": "secret-key"}
    }
  }
}`
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENCODE_CONFIG", path)
	t.Setenv("MEMORY_LLM_BASE_URL", "")
	t.Setenv("MEMORY_LLM_API_KEY", "")
	t.Setenv("MEMORY_LLM_MODEL", "")
	t.Setenv("MEMORY_LLM_ALWAYS", "true")
	extractor, err := FromEnvironmentOrOpenCode()
	if err != nil {
		t.Fatalf("FromEnvironmentOrOpenCode: %v", err)
	}
	if extractor == nil {
		t.Fatal("extractor is nil")
	}
	if extractor.config.BaseURL != "https://example.test/v3" {
		t.Errorf("baseURL = %q", extractor.config.BaseURL)
	}
	if extractor.config.Model != "deepseek-chat" {
		t.Errorf("model = %q", extractor.config.Model)
	}
	if extractor.config.APIKey != "secret-key" {
		t.Errorf("api key was not loaded")
	}
	if !extractor.Always() {
		t.Error("Always = false")
	}
	if extractor.config.Timeout != 45*time.Second {
		t.Errorf("timeout = %v", extractor.config.Timeout)
	}
}
