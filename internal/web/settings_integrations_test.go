package web

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hutchx86/diy-orchestrator/integrations"
	"github.com/hutchx86/diy-orchestrator/integrations/builtin"
	"github.com/hutchx86/diy-orchestrator/internal/buildinfo"
	"github.com/hutchx86/diy-orchestrator/internal/integrationprefs"
	"github.com/hutchx86/diy-orchestrator/internal/store"
)

func newIntegrationSettingsServer(t *testing.T, integrationDir, prefsPath string) (*Server, *integrations.Registry) {
	t.Helper()
	st, err := store.Open(t.TempDir(), bytes.Repeat([]byte{7}, 32), store.Options{
		KeyTTL:         2 * time.Hour,
		KeyRenewWindow: time.Hour,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	reg, err := builtin.New()
	if err != nil {
		t.Fatalf("builtin.New: %v", err)
	}
	srv, err := New(Config{
		Store:                st,
		DevNoAuth:            true,
		Integrations:         reg,
		IntegrationDir:       integrationDir,
		IntegrationPrefsPath: prefsPath,
		StaleAfter:           time.Minute,
		ReportsPerMinute:     60,
		Now:                  func() time.Time { return time.Unix(0, 0) },
	})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	return srv, reg
}

func postSettings(t *testing.T, srv *Server, path string, form map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	csrf, cookie := csrfPair(t, srv.Handler())
	values := make([]string, 0, len(form)+1)
	values = append(values, "csrf="+csrf)
	for key, value := range form {
		values = append(values, key+"="+value)
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(strings.Join(values, "&")))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func writeIntegrationManifest(t *testing.T, dir, name, manifest string, script []byte) {
	t.Helper()
	sub := filepath.Join(dir, name)
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "integration.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if script != nil {
		if err := os.WriteFile(filepath.Join(sub, "install.sh"), script, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSettingsTogglesIntegrationAndPersists(t *testing.T) {
	prefsPath := filepath.Join(t.TempDir(), "integrations.json")
	srv, reg := newIntegrationSettingsServer(t, "", prefsPath)

	body := get(t, srv, "/settings").Body.String()
	if !strings.Contains(body, "Integrations") || !strings.Contains(body, "diy-port") {
		t.Fatalf("settings page does not list integrations:\n%s", body)
	}
	if !strings.Contains(body, "Category") || strings.Contains(body, "<th>Kind</th>") {
		t.Fatal("settings table does not show the Category column")
	}
	for _, want := range []string{"AI", "Network", "Communication", "Management"} {
		if !strings.Contains(body, ">"+want+"<") {
			t.Errorf("settings page is missing category %q", want)
		}
	}

	rec := postSettings(t, srv, "/settings/integrations/diy-port/disable", nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("disable = %d, want 303", rec.Code)
	}
	if reg.Enabled("diy-port") {
		t.Fatal("diy-port is still enabled")
	}
	disabled, exists, err := integrationprefs.Load(prefsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !exists || len(disabled) != 1 || disabled[0] != "diy-port" {
		t.Fatalf("preferences = %v exists=%v", disabled, exists)
	}

	rec = postSettings(t, srv, "/settings/integrations/diy-port/enable", nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("enable = %d, want 303", rec.Code)
	}
	if !reg.Enabled("diy-port") {
		t.Fatal("diy-port did not re-enable")
	}
	disabled, _, err = integrationprefs.Load(prefsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(disabled) != 0 {
		t.Fatalf("preferences still disable %v", disabled)
	}
}

func TestSettingsRefreshAddsManifestAndInstaller(t *testing.T) {
	dir := t.TempDir()
	writeIntegrationManifest(t, dir, "new", `{
      "schema":"diy.orchestrator.integration/v1",
      "kind":"diy-new","name":"diy-new","dependencies":["sh"],
      "install":{"script":"install.sh","script_name":"diy-new.sh"}
    }`, []byte("#!/bin/sh\necho new\n"))
	srv, reg := newIntegrationSettingsServer(t, dir, filepath.Join(t.TempDir(), "integrations.json"))

	rec := postSettings(t, srv, "/settings/integrations/refresh", nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("refresh = %d, want 303", rec.Code)
	}
	if !reg.Registered("diy-new") || !reg.Enabled("diy-new") {
		t.Fatal("new manifest was not registered and enabled")
	}
	install := get(t, srv, "/install/diy-new.sh")
	if install.Code != http.StatusOK || !strings.Contains(install.Body.String(), "echo new") {
		t.Fatalf("installer route = %d\n%s", install.Code, install.Body.String())
	}
	if body := get(t, srv, "/settings").Body.String(); !strings.Contains(body, "diy-new") {
		t.Error("settings does not show the new integration")
	}
}

func TestSettingsRefreshBlocksMissingDependencyAndPromotesIt(t *testing.T) {
	binDir := t.TempDir()
	command := "diy-test-dep-9f3a"
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := t.TempDir()
	writeIntegrationManifest(t, dir, "blocked", `{
      "schema":"diy.orchestrator.integration/v1",
      "kind":"diy-blocked","name":"diy-blocked","dependencies":["`+command+`"]
    }`, nil)
	srv, reg := newIntegrationSettingsServer(t, dir, filepath.Join(t.TempDir(), "integrations.json"))

	rec := postSettings(t, srv, "/settings/integrations/refresh", nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("refresh = %d, want 303", rec.Code)
	}
	if !reg.Registered("diy-blocked") {
		t.Fatal("blocked manifest was not registered")
	}
	if reg.Enabled("diy-blocked") {
		t.Fatal("a manifest with a missing dependency was enabled")
	}
	reason := reg.Blocked("diy-blocked")
	if !strings.Contains(reason, command) {
		t.Fatalf("blocked reason = %q", reason)
	}
	if body := get(t, srv, "/settings").Body.String(); !strings.Contains(body, "restart required") {
		t.Error("settings does not show the restart prompt")
	}

	rec = postSettings(t, srv, "/settings/integrations/diy-blocked/enable", nil)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "error=") {
		t.Fatalf("enabling a blocked integration = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if reg.Enabled("diy-blocked") {
		t.Fatal("a blocked integration was enabled")
	}

	if err := os.WriteFile(filepath.Join(binDir, command), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rec = postSettings(t, srv, "/settings/integrations/refresh", nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("second refresh = %d, want 303", rec.Code)
	}
	reason = reg.Blocked("diy-blocked")
	if !strings.Contains(reason, "dependencies are now satisfied") {
		t.Fatalf("blocked reason after install = %q", reason)
	}
	if reg.Enabled("diy-blocked") {
		t.Fatal("the integration must stay disabled until a restart")
	}
}

func TestSettingsRefreshButtonOnlyWithIntegrationDir(t *testing.T) {
	srv, _ := newIntegrationSettingsServer(t, "", filepath.Join(t.TempDir(), "integrations.json"))
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/settings", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("settings without dir = %d", rr.Code)
	}
	body := rr.Body.String()
	if strings.Contains(body, "/settings/integrations/refresh") {
		t.Error("Refresh button shown without an integration directory")
	}
	if !strings.Contains(body, "No integration directory is configured") {
		t.Error("settings page does not explain why Refresh is hidden")
	}

	dir := t.TempDir()
	srv, _ = newIntegrationSettingsServer(t, dir, filepath.Join(t.TempDir(), "integrations.json"))
	rr = serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/settings", nil))
	if !strings.Contains(rr.Body.String(), "/settings/integrations/refresh") {
		t.Error("Refresh button missing with an integration directory")
	}
}

func TestSettingsRefreshBlocksOldOrchestrator(t *testing.T) {
	old := buildinfo.Version
	buildinfo.Version = "1.0.0"
	t.Cleanup(func() { buildinfo.Version = old })

	dir := t.TempDir()
	writeIntegrationManifest(t, dir, "future", `{
      "schema":"diy.orchestrator.integration/v1",
      "kind":"diy-future","name":"diy-future","min_version":"2.0.0"
    }`, nil)
	srv, reg := newIntegrationSettingsServer(t, dir, filepath.Join(t.TempDir(), "integrations.json"))

	if rec := postSettings(t, srv, "/settings/integrations/refresh", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("refresh = %d, want 303", rec.Code)
	}
	if reg.Enabled("diy-future") {
		t.Fatal("a manifest for a newer orchestrator was enabled")
	}
	if reason := reg.Blocked("diy-future"); !strings.Contains(reason, "requires orchestrator 2.0.0") {
		t.Fatalf("blocked reason = %q", reason)
	}
}
