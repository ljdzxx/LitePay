package config

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds runtime server configuration loaded from .env and environment variables.
type Config struct {
	ListenAddr             string
	DBPath                 string
	PublicBaseURL          string
	AdminToken             string
	SecretKey              string // Optional AES-256 master key for encrypting RSA private keys & merchant keys at rest
	OrderTTL               time.Duration
	LateMatchGrace         time.Duration
	MaxFloatSteps          int // e.g., 20 => +0.00 .. +0.20 CNY
	PollIntervalActive     time.Duration
	PollIntervalIdle       time.Duration
	HealthFailureThreshold int
	AlipayGatewayURL       string
	AlertWebhookURL        string // Optional Telegram/Bark/Webhook URL on circuit breaker trip or callback exhaustion
}

// Load reads .env (or LITEPAY_ENV_FILE if specified) without overriding existing process env vars,
// and returns the resolved Config.
func Load() Config {
	envFile := strings.TrimSpace(os.Getenv("LITEPAY_ENV_FILE"))
	if envFile == "" {
		envFile = ".env"
	}
	_ = LoadDotEnv(envFile)

	return Config{
		ListenAddr:             envStr("LITEPAY_LISTEN", "127.0.0.1:18080"),
		DBPath:                 envStr("LITEPAY_DB_PATH", "./data/litepay.db"),
		PublicBaseURL:          strings.TrimRight(envStr("LITEPAY_PUBLIC_BASE_URL", ""), "/"),
		AdminToken:             strings.TrimSpace(os.Getenv("LITEPAY_ADMIN_TOKEN")),
		SecretKey:              strings.TrimSpace(os.Getenv("LITEPAY_SECRET_KEY")),
		OrderTTL:               time.Duration(envInt("LITEPAY_ORDER_TTL_SEC", 300)) * time.Second,
		LateMatchGrace:         time.Duration(envInt("LITEPAY_LATE_GRACE_SEC", 120)) * time.Second,
		MaxFloatSteps:          clampInt(envInt("LITEPAY_MAX_FLOAT_STEPS", 20), 0, 99),
		PollIntervalActive:     time.Duration(clampInt(envInt("LITEPAY_POLL_ACTIVE_SEC", 3), 2, 30)) * time.Second,
		PollIntervalIdle:       time.Duration(clampInt(envInt("LITEPAY_POLL_IDLE_SEC", 45), 10, 300)) * time.Second,
		HealthFailureThreshold: clampInt(envInt("LITEPAY_HEALTH_FAIL_THRESHOLD", 2), 1, 10),
		AlipayGatewayURL:       envStr("LITEPAY_ALIPAY_GATEWAY", "https://openapi.alipay.com/gateway.do"),
		AlertWebhookURL:        strings.TrimSpace(os.Getenv("LITEPAY_ALERT_WEBHOOK_URL")),
	}
}

// LoadDotEnv parses a standard KEY=VALUE .env file and sets any variables not already set in the environment.
func LoadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		if lineNo == 1 {
			line = strings.TrimPrefix(line, "\xef\xbb\xbf") // UTF-8 BOM
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		val := parseDotEnvValue(strings.TrimSpace(line[eq+1:]))
		if key == "" {
			continue
		}
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, val)
		}
	}
	return scanner.Err()
}

func parseDotEnvValue(raw string) string {
	if len(raw) >= 2 {
		if (raw[0] == '"' && raw[len(raw)-1] == '"') || (raw[0] == '\'' && raw[len(raw)-1] == '\'') {
			quote := raw[0]
			inner := raw[1 : len(raw)-1]
			if quote == '"' {
				inner = strings.ReplaceAll(inner, `\"`, `"`)
				inner = strings.ReplaceAll(inner, `\n`, "\n")
			}
			return inner
		}
	}
	// Strip inline trailing comment ` # ...` for unquoted values
	if idx := strings.Index(raw, " #"); idx >= 0 {
		raw = strings.TrimSpace(raw[:idx])
	}
	return raw
}

func envStr(key, def string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	return v
}

func envInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func clampInt(v, minV, maxV int) int {
	if v < minV {
		return minV
	}
	if v > maxV {
		return maxV
	}
	return v
}
