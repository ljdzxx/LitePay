package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"litepay/internal/config"
)

func TestLoadDotEnvAndPrecedence(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	content := `# comment line
LITEPAY_PUBLIC_BASE_URL="https://litepay.jucodex.com/"
LITEPAY_ADMIN_TOKEN='dot_env_admin_token'
export LITEPAY_SECRET_KEY=dot_env_secret_key # trailing comment
LITEPAY_MAX_FLOAT_STEPS=15
`
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	keys := []string{
		"LITEPAY_ENV_FILE", "LITEPAY_PUBLIC_BASE_URL",
		"LITEPAY_ADMIN_TOKEN", "LITEPAY_SECRET_KEY", "LITEPAY_MAX_FLOAT_STEPS",
	}
	for _, k := range keys {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	// Pre-set LITEPAY_MAX_FLOAT_STEPS in process env to ensure OS env wins over .env
	t.Setenv("LITEPAY_ENV_FILE", envPath)
	t.Setenv("LITEPAY_MAX_FLOAT_STEPS", "25")

	cfg := config.Load()
	if cfg.PublicBaseURL != "https://litepay.jucodex.com" {
		t.Fatalf("PublicBaseURL = %q, want https://litepay.jucodex.com", cfg.PublicBaseURL)
	}
	if cfg.AdminToken != "dot_env_admin_token" {
		t.Fatalf("AdminToken = %q, want dot_env_admin_token", cfg.AdminToken)
	}
	if cfg.SecretKey != "dot_env_secret_key" {
		t.Fatalf("SecretKey = %q, want dot_env_secret_key", cfg.SecretKey)
	}
	if cfg.MaxFloatSteps != 25 {
		t.Fatalf("MaxFloatSteps = %d, want 25 (OS env override)", cfg.MaxFloatSteps)
	}
}
