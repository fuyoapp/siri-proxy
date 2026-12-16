package config

import (
	"bufio"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"siri-proxy/internal/protocol"
)

// Config holds runtime configuration loaded from environment variables and an optional .env file.
type Config struct {
	ListenAddr           string
	BaseURL              string
	APIKey               string
	ModelName            string
	ComposeModelName     string
	VisionModelName      string
	VisionEnabled        bool
	AuthToken            string
	AllowUnauthenticated bool
	MaxTokens            int
	MaxTokensField       string
	RequestTimeout       time.Duration
	SystemPrompt         string
	ComposePrompt        string
	VisionPrompt         string
	ContinueURL          string
	Location             *time.Location
	TimezoneName         string
	LogLevel             slog.Level
	UpstreamUserAgent    string
}

// Load reads and validates environment configuration.
// If envFile exists, variables defined in it are loaded as fallbacks for unset OS env vars.
func Load(envFile string) (Config, error) {
	fileVars, err := readDotEnv(envFile)
	if err != nil {
		return Config{}, err
	}
	return loadFrom(func(key string) string {
		if val, ok := os.LookupEnv(key); ok {
			return val
		}
		return fileVars[key]
	})
}

func readDotEnv(path string) (map[string]string, error) {
	vars := map[string]string{}
	if strings.TrimSpace(path) == "" {
		return vars, nil
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return vars, nil
		}
		return nil, fmt.Errorf("open env file %s: %w", path, err)
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		val := strings.TrimSpace(v)
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		vars[key] = val
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read env file %s: %w", path, err)
	}
	return vars, nil
}

func loadFrom(getenv func(string) string) (Config, error) {
	baseURL := NormalizeBaseURL(firstNonEmpty(getenv("BASE_URL"), getenv("OPENAI_BASE_URL")))
	if baseURL == "" {
		return Config{}, fmt.Errorf("BASE_URL is required and must start with http:// or https://")
	}

	modelName := strings.TrimSpace(firstNonEmpty(getenv("MODEL_NAME"), getenv("OPENAI_MODEL")))
	if modelName == "" {
		return Config{}, fmt.Errorf("MODEL_NAME is required")
	}

	composeModel := strings.TrimSpace(getenv("COMPOSE_MODEL_NAME"))
	if composeModel == "" {
		composeModel = modelName
	}

	visionModel := strings.TrimSpace(getenv("VISION_MODEL_NAME"))
	if visionModel == "" {
		visionModel = modelName
	}

	apiKey := TrimBearer(getenv("API_KEY"))
	authToken := TrimBearer(getenv("AUTH_TOKEN"))
	allowUnauth := parseBoolEnv(getenv("ALLOW_UNAUTHENTICATED"), false)
	if authToken == "" && !allowUnauth {
		return Config{}, fmt.Errorf("AUTH_TOKEN is required (or set ALLOW_UNAUTHENTICATED=true to disable auth)")
	}

	listenAddr := strings.TrimSpace(getenv("LISTEN_ADDR"))
	if listenAddr == "" {
		listenAddr = ":8080"
	}

	maxTokens := 0
	if raw := strings.TrimSpace(getenv("MAX_TOKENS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return Config{}, fmt.Errorf("invalid MAX_TOKENS %q: must be a non-negative integer", raw)
		}
		maxTokens = n
	}

	maxTokensField := strings.TrimSpace(getenv("MAX_TOKENS_FIELD"))
	if maxTokensField == "" {
		maxTokensField = "max_tokens"
	}

	timeout := 120 * time.Second
	if raw := strings.TrimSpace(getenv("REQUEST_TIMEOUT")); raw != "" {
		d, err := parseDurationOrSeconds(raw)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("invalid REQUEST_TIMEOUT %q: use duration like 120s or seconds like 120", raw)
		}
		timeout = d
	}

	tzName := strings.TrimSpace(firstNonEmpty(getenv("TIMEZONE"), getenv("TZ")))
	if tzName == "" {
		tzName = "Asia/Shanghai"
	}
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		if tzName == "Asia/Shanghai" {
			loc = time.FixedZone("Asia/Shanghai", 8*3600)
		} else {
			loc = time.UTC
			tzName = "UTC"
		}
	}

	continueURL := strings.TrimSpace(getenv("CONTINUE_URL"))
	if continueURL == "" {
		continueURL = "https://m.qianwen.com/"
	}

	userAgent := strings.TrimSpace(getenv("UPSTREAM_USER_AGENT"))
	if userAgent == "" {
		userAgent = "SiriProxy/1.0"
	}

	systemPrompt := strings.TrimSpace(getenv("SYSTEM_PROMPT"))
	if systemPrompt == "" {
		systemPrompt = protocol.DefaultSystemPrompt
	}

	composePrompt := strings.TrimSpace(getenv("COMPOSE_PROMPT"))
	if composePrompt == "" {
		composePrompt = protocol.DefaultComposePrompt
	}

	visionPrompt := strings.TrimSpace(getenv("VISION_PROMPT"))
	if visionPrompt == "" {
		visionPrompt = protocol.DefaultVisionPrompt
	}

	return Config{
		ListenAddr:           listenAddr,
		BaseURL:              baseURL,
		APIKey:               apiKey,
		ModelName:            modelName,
		ComposeModelName:     composeModel,
		VisionModelName:      visionModel,
		VisionEnabled:        parseBoolEnv(getenv("VISION_ENABLED"), true),
		AuthToken:            authToken,
		AllowUnauthenticated: allowUnauth,
		MaxTokens:            maxTokens,
		MaxTokensField:       maxTokensField,
		RequestTimeout:       timeout,
		SystemPrompt:         systemPrompt,
		ComposePrompt:        composePrompt,
		VisionPrompt:         visionPrompt,
		ContinueURL:          continueURL,
		Location:             loc,
		TimezoneName:         tzName,
		LogLevel:             parseLogLevel(getenv("LOG_LEVEL")),
		UpstreamUserAgent:    userAgent,
	}, nil
}

// NormalizeBaseURL validates and normalizes an OpenAI-compatible base URL.
// If only scheme+host is given, "/v1" is appended. A trailing "/chat/completions" is stripped.
func NormalizeBaseURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	s = strings.TrimRight(s, "/")
	if strings.HasSuffix(s, "/chat/completions") {
		s = strings.TrimSuffix(s, "/chat/completions")
		s = strings.TrimRight(s, "/")
	}
	u, err = url.Parse(s)
	if err != nil {
		return ""
	}
	if u.Path == "" || u.Path == "/" {
		return s + "/v1"
	}
	return s
}

// TrimBearer removes an optional leading "Bearer " prefix (case-insensitive).
func TrimBearer(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 7 && strings.EqualFold(s[:7], "bearer ") {
		return strings.TrimSpace(s[7:])
	}
	return s
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func parseBoolEnv(raw string, def bool) bool {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return def
	}
	switch s {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

func parseDurationOrSeconds(raw string) (time.Duration, error) {
	if secs, err := strconv.Atoi(raw); err == nil {
		return time.Duration(secs) * time.Second, nil
	}
	return time.ParseDuration(raw)
}

func parseLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
