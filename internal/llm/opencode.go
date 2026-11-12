package llm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type openCodeConfig struct {
	Model    string `json:"model"`
	Provider map[string]struct {
		Options struct {
			BaseURL string `json:"baseURL"`
			APIKey  string `json:"apiKey"`
		} `json:"options"`
	} `json:"provider"`
}

func FromEnvironmentOrOpenCode() (*Extractor, error) {
	explicit, err := FromEnv()
	if err != nil || explicit != nil {
		return explicit, err
	}
	return FromOpenCode()
}

func FromOpenCode() (*Extractor, error) {
	for _, path := range openCodeConfigPaths() {
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("llm: read OpenCode config: %w", err)
		}
		var config openCodeConfig
		if err := json.Unmarshal(data, &config); err != nil {
			return nil, fmt.Errorf("llm: parse OpenCode config: %w", err)
		}
		providerID, modelID, ok := strings.Cut(strings.TrimSpace(config.Model), "/")
		if !ok || providerID == "" || modelID == "" {
			return nil, fmt.Errorf("llm: OpenCode model must be provider/model")
		}
		provider, ok := config.Provider[providerID]
		if !ok {
			return nil, fmt.Errorf("llm: OpenCode provider %q is not configured", providerID)
		}
		baseURL := strings.TrimSpace(provider.Options.BaseURL)
		apiKey := strings.TrimSpace(provider.Options.APIKey)
		if baseURL == "" || apiKey == "" {
			return nil, fmt.Errorf("llm: OpenCode provider %q has no baseURL or apiKey", providerID)
		}
		timeout := 45 * time.Second
		if raw := strings.TrimSpace(os.Getenv("MEMORY_LLM_TIMEOUT_SECONDS")); raw != "" {
			seconds, err := strconv.Atoi(raw)
			if err != nil || seconds <= 0 {
				return nil, fmt.Errorf("llm: invalid MEMORY_LLM_TIMEOUT_SECONDS")
			}
			timeout = time.Duration(seconds) * time.Second
		}
		always := true
		if raw := strings.TrimSpace(os.Getenv("MEMORY_LLM_ALWAYS")); raw != "" {
			always, _ = strconv.ParseBool(raw)
		}
		return &Extractor{
			config: Config{BaseURL: baseURL, APIKey: apiKey, Model: modelID, Timeout: timeout, Always: always},
			client: &http.Client{Timeout: timeout},
		}, nil
	}
	return nil, nil
}

func openCodeConfigPaths() []string {
	paths := make([]string, 0, 4)
	if path := strings.TrimSpace(os.Getenv("OPENCODE_CONFIG")); path != "" {
		paths = append(paths, path)
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		paths = append(paths, filepath.Join(xdg, "opencode", "opencode.json"))
	}
	home, err := os.UserHomeDir()
	if err == nil {
		paths = append(paths,
			filepath.Join(home, ".config", "opencode", "opencode.json"),
			filepath.Join(home, ".opencode-v1", "config", "opencode", "opencode.json"),
		)
	}
	return paths
}
