package web

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSettingsShowsDatabaseControls(t *testing.T) {
	srv, _ := testServer(t, 60, time.Now().UTC())
	body := get(t, srv, "/settings").Body.String()
	for _, want := range []string{"Database", "retention_hours", "Save retention", "Vacuum database", "Type <code>VACUUM</code>"} {
		if !strings.Contains(body, want) {
			t.Errorf("settings page is missing %q", want)
		}
	}
}

func TestSettingsRetentionChangesStore(t *testing.T) {
	srv, st := testServer(t, 60, time.Now().UTC())
	rec := postSettings(t, srv, "/settings/database/retention", map[string]string{
		"retention_hours": "24",
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("retention = %d, want 303", rec.Code)
	}
	if got := st.SampleRetention(); got != 24*time.Hour {
		t.Fatalf("retention = %s, want 24h", got)
	}
}

func TestSettingsVacuumRequiresTypedConfirmation(t *testing.T) {
	srv, _ := testServer(t, 60, time.Now().UTC())
	rec := postSettings(t, srv, "/settings/database/vacuum", map[string]string{
		"confirm": "wrong",
	})
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "error=") {
		t.Fatalf("wrong confirmation = %d %q, want error redirect", rec.Code, rec.Header().Get("Location"))
	}
	rec = postSettings(t, srv, "/settings/database/vacuum", map[string]string{
		"confirm": "VACUUM",
	})
	if rec.Code != http.StatusSeeOther || strings.Contains(rec.Header().Get("Location"), "error=") {
		t.Fatalf("vacuum = %d %q, want success redirect", rec.Code, rec.Header().Get("Location"))
	}
}
