package config

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"proxy-llms-go/internal/types"
)

func TestConfigFileAndPrecedence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.env")
	body := "PORT=18790\nDEBUG=${DEBUG_FLAG}\nNVIDIA_API_KEY=${MY_SECRET}\nNIM_MAX_CONTEXT_TOKENS=444\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEBUG_FLAG", "true")
	t.Setenv("MY_SECRET", "from-env")
	t.Setenv("PORT", "18791")
	t.Setenv("NVIDIA_API_KEY", "")

	cfg := LoadConfig(Options{ConfigPath: path})
	if cfg.Port != "18791" || !cfg.Debug || cfg.NVIDIAAPIKey != "from-env" || cfg.NIMMaxContextTokens != 444 {
		t.Fatalf("file/env resolution failed: %+v", cfg)
	}

	cfg = LoadConfig(Options{
		ConfigPath: path,
		Overrides: map[string]string{
			"PORT":                   "18792",
			"NIM_MAX_CONTEXT_TOKENS": "555",
		},
	})
	if cfg.Port != "18792" || cfg.NIMMaxContextTokens != 555 {
		t.Fatalf("CLI overrides must win: %+v", cfg)
	}
	if cfg.NVIDIAAPIKey != "from-env" {
		t.Fatalf("secret reference lost: %q", cfg.NVIDIAAPIKey)
	}
}

func TestEmbeddedConfigAndRuntimeOverride(t *testing.T) {
	previous := EmbeddedConfigB64
	EmbeddedConfigB64 = base64.StdEncoding.EncodeToString([]byte(
		`{"NVIDIA_MAX_REQUESTS_PER_MINUTE":"36","NIM_CIRCUIT_TTL_MS":"90000","DEBUG":"true"}`,
	))
	embeddedOnce = sync.Once{}
	embeddedEnv = nil
	defer func() {
		EmbeddedConfigB64 = previous
		embeddedOnce = sync.Once{}
		embeddedEnv = nil
	}()

	t.Setenv("NVIDIA_MAX_REQUESTS_PER_MINUTE", "")
	t.Setenv("NIM_CIRCUIT_TTL_MS", "")
	t.Setenv("DEBUG", "")
	cfg := LoadConfig()
	if cfg.NVMaxRequestsPerMinute != "36" || cfg.NIMCircuitTTLms != 90_000 || !cfg.Debug {
		t.Fatalf("embedded config not applied: %+v", cfg)
	}

	t.Setenv("NVIDIA_MAX_REQUESTS_PER_MINUTE", "5")
	if got := LoadConfig().NVMaxRequestsPerMinute; got != "5" {
		t.Fatalf("runtime env must override embedded: %q", got)
	}
	if keys := EmbeddedKeys(); len(keys) != 3 || keys[0] != "DEBUG" {
		t.Fatalf("EmbeddedKeys=%v", keys)
	}
}

func TestDefaultConfigFileIsLoaded(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile(filepath.Join(dir, "config.env"),
		[]byte("PORT=18999\nDEBUG=true\nNIM_MAX_CONTEXT_TOKENS=77\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROXY_CONFIG_FILE", "")
	t.Setenv("PORT", "")
	t.Setenv("DEBUG", "")
	t.Setenv("NIM_MAX_CONTEXT_TOKENS", "")

	cfg := LoadConfig()
	if cfg.Port != "18999" || !cfg.Debug || cfg.NIMMaxContextTokens != 77 {
		t.Fatalf("default config.env not loaded: %+v", cfg)
	}
}

func TestDotEnvResolvesSecretReferences(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile(filepath.Join(dir, "config.env"),
		[]byte("PORT=18810\nPROXY_API_KEY=${PROXY_API_KEY}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"),
		[]byte("PROXY_API_KEY=from-dotenv\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOTENV_FILE", "")
	t.Setenv("PROXY_CONFIG_FILE", "")
	t.Setenv("PROXY_API_KEY", "")
	t.Setenv("PORT", "")

	cfg := LoadConfig()
	if cfg.Port != "18810" || cfg.ProxyAPIKey != "from-dotenv" {
		t.Fatalf("dotenv resolution failed: port=%q key=%q", cfg.Port, cfg.ProxyAPIKey)
	}
}

func TestArbitraryEnvVarsAreResolvable(t *testing.T) {
	// Any variable in the process environment must be visible to the resolver,
	// not only the known whitelist.
	t.Setenv("MY_CUSTOM_RUNTIME_VAR", "custom-value")
	t.Setenv("PROXY_CONFIG_FILE", "")
	t.Setenv("DOTENV_FILE", "")
	dir := t.TempDir()
	t.Chdir(dir)

	resolved := resolveEnv(Options{})
	if resolved["MY_CUSTOM_RUNTIME_VAR"] != "custom-value" {
		t.Fatalf("custom env var dropped: %q", resolved["MY_CUSTOM_RUNTIME_VAR"])
	}
}

func TestReferencePrecedenceMatchesLookup(t *testing.T) {
	// ${VAR} references must resolve with the same precedence as direct
	// lookups: CLI > env > config file > .env > embedded.
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile(filepath.Join(dir, "config.env"),
		[]byte("PORT=18811\nREF_TARGET=${SHARED_VAR}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"),
		[]byte("SHARED_VAR=from-dotenv\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// config.env also defines SHARED_VAR directly: file must win over .env.
	if err := os.WriteFile(filepath.Join(dir, "config.env"),
		[]byte("PORT=18811\nSHARED_VAR=from-file\nREF_TARGET=${SHARED_VAR}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOTENV_FILE", "")
	t.Setenv("PROXY_CONFIG_FILE", "")
	t.Setenv("SHARED_VAR", "")
	t.Setenv("PORT", "")

	resolved := resolveEnv(Options{})
	if resolved["REF_TARGET"] != "from-file" {
		t.Fatalf("reference precedence mismatch: REF_TARGET=%q want from-file", resolved["REF_TARGET"])
	}
	if resolved["SHARED_VAR"] != "from-file" {
		t.Fatalf("direct lookup mismatch: SHARED_VAR=%q want from-file", resolved["SHARED_VAR"])
	}
}

func TestLoadConfigNIMOverrides(t *testing.T) {
	t.Setenv("NVIDIA_MAX_REQUESTS_PER_MINUTE", "36")
	t.Setenv("NIM_CIRCUIT_TTL_MS", "90000")
	cfg := LoadConfig()
	if cfg.NVMaxRequestsPerMinute != "36" {
		t.Fatalf("rpm env=%q", cfg.NVMaxRequestsPerMinute)
	}
	if cfg.NIMCircuitTTLms != 90_000 {
		t.Fatalf("circuit ttl=%d want 90000", cfg.NIMCircuitTTLms)
	}
	if got, ok := ResolveModelDefaults("nvidia/moonshotai/kimi-k3"); !ok || got.MaxTokensCap != 32768 {
		t.Fatalf("model defaults lost: %+v %v", got, ok)
	}
	if _, ok := ProviderConfigs["nvidia"]; !ok {
		t.Fatal("nvidia config missing")
	}
}

func TestMistralLargeNIMDefaults(t *testing.T) {
	got, ok := ResolveModelDefaults("nvidia/mistralai/mistral-large-4-1t-a52b")
	if !ok {
		t.Fatal("mistral-large-4-1t-a52b defaults missing")
	}
	if got.MaxTokens == nil || *got.MaxTokens != 16384 {
		t.Fatalf("max_tokens=%v want 16384", got.MaxTokens)
	}
	if got.MaxTokensCap != 16384 {
		t.Fatalf("max_tokens_cap=%v want 16384", got.MaxTokensCap)
	}
	if got.Temperature == nil || *got.Temperature != 0 {
		t.Fatalf("temperature=%v want 0 (deterministic)", got.Temperature)
	}
	if got.TopP == nil || *got.TopP != 1 {
		t.Fatalf("top_p=%v want 1 (API default)", got.TopP)
	}
	if got.Force["reasoning_effort"] != "high" {
		t.Fatalf("forced reasoning_effort=%v want high", got.Force["reasoning_effort"])
	}
	if got.Force["temperature"] != 0 || got.Force["top_p"] != 1 {
		t.Fatalf("forced sampling=%v want temperature=0 top_p=1", got.Force)
	}
	if _, ignored := got.Extra["chat_template_kwargs"]; ignored {
		t.Fatal("this model ignores chat_template_kwargs")
	}
}

func TestDefaultCircuitTTLAndRPM(t *testing.T) {
	// Clear any inherited environment from the host.
	t.Setenv("NVIDIA_MAX_REQUESTS_PER_MINUTE", "")
	t.Setenv("NIM_CIRCUIT_TTL_MS", "")
	t.Setenv("NIM_MAX_CONCURRENT", "")
	cfg := LoadConfig()
	if cfg.NIMCircuitTTLms != 2_400_000 {
		t.Fatalf("default circuit ttl=%d (want 40 min)", cfg.NIMCircuitTTLms)
	}
	if ProviderConfigs["nvidia"].RateLimit.RequestsPerMinute != 32 {
		t.Fatalf("default rpm=%d", ProviderConfigs["nvidia"].RateLimit.RequestsPerMinute)
	}
	if cfg.NIMMaxConcurrent != 2 {
		t.Fatalf("default concurrent leases=%d want 2", cfg.NIMMaxConcurrent)
	}
	var _ types.Config = cfg
}
