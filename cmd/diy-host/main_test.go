package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hutchx86/diy-orchestrator/internal/info"
)

func TestResolveHostUUID(t *testing.T) {
	if got, err := resolveHostUUID("machine-1", "host-a"); err != nil || got != "machine-1" {
		t.Fatalf("configured = %q, %v", got, err)
	}
	if _, err := resolveHostUUID("bad host", "host-a"); err == nil {
		t.Fatal("configured uuid with whitespace was accepted")
	}
	got, err := resolveHostUUID("", "host with space")
	if err != nil {
		t.Fatal(err)
	}
	if err := info.ValidHostUUID(got); err != nil {
		t.Fatalf("fallback uuid = %q: %v", got, err)
	}
}

func TestParseInterval(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{"30s", 30 * time.Second, false},
		{"2m", 2 * time.Minute, false},
		{"15", 15 * time.Second, false},
		{"0.5", 500 * time.Millisecond, false},
		{"0", 0, true},
		{"-5s", 0, true},
		{"-1", 0, true},
		{"soon", 0, true},
		{"", 0, true},
	} {
		got, err := parseInterval(tc.in)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("parseInterval(%q) = %v, %v; want %v, err %v", tc.in, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestHostConfigFileIsAuthoritative(t *testing.T) {
	path := filepath.Join(t.TempDir(), "env")
	body := "DIY_HOST_ENDPOINT='http://10.10.100.210:8099'\n" + // leak-allow: test address
		"DIY_HOST_REPORT_KEY=filed-key\n" +
		"DIY_HOST_INTERVAL=30s\n" +
		"DIY_HOST_STATE_DIR=/var/lib/diy-host\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DIY_HOST_CONFIG", path)
	t.Setenv("DIY_HOST_ENDPOINT", "http://wrong.example")
	t.Setenv("DIY_HOST_REPORT_KEY", "wrong-key")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Endpoint != "http://10.10.100.210:8099" || cfg.ReportKey != "filed-key" { // leak-allow: test address
		t.Fatalf("config did not prefer the file: %+v", cfg)
	}
	if cfg.Interval != 30*time.Second || cfg.StateDir != "/var/lib/diy-host" {
		t.Fatalf("config fields = %+v", cfg)
	}
}

func TestHostConfigRejectsUnknownKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(path, []byte("DIY_HOST_TYPO=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := parseEnvFile(path); err == nil || !strings.Contains(err.Error(), "unknown key") {
		t.Fatalf("parseEnvFile = %v, want unknown key error", err)
	}
}

func TestDetectAddressUsesRouteToEndpoint(t *testing.T) {
	// A UDP connect sends nothing; it only selects the source address.
	if got := detectAddress("http://127.0.0.1:8099"); got != "127.0.0.1" {
		t.Fatalf("detectAddress(loopback endpoint) = %q, want 127.0.0.1", got)
	}
}
