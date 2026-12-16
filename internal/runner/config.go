package runner

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	Port                 int
	APIKey, DatabasePath string
	RetentionDays        int
	LogLevel             slog.Level
}

func LoadConfig() (Config, error) { return ParseConfig(os.Getenv) }
func ParseConfig(get func(string) string) (Config, error) {
	c := Config{Port: 8080, DatabasePath: "/var/lib/container-runner/runner.db", RetentionDays: 30, LogLevel: slog.LevelInfo}
	c.APIKey = get("API_KEY")
	if strings.TrimSpace(c.APIKey) == "" || strings.ContainsAny(c.APIKey, "\r\n") {
		return c, fmt.Errorf("API_KEY is required")
	}
	for _, v := range []struct {
		name     string
		dst      *int
		min, max int
	}{{"HTTP_PORT", &c.Port, 1, 65535}, {"JOB_RETENTION_DAYS", &c.RetentionDays, 1, 36500}} {
		if s := get(v.name); s != "" {
			n, e := strconv.Atoi(s)
			if e != nil || n < v.min || n > v.max {
				return c, fmt.Errorf("invalid %s", v.name)
			}
			*v.dst = n
		}
	}
	if s := get("DATABASE_PATH"); s != "" {
		c.DatabasePath = s
	}
	if s := get("LOG_LEVEL"); s != "" {
		if e := c.LogLevel.UnmarshalText([]byte(s)); e != nil {
			return c, fmt.Errorf("invalid LOG_LEVEL")
		}
	}
	return c, nil
}
