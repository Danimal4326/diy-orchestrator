package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/hutchx86/diy-orchestrator/internal/envfile"
)

// ConfigPath names the diy-host env file. It is the only environment setting
// that is not part of the file.
const ConfigPath = "DIY_HOST_CONFIG"

type config struct {
	Endpoint       string
	ReportKey      string
	ControlKey     string
	Interval       time.Duration
	StateDir       string
	Hostname       string
	HostUUID       string
	Version        string
	CAFile         string
	AllowPlaintext bool
	ConfigPath     string
}

var knownHostKeys = map[string]bool{
	ConfigPath: true,

	"DIY_HOST_ENDPOINT":            true,
	"DIY_ORCHESTRATOR_ENDPOINT":    true,
	"DIY_HOST_REPORT_KEY":          true,
	"DIY_ORCHESTRATOR_KEY":         true,
	"DIY_HOST_CONTROL_KEY":         true,
	"DIY_ORCHESTRATOR_CONTROL_KEY": true,
	"DIY_HOST_INTERVAL":            true,
	"DIY_ORCHESTRATOR_INTERVAL":    true,
	"DIY_HOST_STATE_DIR":           true,
	"DIY_HOST_HOSTNAME":            true,
	"DIY_HOST_UUID":                true,
	"DIY_HOST_VERSION":             true,
	"DIY_HOST_CA":                  true,
	"DIY_ORCHESTRATOR_CA":          true,
	"DIY_HOST_ALLOW_PLAINTEXT":     true,
}

func loadConfig() (config, error) {
	values, path, err := loadEnvFile()
	if err != nil {
		return config{}, err
	}
	if path != "" {
		// The file is authoritative and the keys must not be inherited by
		// installers or the self-update exec. They are read into this struct.
		for _, key := range []string{
			"DIY_ORCHESTRATOR_KEY", "DIY_ORCHESTRATOR_CONTROL_KEY",
			"DIY_HOST_REPORT_KEY", "DIY_HOST_CONTROL_KEY",
		} {
			_ = os.Unsetenv(key)
		}
	}
	get := func(keys ...string) string {
		for _, key := range keys {
			if value, ok := values[key]; ok {
				return strings.TrimSpace(value)
			}
			// A loaded file is authoritative. Without one, inherited values
			// are the only source, which keeps a one-off manual run possible.
			if path == "" {
				if value, ok := os.LookupEnv(key); ok {
					return strings.TrimSpace(value)
				}
			}
		}
		return ""
	}

	cfg := config{
		Endpoint:       get("DIY_HOST_ENDPOINT", "DIY_ORCHESTRATOR_ENDPOINT"),
		ReportKey:      get("DIY_HOST_REPORT_KEY", "DIY_ORCHESTRATOR_KEY"),
		ControlKey:     get("DIY_HOST_CONTROL_KEY", "DIY_ORCHESTRATOR_CONTROL_KEY"),
		StateDir:       get("DIY_HOST_STATE_DIR"),
		Hostname:       get("DIY_HOST_HOSTNAME"),
		HostUUID:       get("DIY_HOST_UUID"),
		Version:        get("DIY_HOST_VERSION"),
		CAFile:         get("DIY_HOST_CA", "DIY_ORCHESTRATOR_CA"),
		AllowPlaintext: envTrue(get("DIY_HOST_ALLOW_PLAINTEXT")),
		ConfigPath:     path,
	}
	if cfg.StateDir == "" {
		cfg.StateDir = defaultStateDir()
	}
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	rawInterval := get("DIY_HOST_INTERVAL", "DIY_ORCHESTRATOR_INTERVAL")
	if rawInterval == "" {
		cfg.Interval = 5 * time.Second
	} else {
		cfg.Interval, err = parseInterval(rawInterval)
		if err != nil {
			return config{}, fmt.Errorf("DIY_HOST_INTERVAL: %w", err)
		}
	}
	if strings.TrimSpace(cfg.Endpoint) == "" {
		return config{}, errors.New("DIY_HOST_ENDPOINT is required")
	}
	if strings.TrimSpace(cfg.ReportKey) == "" {
		return config{}, errors.New("DIY_HOST_REPORT_KEY is required")
	}
	if cfg.Interval <= 0 {
		return config{}, fmt.Errorf("DIY_HOST_INTERVAL must be positive, got %s", cfg.Interval)
	}
	return cfg, nil
}

func loadEnvFile() (map[string]string, string, error) {
	path := strings.TrimSpace(os.Getenv(ConfigPath))
	explicit := path != ""
	if path == "" {
		for _, candidate := range []string{"/etc/diy-host/env", ".env"} {
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				path = candidate
				break
			}
		}
	}
	if path == "" {
		return nil, "", nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if explicit {
			return nil, "", fmt.Errorf("read %s: %w", path, err)
		}
		return nil, "", nil
	}
	if info.IsDir() {
		return nil, "", fmt.Errorf("%s is a directory", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, "", fmt.Errorf("%s is readable by group or others; use mode 0600", path)
	}
	values, err := parseEnvFile(path)
	if err != nil {
		return nil, "", err
	}
	return values, path, nil
}

func parseEnvFile(path string) (map[string]string, error) {
	values, err := envfile.Parse(path)
	if err != nil {
		return nil, err
	}
	for key := range values {
		if (strings.HasPrefix(key, "DIY_HOST_") || strings.HasPrefix(key, "DIY_ORCHESTRATOR_")) && !knownHostKeys[key] {
			return nil, fmt.Errorf("%s: unknown key %q", path, key)
		}
	}
	return values, nil
}

func envTrue(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
