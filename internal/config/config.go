// Package config loads runtime configuration from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
)

// Config holds the service configuration.
type Config struct {
	DatabaseURL                string
	Port                       string
	DefaultAnnualRateBps       int
	DefaultInterestCapRatioBps int
	AutoMigrate                bool
}

// Load reads configuration from the environment, applying safe defaults for local development.
func Load() (Config, error) {
	cfg := Config{
		DatabaseURL:                env("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/tax?sslmode=disable"),
		Port:                       env("PORT", "8080"),
		DefaultAnnualRateBps:       2640, // 26.40% effective annual, configurable per assessment
		DefaultInterestCapRatioBps: 10000,
		AutoMigrate:                envBool("AUTO_MIGRATE", true),
	}

	if v, ok := os.LookupEnv("DEFAULT_ANNUAL_RATE_BPS"); ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 20000 {
			return Config{}, fmt.Errorf("DEFAULT_ANNUAL_RATE_BPS must be an integer between 0 and 20000")
		}
		cfg.DefaultAnnualRateBps = n
	}
	if v, ok := os.LookupEnv("DEFAULT_INTEREST_CAP_RATIO_BPS"); ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 30000 {
			return Config{}, fmt.Errorf("DEFAULT_INTEREST_CAP_RATIO_BPS must be an integer between 0 and 30000")
		}
		cfg.DefaultInterestCapRatioBps = n
	}
	return cfg, nil
}

func env(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return fallback
	}
	return v == "1" || v == "true" || v == "TRUE" || v == "yes"
}
