package pool

import (
	"fmt"
	"os"
	"strings"
)

// Default provider endpoints and fallback models used by the shorthand
// constructors and FromEnv.
const (
	DefaultOpenAIBaseURL    = "https://api.openai.com/v1"
	DefaultDeepSeekBaseURL  = "https://api.deepseek.com/v1"
	DefaultAnthropicBaseURL = "https://api.anthropic.com/v1"
	DefaultDashScopeBaseURL = "https://dashscope.aliyuncs.com/compatible-mode/v1"
	DefaultOllamaBaseURL    = "http://localhost:11434/v1"
)

// NewOpenAI creates a Client targeting OpenAI's API.
func NewOpenAI(apiKey, model string) (*Client, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("openai api key is required")
	}
	return NewClient("openai", DefaultOpenAIBaseURL, apiKey, model)
}

// NewDeepSeek creates a Client targeting DeepSeek's OpenAI-compatible API.
func NewDeepSeek(apiKey, model string) (*Client, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("deepseek api key is required")
	}
	return NewClient("deepseek", DefaultDeepSeekBaseURL, apiKey, model)
}

// NewAnthropic creates a Client targeting Anthropic's native Messages API.
func NewAnthropic(apiKey, model string) (*Client, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("anthropic api key is required")
	}
	return NewClient("anthropic", DefaultAnthropicBaseURL, apiKey, model)
}

// NewDashScope creates a Client targeting Alibaba Cloud DashScope's
// OpenAI-compatible endpoint.
func NewDashScope(apiKey, model string) (*Client, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("dashscope api key is required")
	}
	return NewClient("dashscope", DefaultDashScopeBaseURL, apiKey, model)
}

// NewOllama creates a Client targeting a local (or custom) Ollama server.
// baseURL defaults to http://localhost:11434/v1 when omitted.
func NewOllama(model string, baseURL ...string) (*Client, error) {
	u := DefaultOllamaBaseURL
	if len(baseURL) > 0 && strings.TrimSpace(baseURL[0]) != "" {
		u = strings.TrimSpace(baseURL[0])
	}
	return NewClient("ollama", normalizeOllamaBaseURL(u), "", model)
}

func normalizeOllamaBaseURL(raw string) string {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if u == "" {
		return DefaultOllamaBaseURL
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		u = "http://" + u
	}
	if !strings.HasSuffix(u, "/v1") {
		u += "/v1"
	}
	return u
}

// FromEnv constructs a Client from standard environment variables, checked in
// order:
//
//  1. LLM_BASE_URL + LLM_MODEL (optional LLM_API_KEY, LLM_PROVIDER)
//  2. DEEPSEEK_API_KEY (optional DEEPSEEK_MODEL, DEEPSEEK_BASE_URL)
//  3. OPENAI_API_KEY (optional OPENAI_MODEL, OPENAI_BASE_URL)
//  4. ANTHROPIC_API_KEY (optional ANTHROPIC_MODEL, ANTHROPIC_BASE_URL)
//  5. DASHSCOPE_API_KEY (optional DASHSCOPE_MODEL, DASHSCOPE_BASE_URL)
//  6. OLLAMA_MODEL (optional OLLAMA_BASE_URL or OLLAMA_HOST)
func FromEnv() (*Client, error) {
	if baseURL := strings.TrimSpace(os.Getenv("LLM_BASE_URL")); baseURL != "" {
		model := strings.TrimSpace(os.Getenv("LLM_MODEL"))
		if model == "" {
			return nil, fmt.Errorf("LLM_BASE_URL is set, but LLM_MODEL is empty")
		}
		provider := strings.TrimSpace(os.Getenv("LLM_PROVIDER"))
		if provider == "" {
			provider = "custom"
		}
		return NewClient(provider, baseURL, strings.TrimSpace(os.Getenv("LLM_API_KEY")), model)
	}

	if key := strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY")); key != "" {
		baseURL := firstNonEmptyEnv("DEEPSEEK_BASE_URL", DefaultDeepSeekBaseURL)
		model := firstNonEmptyEnv("DEEPSEEK_MODEL", "deepseek-chat")
		return NewClient("deepseek", baseURL, key, model)
	}

	if key := strings.TrimSpace(os.Getenv("OPENAI_API_KEY")); key != "" {
		baseURL := firstNonEmptyEnv("OPENAI_BASE_URL", DefaultOpenAIBaseURL)
		model := firstNonEmptyEnv("OPENAI_MODEL", "gpt-4o-mini")
		return NewClient("openai", baseURL, key, model)
	}

	if key := strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")); key != "" {
		baseURL := firstNonEmptyEnv("ANTHROPIC_BASE_URL", DefaultAnthropicBaseURL)
		model := firstNonEmptyEnv("ANTHROPIC_MODEL", "claude-sonnet-4-5")
		return NewClient("anthropic", baseURL, key, model)
	}

	if key := strings.TrimSpace(os.Getenv("DASHSCOPE_API_KEY")); key != "" {
		baseURL := firstNonEmptyEnv("DASHSCOPE_BASE_URL", DefaultDashScopeBaseURL)
		model := firstNonEmptyEnv("DASHSCOPE_MODEL", "qwen-plus")
		return NewClient("dashscope", baseURL, key, model)
	}

	if model := strings.TrimSpace(os.Getenv("OLLAMA_MODEL")); model != "" {
		baseURL := firstNonEmptyEnv("OLLAMA_BASE_URL", "")
		if baseURL == "" {
			baseURL = firstNonEmptyEnv("OLLAMA_HOST", DefaultOllamaBaseURL)
		}
		return NewOllama(model, baseURL)
	}

	return nil, fmt.Errorf("no LLM credentials found in environment: set LLM_BASE_URL+LLM_MODEL, DEEPSEEK_API_KEY, OPENAI_API_KEY, ANTHROPIC_API_KEY, DASHSCOPE_API_KEY, or OLLAMA_MODEL")
}

func firstNonEmptyEnv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
