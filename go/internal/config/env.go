package config

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"proxy-llms-go/internal/logger"
	"proxy-llms-go/internal/types"
)

// EmbeddedConfigB64 is filled at build time by scripts/build.sh with
// base64(JSON) of the selected environment variables. Runtime environment
// variables always take precedence over these embedded defaults.
var EmbeddedConfigB64 string

var (
	embeddedOnce sync.Once
	embeddedEnv  map[string]string
)

func loadEmbedded() map[string]string {
	embeddedOnce.Do(func() {
		embeddedEnv = map[string]string{}
		if EmbeddedConfigB64 == "" {
			return
		}
		raw, err := base64.StdEncoding.DecodeString(EmbeddedConfigB64)
		if err != nil {
			return
		}
		_ = json.Unmarshal(raw, &embeddedEnv)
	})
	return embeddedEnv
}

// EmbeddedKeys returns the names (never the values) of the embedded variables.
func EmbeddedKeys() []string {
	keys := make([]string, 0, len(loadEmbedded()))
	for k := range loadEmbedded() {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Options controls where LoadConfig looks for values.
type Options struct {
	ConfigPath string
	Overrides  map[string]string // CLI --set KEY=VALUE (highest priority)
}

var referencePattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// knownKeys are the variables the proxy understands. Only these are copied
// from the process environment into the resolved configuration.
var knownKeys = []string{
	"NVIDIA_API_KEY", "NVIDIA_BASE_URL", "OPENROUTER_API_KEY", "OPENROUTER_BASE_URL",
	"LMSTUDIO_BASE_URL", "LLAMACPP_BASE_URL", "OLLAMA_BASE_URL",
	"ANTHROPIC_OPUS_MODEL", "ANTHROPIC_SONNET_MODEL", "ANTHROPIC_HAIKU_MODEL", "ANTHROPIC_DEFAULT_MODEL",
	"DEBUG", "LOG_PAYLOAD", "LOG_METRICS", "NVIDIA_MAX_REQUESTS_PER_MINUTE",
	"RTK_ENABLED", "CAVEMAN_ENABLED", "CAVEMAN_LEVEL", "COMPRESSION_ENABLED",
	"IDEMPOTENCY_ENABLED", "RESPONSE_CACHE_ENABLED", "PROMPT_CACHING_ENABLED",
	"ANALYTICS_ACCOUNT_ID", "ANALYTICS_API_TOKEN", "METRICS_TOKEN", "PROXY_API_KEY",
	"GINAPSE_ENABLED", "GINAPSE_BINDING_URL", "GINAPSE_LOCAL_URL", "GINAPSE_MODE",
	"GINAPSE_INTERNAL_HMAC", "GINAPSE_INTERNAL_HMAC_PREVIOUS", "WRANGLER_PUBLIC_HOST",
	"GINAPSE_TOKEN", "NIM_CIRCUIT_TTL_MS", "NIM_STREAM_IDLE_TIMEOUT_MS",
	"NIM_SLOT_DELAY_MS", "NIM_MAX_QUEUE_DELAY_MS", "NIM_MAX_CONCURRENT",
	"NIM_MAX_CONTEXT_TOKENS", "PORT", "HOST",
	"LOG_DIR", "LOG_MAX_BYTES", "LOG_MAX_BACKUPS", "DUCKDB_PATH",
	"VIRTUAL_KEYS", "MODEL_PRICES",
}

// readConfigFile parses KEY=VALUE lines. Values may reference other variables
// with ${VAR}; those references are resolved later against CLI > env > file >
// embedded. Comments (#) and optional "export" prefixes are accepted.
func parseEnvLines(data string) map[string]string {
	values := map[string]string{}
	for _, raw := range strings.Split(data, "\n") {
		line := strings.TrimSpace(strings.TrimPrefix(raw, "\ufeff"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:idx])
		value := strings.TrimSpace(line[idx+1:])
		if len(value) >= 2 && value[0] == value[len(value)-1] && (value[0] == '"' || value[0] == '\'') {
			value = value[1 : len(value)-1]
		}
		values[key] = value
	}
	return values
}

func readConfigFile(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if info, statErr := os.Stat(path); statErr == nil && info.Mode().Perm()&0077 != 0 {
		logger.Warn("config file %s is group/world readable; use chmod 600 if it contains secrets", path)
	}
	return parseEnvLines(string(data)), nil
}

// defaultDotEnvPath looks for .env in the working directory and next to the
// executable (and its parent), matching wrangler's local secret source.
func defaultDotEnvPath() string {
	if path := os.Getenv("DOTENV_FILE"); path != "" {
		return path
	}
	dirs := []string{"."}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		parent := filepath.Dir(dir)
		dirs = append(dirs, dir, parent, filepath.Dir(parent))
	}
	for _, dir := range dirs {
		path := filepath.Join(dir, ".env")
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path
		}
	}
	return ""
}

// loadDotEnv reads local secrets without the permission warning (the .env file
// is normally 0644 and is not committed). Values are never logged.
func loadDotEnv() map[string]string {
	path := defaultDotEnvPath()
	if path == "" {
		return map[string]string{}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		logger.Warn("cannot read %s for variable resolution: %v", path, err)
		return map[string]string{}
	}
	return parseEnvLines(string(data))
}

// defaultConfigPath looks for config.env in the working directory and next to
// the executable (and its parent, for the go/bin layout). proxy.env is kept as
// a backwards-compatible fallback.
func defaultConfigPath() string {
	if path := os.Getenv("PROXY_CONFIG_FILE"); path != "" {
		return path
	}
	dirs := []string{"."}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		parent := filepath.Dir(dir)
		dirs = append(dirs, dir, parent, filepath.Dir(parent))
	}
	for _, dir := range dirs {
		for _, name := range []string{"config.env", "proxy.env"} {
			path := filepath.Join(dir, name)
			if info, err := os.Stat(path); err == nil && !info.IsDir() {
				return path
			}
		}
	}
	return ""
}

// resolveEnv builds the effective values with the documented precedence:
// CLI overrides > process environment > config file > embedded defaults.
func resolveEnv(opts Options) map[string]string {
	fileValues := map[string]string{}
	dotEnvValues := loadDotEnv()
	path := opts.ConfigPath
	if path == "" {
		path = defaultConfigPath()
	}
	if path != "" {
		parsed, err := readConfigFile(path)
		if err != nil {
			logger.Warn("cannot read config file %s: %v", path, err)
		} else {
			fileValues = parsed
		}
	}

	lookup := func(key string, depth int) string {
		if value, ok := opts.Overrides[key]; ok {
			return resolveReferences(value, opts, fileValues, dotEnvValues, depth+1)
		}
		if value := os.Getenv(key); value != "" {
			return value
		}
		if value, ok := fileValues[key]; ok && depth < 8 && value != "${"+key+"}" {
			return resolveReferences(value, opts, fileValues, dotEnvValues, depth+1)
		}
		if value, ok := dotEnvValues[key]; ok && depth < 8 {
			return resolveReferences(value, opts, fileValues, dotEnvValues, depth+1)
		}
		return resolveReferences(loadEmbedded()[key], opts, fileValues, dotEnvValues, depth+1)
	}

	keys := map[string]bool{}
	for _, key := range knownKeys {
		keys[key] = true
	}
	// Every variable present in the process environment is resolvable, not
	// just the known whitelist — same behavior as wrangler dev.
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if key != "" {
			keys[key] = true
		}
	}
	for key := range fileValues {
		keys[key] = true
	}
	for key := range opts.Overrides {
		keys[key] = true
	}
	for key := range loadEmbedded() {
		keys[key] = true
	}
	out := make(map[string]string, len(keys))
	for key := range keys {
		out[key] = lookup(key, 0)
	}
	return out
}

func resolveReferences(value string, opts Options, fileValues, dotEnvValues map[string]string, depth int) string {
	if depth > 8 || !strings.Contains(value, "${") {
		return value
	}
	return referencePattern.ReplaceAllStringFunc(value, func(match string) string {
		name := match[2 : len(match)-1]
		if v, ok := opts.Overrides[name]; ok {
			return v
		}
		if v := os.Getenv(name); v != "" {
			return v
		}
		// A self-reference in the config file (KEY=${KEY}) must not shadow the
		// next source (.env / embedded); skip it and keep looking.
		if v, ok := fileValues[name]; ok && v != match {
			return resolveReferences(v, opts, fileValues, dotEnvValues, depth+1)
		}
		if v, ok := dotEnvValues[name]; ok {
			return resolveReferences(v, opts, fileValues, dotEnvValues, depth+1)
		}
		if v, ok := loadEmbedded()[name]; ok {
			return v
		}
		logger.Warn("unresolved config reference %s", match)
		return ""
	})
}

// LoadConfig reads configuration with precedence CLI > env > file > embedded.
func LoadConfig(options ...Options) types.Config {
	var opts Options
	if len(options) > 0 {
		opts = options[0]
	}
	resolved := resolveEnv(opts)
	get := func(key string) string { return resolved[key] }
	circuitTTL := int64(2_400_000) // 40 min NIM penalty after a real 429
	if raw := strings.TrimSpace(get("NIM_CIRCUIT_TTL_MS")); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
			circuitTTL = parsed
		}
	}
	// 10 min default: NIM can think for minutes (observed 318s) before
	// emitting tool_calls with zero content chunks; the watchdog must stay
	// above real generation time and only catch truly dead streams.
	idleTimeout := int64(600_000)
	if raw := strings.TrimSpace(get("NIM_STREAM_IDLE_TIMEOUT_MS")); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
			idleTimeout = parsed
		}
	}
	intEnv := func(key string, def int) int {
		if raw := strings.TrimSpace(get(key)); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
				return parsed
			}
		}
		return def
	}
	int64Env := func(key string, def int64) int64 {
		if raw := strings.TrimSpace(get(key)); raw != "" {
			if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
				return parsed
			}
		}
		return def
	}
	logDir := strings.TrimSpace(get("LOG_DIR"))
	if logDir == "" {
		logDir = "logs"
	}
	duckDBPath := strings.TrimSpace(get("DUCKDB_PATH"))
	if duckDBPath == "" {
		if oldPath := strings.TrimSpace(get("CHDB_PATH")); oldPath != "" {
			logger.Warn("CHDB_PATH is no longer used; existing chDB data at %s is preserved but not imported. Set DUCKDB_PATH to the DuckDB file path.", oldPath)
		}
		duckDBPath = "data/proxy-llms.duckdb"
	}
	return types.Config{
		NVIDIAAPIKey:                get("NVIDIA_API_KEY"),
		NVIDIABaseURL:               get("NVIDIA_BASE_URL"),
		OpenRouterAPIKey:            get("OPENROUTER_API_KEY"),
		OpenRouterBaseURL:           get("OPENROUTER_BASE_URL"),
		LMStudioBaseURL:             get("LMSTUDIO_BASE_URL"),
		LlamaCppBaseURL:             get("LLAMACPP_BASE_URL"),
		OllamaBaseURL:               get("OLLAMA_BASE_URL"),
		AnthropicOpusModel:          get("ANTHROPIC_OPUS_MODEL"),
		AnthropicSonnetModel:        get("ANTHROPIC_SONNET_MODEL"),
		AnthropicHaikuModel:         get("ANTHROPIC_HAIKU_MODEL"),
		AnthropicDefaultModel:       get("ANTHROPIC_DEFAULT_MODEL"),
		Debug:                       logger.ParseBoolEnv(get("DEBUG")),
		LogPayload:                  logger.ParseBoolEnv(get("LOG_PAYLOAD")),
		LogMetrics:                  logger.ParseBoolEnv(get("LOG_METRICS")),
		NVMaxRequestsPerMinute:      get("NVIDIA_MAX_REQUESTS_PER_MINUTE"),
		NIMCircuitTTLms:             circuitTTL,
		NIMStreamIdleTimeoutMs:      idleTimeout,
		NIMSlotDelayMs:              intEnv("NIM_SLOT_DELAY_MS", 2500),
		NIMMaxQueueDelayMs:          intEnv("NIM_MAX_QUEUE_DELAY_MS", 600_000),
		NIMMaxConcurrent:            intEnv("NIM_MAX_CONCURRENT", 2),
		NIMMaxContextTokens:         intEnv("NIM_MAX_CONTEXT_TOKENS", 200_000),
		RTKEnabled:                  logger.ParseBoolEnv(get("RTK_ENABLED")),
		CavemanEnabled:              logger.ParseBoolEnv(get("CAVEMAN_ENABLED")),
		CavemanLevel:                get("CAVEMAN_LEVEL"),
		CompressionEnabled:          logger.ParseBoolEnv(get("COMPRESSION_ENABLED")),
		IdempotencyEnabled:          get("IDEMPOTENCY_ENABLED") != "false",
		ResponseCacheEnabled:        logger.ParseBoolEnv(get("RESPONSE_CACHE_ENABLED")),
		PromptCachingEnabled:        get("PROMPT_CACHING_ENABLED") != "false",
		AnalyticsAccountID:          get("ANALYTICS_ACCOUNT_ID"),
		AnalyticsAPIToken:           get("ANALYTICS_API_TOKEN"),
		MetricsToken:                get("METRICS_TOKEN"),
		ProxyAPIKey:                 get("PROXY_API_KEY"),
		GinapseEnabled:              get("GINAPSE_ENABLED") != "false",
		GinapseBindingURL:           get("GINAPSE_BINDING_URL"),
		GinapseLocalURL:             get("GINAPSE_LOCAL_URL"),
		GinapseMode:                 get("GINAPSE_MODE"),
		GinapseInternalHMAC:         get("GINAPSE_INTERNAL_HMAC"),
		GinapseInternalHMACPrevious: get("GINAPSE_INTERNAL_HMAC_PREVIOUS"),
		GinapsePublicHost:           get("WRANGLER_PUBLIC_HOST"),
		GinapseToken:                get("GINAPSE_TOKEN"),
		Port:                        get("PORT"),
		Host:                        get("HOST"),
		LogDir:                      logDir,
		LogMaxBytes:                 int64Env("LOG_MAX_BYTES", 10<<20),
		LogMaxBackups:               intEnv("LOG_MAX_BACKUPS", 5),
		DuckDBPath:                  duckDBPath,
		VirtualKeys:                 parseVirtualKeys(get("VIRTUAL_KEYS")),
		ModelPrices:                 parseModelPrices(get("MODEL_PRICES")),
	}
}

// parseVirtualKeys decodes the VIRTUAL_KEYS JSON array. Empty or invalid input
// yields nil (feature disabled) and never fails startup.
func parseVirtualKeys(raw string) []types.VirtualKey {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var keys []types.VirtualKey
	if err := json.Unmarshal([]byte(raw), &keys); err != nil {
		logger.Warn("VIRTUAL_KEYS is not a valid JSON array, ignoring: %v", err)
		return nil
	}
	out := keys[:0]
	for _, k := range keys {
		if k.Key == "" {
			continue
		}
		if k.Name == "" {
			k.Name = k.Key
		}
		out = append(out, k)
	}
	return out
}

// parseModelPrices decodes the MODEL_PRICES JSON object mapping a model ID to
// {"input": USD/1M, "output": USD/1M}.
func parseModelPrices(raw string) map[string]types.ModelPrice {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var prices map[string]types.ModelPrice
	if err := json.Unmarshal([]byte(raw), &prices); err != nil {
		logger.Warn("MODEL_PRICES is not a valid JSON object, ignoring: %v", err)
		return nil
	}
	return prices
}
