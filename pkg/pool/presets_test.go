package pool

import (
	"testing"
)

func clearProviderEnvs(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"LLM_BASE_URL", "LLM_API_KEY", "LLM_MODEL", "LLM_PROVIDER",
		"DEEPSEEK_API_KEY", "DEEPSEEK_BASE_URL", "DEEPSEEK_MODEL",
		"OPENAI_API_KEY", "OPENAI_BASE_URL", "OPENAI_MODEL",
		"ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL", "ANTHROPIC_MODEL",
		"DASHSCOPE_API_KEY", "DASHSCOPE_BASE_URL", "DASHSCOPE_MODEL",
		"OLLAMA_MODEL", "OLLAMA_BASE_URL", "OLLAMA_HOST",
	} {
		t.Setenv(k, "")
	}
}

func TestProviderShorthandConstructors(t *testing.T) {
	c, err := NewOpenAI("sk-test", "gpt-4o-mini")
	if err != nil {
		t.Fatalf("NewOpenAI: %v", err)
	}
	if c.GetProviderName() != "openai" || c.GetBaseURL() != DefaultOpenAIBaseURL || c.GetModelName() != "gpt-4o-mini" {
		t.Fatalf("unexpected openai client: %s %s %s", c.GetProviderName(), c.GetBaseURL(), c.GetModelName())
	}

	if _, err := NewOpenAI("", "gpt-4o-mini"); err == nil {
		t.Fatal("expected error for empty OpenAI api key")
	}

	c, err = NewDeepSeek("ds-test", "deepseek-chat")
	if err != nil {
		t.Fatalf("NewDeepSeek: %v", err)
	}
	if c.GetBaseURL() != DefaultDeepSeekBaseURL {
		t.Fatalf("unexpected deepseek base URL: %s", c.GetBaseURL())
	}

	c, err = NewAnthropic("ant-test", "claude-sonnet-4-5")
	if err != nil {
		t.Fatalf("NewAnthropic: %v", err)
	}
	if c.GetBaseURL() != DefaultAnthropicBaseURL {
		t.Fatalf("unexpected anthropic base URL: %s", c.GetBaseURL())
	}

	c, err = NewDashScope("dash-test", "qwen-plus")
	if err != nil {
		t.Fatalf("NewDashScope: %v", err)
	}
	if c.GetBaseURL() != DefaultDashScopeBaseURL {
		t.Fatalf("unexpected dashscope base URL: %s", c.GetBaseURL())
	}

	c, err = NewOllama("qwen3:8b")
	if err != nil {
		t.Fatalf("NewOllama default: %v", err)
	}
	if c.GetBaseURL() != DefaultOllamaBaseURL || c.GetModelName() != "qwen3:8b" {
		t.Fatalf("unexpected ollama client: %s %s", c.GetBaseURL(), c.GetModelName())
	}

	c, err = NewOllama("qwen3:8b", "127.0.0.1:11434")
	if err != nil {
		t.Fatalf("NewOllama custom host: %v", err)
	}
	if c.GetBaseURL() != "http://127.0.0.1:11434/v1" {
		t.Fatalf("unexpected normalized ollama url: %s", c.GetBaseURL())
	}
}

func TestFromEnv(t *testing.T) {
	t.Run("no env returns helpful error", func(t *testing.T) {
		clearProviderEnvs(t)
		if _, err := FromEnv(); err == nil {
			t.Fatal("expected error when no env vars are set")
		}
	})

	t.Run("LLM_BASE_URL precedence", func(t *testing.T) {
		clearProviderEnvs(t)
		t.Setenv("LLM_BASE_URL", "https://example.com/v1")
		t.Setenv("LLM_MODEL", "custom-model")
		t.Setenv("LLM_API_KEY", "secret")
		t.Setenv("OPENAI_API_KEY", "should-not-win")

		c, err := FromEnv()
		if err != nil {
			t.Fatalf("FromEnv: %v", err)
		}
		if c.GetBaseURL() != "https://example.com/v1" || c.GetModelName() != "custom-model" {
			t.Fatalf("unexpected client: %s %s", c.GetBaseURL(), c.GetModelName())
		}
	})

	t.Run("DEEPSEEK_API_KEY fallback", func(t *testing.T) {
		clearProviderEnvs(t)
		t.Setenv("DEEPSEEK_API_KEY", "ds-key")
		c, err := FromEnv()
		if err != nil {
			t.Fatalf("FromEnv: %v", err)
		}
		if c.GetProviderName() != "deepseek" || c.GetBaseURL() != DefaultDeepSeekBaseURL {
			t.Fatalf("unexpected client: %s %s", c.GetProviderName(), c.GetBaseURL())
		}
	})

	t.Run("OLLAMA_MODEL fallback", func(t *testing.T) {
		clearProviderEnvs(t)
		t.Setenv("OLLAMA_MODEL", "qwen3:8b")
		t.Setenv("OLLAMA_HOST", "localhost:11434")
		c, err := FromEnv()
		if err != nil {
			t.Fatalf("FromEnv: %v", err)
		}
		if c.GetProviderName() != "ollama" || c.GetBaseURL() != "http://localhost:11434/v1" || c.GetModelName() != "qwen3:8b" {
			t.Fatalf("unexpected client: %s %s %s", c.GetProviderName(), c.GetBaseURL(), c.GetModelName())
		}
	})
}
