// Package ai talks to the configured chat model: GitHub Models, OpenAI, or any
// OpenAI-compatible server (Ollama, LM Studio, vLLM, LiteLLM, a home proxy, ...).
package ai

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	openai "github.com/sashabaranov/go-openai"
)

const (
	ProviderGitHub           = "github"
	ProviderOpenAI           = "openai"
	ProviderOpenAICompatible = "openai_compatible"

	githubBaseURL = "https://models.github.ai/inference"

	// RequestTimeout bounds one model call. Self-hosted servers can queue requests and are
	// slow, so this is generous; nginx allows the same.
	RequestTimeout = 5 * time.Minute
)

// ErrNotConfigured is returned when the settings do not allow any AI call.
var ErrNotConfigured = errors.New("AI is not configured. Set it up in Settings.")

// Config is the AI part of the settings.
type Config struct {
	Provider string
	APIKey   string
	Model    string
	BaseURL  string
}

// Model is one entry of the model picker.
type Model struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Publisher string `json:"publisher"`
}

func setting(db *sql.DB, key string) string {
	var v string
	db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	return strings.TrimSpace(v)
}

// LoadConfig reads the AI settings and checks that they are usable.
func LoadConfig(db *sql.DB) (Config, error) {
	cfg := Config{
		Provider: setting(db, "ai_provider"),
		APIKey:   setting(db, "openai_api_key"),
		Model:    setting(db, "ai_model"),
		BaseURL:  strings.TrimRight(setting(db, "ai_base_url"), "/"),
	}
	if cfg.Provider == "" {
		cfg.Provider = ProviderGitHub
	}
	switch cfg.Provider {
	case ProviderOpenAICompatible:
		if cfg.BaseURL == "" {
			return cfg, fmt.Errorf("AI server address is not set. Set it in Settings.")
		}
		if cfg.Model == "" {
			return cfg, fmt.Errorf("AI model is not set. Choose one in Settings.")
		}
	case ProviderOpenAI:
		if cfg.APIKey == "" {
			return cfg, ErrNotConfigured
		}
		if cfg.Model == "" {
			cfg.Model = "gpt-4o-mini"
		}
	default:
		cfg.Provider = ProviderGitHub
		if cfg.APIKey == "" {
			return cfg, ErrNotConfigured
		}
		if cfg.Model == "" {
			cfg.Model = "openai/gpt-4o-mini"
		}
		if !strings.Contains(cfg.Model, "/") {
			cfg.Model = "openai/" + cfg.Model
		}
	}
	return cfg, nil
}

func (c Config) client() *openai.Client {
	oc := openai.DefaultConfig(c.APIKey)
	switch c.Provider {
	case ProviderGitHub:
		oc.BaseURL = githubBaseURL
	case ProviderOpenAICompatible:
		oc.BaseURL = c.BaseURL
	}
	oc.HTTPClient = &http.Client{Timeout: RequestTimeout}
	return openai.NewClientWithConfig(oc)
}

// Chat sends messages and returns the reply text. With jsonMode the model is asked for a
// JSON object (servers that do not know response_format are retried without it).
func (c Config) Chat(ctx context.Context, messages []openai.ChatCompletionMessage, jsonMode bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()

	req := openai.ChatCompletionRequest{Model: c.Model, Messages: messages, Temperature: 0.3}
	if jsonMode {
		req.ResponseFormat = &openai.ChatCompletionResponseFormat{Type: openai.ChatCompletionResponseFormatTypeJSONObject}
	}
	resp, err := c.client().CreateChatCompletion(ctx, req)
	if err != nil && jsonMode {
		var apiErr *openai.APIError
		var reqErr *openai.RequestError
		if errors.As(err, &apiErr) && apiErr.HTTPStatusCode == http.StatusBadRequest ||
			errors.As(err, &reqErr) && reqErr.HTTPStatusCode == http.StatusBadRequest {
			req.ResponseFormat = nil
			resp, err = c.client().CreateChatCompletion(ctx, req)
		}
	}
	if err != nil {
		return "", fmt.Errorf("AI request failed: %w", err)
	}
	if len(resp.Choices) == 0 || strings.TrimSpace(resp.Choices[0].Message.Content) == "" {
		return "", errors.New("the AI returned an empty answer")
	}
	return resp.Choices[0].Message.Content, nil
}

// ListModels returns the chat models the provider offers.
func (c Config) ListModels(ctx context.Context) ([]Model, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if c.Provider == ProviderGitHub {
		return c.githubModels(ctx)
	}
	list, err := c.client().ListModels(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch models: %w", err)
	}
	var out []Model
	for _, m := range list.Models {
		id := m.ID
		if c.Provider == ProviderOpenAI && !(strings.Contains(id, "gpt") || strings.HasPrefix(id, "o1") || strings.HasPrefix(id, "o3") || strings.HasPrefix(id, "o4")) {
			continue
		}
		if strings.Contains(strings.ToLower(id), "embed") {
			continue
		}
		pub := m.OwnedBy
		if pub == "" {
			pub = c.Provider
		}
		out = append(out, Model{ID: id, Name: id, Publisher: pub})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (c Config) githubModels(ctx context.Context) ([]Model, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://models.github.ai/catalog/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch models: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub Models returned status %d", resp.StatusCode)
	}
	var raw []struct {
		ID         string   `json:"id"`
		Name       string   `json:"name"`
		Publisher  string   `json:"publisher"`
		Modalities []string `json:"supported_output_modalities"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("failed to parse models")
	}
	var out []Model
	for _, m := range raw {
		text := false
		for _, mod := range m.Modalities {
			text = text || mod == "text"
		}
		if text && !strings.Contains(strings.ToLower(m.Name), "embedding") {
			out = append(out, Model{ID: m.ID, Name: m.Name, Publisher: m.Publisher})
		}
	}
	return out, nil
}

// ExtractJSON returns the first JSON object or array in text (models sometimes wrap JSON in
// prose or code fences).
func ExtractJSON(text string) string {
	start := strings.IndexAny(text, "{[")
	if start < 0 {
		return ""
	}
	open, close := text[start], byte('}')
	if open == '[' {
		close = ']'
	}
	depth, inStr, esc := 0, false, false
	for i := start; i < len(text); i++ {
		ch := text[i]
		switch {
		case esc:
			esc = false
		case ch == '\\' && inStr:
			esc = true
		case ch == '"':
			inStr = !inStr
		case inStr:
		case ch == open:
			depth++
		case ch == close:
			depth--
			if depth == 0 {
				return text[start : i+1]
			}
		}
	}
	return ""
}
