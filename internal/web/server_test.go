package web

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hutchx86/diy-orchestrator/integrations/builtin"
	alertstore "github.com/hutchx86/diy-orchestrator/internal/alerts"
	"github.com/hutchx86/diy-orchestrator/internal/authn"
	"github.com/hutchx86/diy-orchestrator/internal/info"
	"github.com/hutchx86/diy-orchestrator/internal/store"
)

func testServer(t *testing.T, perMinute int, now time.Time) (*Server, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir, bytes.Repeat([]byte{6}, 32), store.Options{KeyTTL: 24 * time.Hour, KeyRenewWindow: 8 * time.Hour})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	srv, err := New(Config{
		Store:            st,
		AuditPath:        filepath.Join(dir, "audit.jsonl"),
		DevNoAuth:        true,
		Integrations:     builtin.MustNew(),
		StaleAfter:       time.Minute,
		ReportsPerMinute: perMinute,
		Now:              func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	return srv, st
}

func project(t *testing.T, st *store.Store, name, kind string) (store.ProjectView, string) {
	t.Helper()
	p, token, err := st.CreateProject(name, kind, 0)
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	return p, token
}

func reportBody(kind string, at time.Time) []byte {
	d := info.DeviceInfo{
		Schema:      info.SchemaV1,
		CollectedAt: at,
		Kind:        kind,
		Instance: info.Instance{
			ID:     "dev-1",
			Name:   "dev-1",
			Health: "ok",
		},
		Metrics: []info.Metric{
			{Key: "cpu.percent", Label: "CPU", Unit: "percent", Value: 12.0},
		},
	}
	b, _ := json.Marshal(d)
	return b
}

func TestFirstRunRedirectsToSetup(t *testing.T) {
	now := time.Now().UTC()
	srv, _ := testServer(t, 60, now)
	key := bytes.Repeat([]byte{7}, 32)
	auth, err := authn.New(t.TempDir()+"/auth.json", key, false)
	if err != nil {
		t.Fatal(err)
	}
	srv.cfg.Auth = auth
	srv.cfg.DevNoAuth = false

	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/", nil))
	if rr.Code != http.StatusFound || rr.Header().Get("Location") != "/auth/setup" {
		t.Fatalf("first-run page = %d Location=%q", rr.Code, rr.Header().Get("Location"))
	}
	rr = serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/api/v1/fleet", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("first-run API = %d, want 401", rr.Code)
	}
	rr = serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/auth/setup", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("setup page = %d", rr.Code)
	}
}

func TestSettingsRendersSecurityForms(t *testing.T) {
	now := time.Now().UTC()
	srv, _ := testServer(t, 60, now)
	key := bytes.Repeat([]byte{8}, 32)
	auth, err := authn.New(t.TempDir()+"/auth.json", key, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := auth.SetPassword("admin", "a-long-test-password"); err != nil {
		t.Fatal(err)
	}
	srv.cfg.Auth = auth
	srv.cfg.DevNoAuth = false
	session, err := auth.NewSessionValue("admin", "")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/settings", nil)
	req.AddCookie(&http.Cookie{Name: "diyo_session", Value: session})
	rr := serve(srv.Handler(), req)
	if rr.Code != http.StatusOK {
		t.Fatalf("settings = %d: %s", rr.Code, rr.Body.String())
	}
	for _, want := range []string{"Administrator access", "Change password", "Single sign-on", "Local login"} {
		if !strings.Contains(rr.Body.String(), want) {
			t.Errorf("settings page missing %q", want)
		}
	}
}

func postReveal(t *testing.T, h http.Handler, location, csrf string, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{"csrf": {csrf}}.Encode()
	req := httptest.NewRequest(http.MethodPost, location+"/reveal", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	return serve(h, req)
}

func serve(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestReportAccepted(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	_, token := project(t, st, "key-1", "diy-key")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/report", bytes.NewReader(reportBody("diy-key", now)))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rr := serve(srv.Handler(), req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if got := st.Snapshot(); len(got) != 1 || got[0].Report == nil {
		t.Fatal("report was not stored")
	}
}

func TestReportUnauthorized(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	_, token := project(t, st, "key-1", "diy-key")

	for _, auth := range []string{"", "Bearer nope", "Bearer diyo_0000000000000000_" + strings.Repeat("0", 64)} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/report", bytes.NewReader(reportBody("diy-key", now)))
		req.Header.Set("Content-Type", "application/json")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rr := serve(srv.Handler(), req)
		if rr.Code != http.StatusUnauthorized {
			t.Errorf("auth %q: status = %d", auth, rr.Code)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/report", bytes.NewReader(reportBody("diy-key", now)))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	if rr := serve(srv.Handler(), req); rr.Code != http.StatusAccepted {
		t.Fatalf("valid key: status = %d", rr.Code)
	}
}

func TestReportRevoked(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, token := project(t, st, "key-1", "diy-key")
	if err := st.RevokeKey(p.ID, p.Keys[0].ID); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/report", bytes.NewReader(reportBody("diy-key", now)))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	if rr := serve(srv.Handler(), req); rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d", rr.Code)
	}
}

func TestReportKindMismatch(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	_, token := project(t, st, "key-1", "diy-key")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/report", bytes.NewReader(reportBody("diy-port", now)))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	if rr := serve(srv.Handler(), req); rr.Code != http.StatusConflict {
		t.Fatalf("status = %d", rr.Code)
	}
}

func TestReportInvalidSchema(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	_, token := project(t, st, "key-1", "diy-key")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/report", strings.NewReader(`{"schema":"wrong"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	if rr := serve(srv.Handler(), req); rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rr.Code)
	}
}

func TestReportTooLarge(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	_, token := project(t, st, "key-1", "diy-key")
	body := strings.NewReader(`{"schema":"diy.info/v1","kind":"diy-key","instance":{"id":"x","health":"ok"},"metrics":[],"states":[],"entities":[],"padding":"` +
		strings.Repeat("a", maxReportBytes) + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/report", body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	if rr := serve(srv.Handler(), req); rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d", rr.Code)
	}
}

func TestReportContentType(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	_, token := project(t, st, "key-1", "diy-key")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/report", bytes.NewReader(reportBody("diy-key", now)))
	req.Header.Set("Authorization", "Bearer "+token)
	if rr := serve(srv.Handler(), req); rr.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d", rr.Code)
	}
}

func TestReportRateLimit(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 1, now)
	_, token := project(t, st, "key-1", "diy-key")

	last := 0
	for i := 0; i < 6; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/report", bytes.NewReader(reportBody("diy-key", now)))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		last = serve(srv.Handler(), req).Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("sixth status = %d, want 429", last)
	}
}

func TestCSRFRequired(t *testing.T) {
	now := time.Now().UTC()
	srv, _ := testServer(t, 60, now)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/projects", strings.NewReader(`{"name":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	if rr := serve(srv.Handler(), req); rr.Code != http.StatusForbidden {
		t.Fatalf("status = %d", rr.Code)
	}
}

func TestAdminCreateAndList(t *testing.T) {
	now := time.Now().UTC()
	srv, _ := testServer(t, 60, now)
	h := srv.Handler()

	csrf := serve(h, httptest.NewRequest(http.MethodGet, "/csrf", nil))
	if csrf.Code != http.StatusOK {
		t.Fatalf("csrf status = %d", csrf.Code)
	}
	var tokenResp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(csrf.Body.Bytes(), &tokenResp); err != nil {
		t.Fatalf("csrf decode: %v", err)
	}
	cookies := csrf.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("csrf cookie was not set")
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/projects", strings.NewReader(`{"name":"created-key","kind":"diy-key"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", tokenResp.Token)
	req.AddCookie(cookies[0])
	rr := serve(h, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var created struct {
		APIKey string `json:"api_key"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("create decode: %v", err)
	}
	if !strings.HasPrefix(created.APIKey, "diyo_") {
		t.Fatalf("api_key = %q", created.APIKey)
	}

	list := serve(h, httptest.NewRequest(http.MethodGet, "/api/v1/admin/projects", nil))
	if list.Code != http.StatusOK {
		t.Fatalf("list status = %d", list.Code)
	}
	if strings.Contains(list.Body.String(), created.APIKey) {
		t.Fatal("list response leaked the plaintext key")
	}
}

func TestFleetPage(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, token := project(t, st, "key-1", "diy-key")
	if err := st.RecordReport(p.ID, p.Keys[0].ID, infoFrom(reportBody("diy-key", now)), now); err != nil {
		t.Fatal(err)
	}
	_ = token
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{"Fleet overview", "key-1", "dev-1"} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}
}

func TestDeploymentsPage(t *testing.T) {
	now := time.Now().UTC()
	srv, _ := testServer(t, 60, now)
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{"New deployment", "Report endpoint", "Enrolled deployments"} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}
}

func TestDeploymentsGroupedByKind(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	project(t, st, "hub", "diy-sdwan")
	project(t, st, "key-1", "diy-key")
	project(t, st, "port-1", "diy-port")
	project(t, st, "unassigned", "")

	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{"<h3>diy-sdwan</h3>", "<h3>diy-key</h3>", "<h3>diy-port</h3>", "<h3>Unassigned</h3>"} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing group %q", want)
		}
	}
	if strings.Contains(body, "Add key") || strings.Contains(body, "TTL days") {
		t.Error("key controls should not be on the deployments list")
	}
}

func TestDeploymentKeysOnDetailPage(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")

	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{"Access keys", "Add key", "TTL days", "auto-renews", p.Keys[0].ID,
		"ID: " + p.ID} {
		if !strings.Contains(body, want) {
			t.Errorf("deployment page is missing %q", want)
		}
	}
}

func TestRevokedKeyCanBeDeleted(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")
	keyID := p.Keys[0].ID
	csrf, cookie := csrfPair(t, srv.Handler())

	active := httptest.NewRequest(http.MethodDelete,
		"/api/v1/admin/projects/"+p.ID+"/keys/"+keyID, nil)
	active.Header.Set("X-CSRF-Token", csrf)
	active.AddCookie(cookie)
	if rr := serve(srv.Handler(), active); rr.Code != http.StatusBadRequest {
		t.Fatalf("deleting an active key = %d, want 400", rr.Code)
	}

	if err := st.RevokeKey(p.ID, keyID); err != nil {
		t.Fatal(err)
	}
	page := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil))
	if !strings.Contains(page.Body.String(), "/keys/"+keyID+"/delete") {
		t.Fatal("revoked key has no delete control")
	}

	form := url.Values{"csrf": {csrf}}
	req := httptest.NewRequest(http.MethodPost,
		"/deployments/"+p.ID+"/keys/"+keyID+"/delete", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	if rr := serve(srv.Handler(), req); rr.Code != http.StatusSeeOther {
		t.Fatalf("delete form = %d, want 303", rr.Code)
	}
	got, ok := st.Get(p.ID)
	if !ok || len(got.Keys) != 0 {
		t.Fatalf("keys after delete = %+v", got.Keys)
	}
}

func TestDeploymentShowsGapAndOutage(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")

	mk := func(at time.Time) info.DeviceInfo {
		return info.DeviceInfo{
			Schema: info.SchemaV1, CollectedAt: at, Kind: "diy-key",
			Instance: info.Instance{ID: "dev-1", Name: "dev-1", Health: "ok"},
			Metrics:  []info.Metric{{Key: "cpu.percent", Label: "CPU", Unit: "percent", Value: 10}},
		}
	}
	for _, at := range []time.Time{
		now.Add(-20 * time.Minute), now.Add(-20*time.Minute + 5*time.Second),
		now.Add(-20*time.Minute + 10*time.Second), now.Add(-10 * time.Minute),
	} {
		if err := st.RecordReport(p.ID, p.Keys[0].ID, mk(at), at); err != nil {
			t.Fatal(err)
		}
	}
	report := mk(now)
	report.Outage = &info.Outage{
		Start: now.Add(-20 * time.Minute), End: now, Failures: 7,
		LastError: "connection refused",
	}
	if err := st.RecordReport(p.ID, p.Keys[0].ID, report, now); err != nil {
		t.Fatal(err)
	}

	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil))
	body := rr.Body.String()
	for _, want := range []string{"spark-gap", "Last report outage", "connection refused", "7 failed"} {
		if !strings.Contains(body, want) {
			t.Errorf("deployment page missing %q", want)
		}
	}
}

func TestDeploymentIntervalIsInline(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")
	d := infoFrom(reportBody("diy-key", now))
	d.Capabilities = []string{"settings.set_interval"}
	if err := st.RecordReport(p.ID, p.Keys[0].ID, d, now); err != nil {
		t.Fatal(err)
	}
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{"Set report interval", `name="param_seconds"`, `action="/deployments/` + p.ID + `/commands"`, `id="access-keys"`, `key-action-form`} {
		if !strings.Contains(body, want) {
			t.Errorf("deployment page missing inline interval control %q", want)
		}
	}
	if strings.Contains(body, "?group=") {
		t.Error("deployment page still uses the group submenu")
	}
}

func TestAlertsPageAndDismiss(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	store, err := alertstore.Open(t.TempDir() + "/alerts.json")
	if err != nil {
		t.Fatal(err)
	}
	srv.cfg.Alerts = store
	p, _ := project(t, st, "key-1", "diy-key")
	report := info.DeviceInfo{
		Schema: info.SchemaV1, CollectedAt: now, Kind: "diy-key",
		Instance: info.Instance{ID: "dev-1", Name: "dev-1", Health: "degraded"},
	}
	if err := st.RecordReport(p.ID, p.Keys[0].ID, report, now); err != nil {
		t.Fatal(err)
	}

	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/alerts", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("alerts status = %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{"Instance health: degraded", "Dismiss", "active", "status warn"} {
		if !strings.Contains(body, want) {
			t.Errorf("alerts page missing %q", want)
		}
	}
	list := store.List()
	if len(list) != 1 || store.CountActive() != 1 {
		t.Fatalf("alerts = %+v active=%d", list, store.CountActive())
	}
	fleet := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/", nil)).Body.String()
	if !strings.Contains(fleet, `<div class="k">Open alerts</div><div class="v bad">1</div>`) ||
		!strings.Contains(fleet, `<span class="count bad">1</span>`) {
		t.Fatalf("fleet and sidebar alert counts do not match the active alert store: %s", fleet)
	}

	csrf, cookie := csrfPair(t, srv.Handler())
	form := url.Values{"csrf": {csrf}}
	req := httptest.NewRequest(http.MethodPost, "/alerts/"+list[0].ID+"/dismiss", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	if rr := serve(srv.Handler(), req); rr.Code != http.StatusSeeOther {
		t.Fatalf("dismiss status = %d", rr.Code)
	}
	if store.CountActive() != 0 {
		t.Fatal("dismissed alert is still active")
	}
	fleet = serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/", nil)).Body.String()
	if strings.Contains(fleet, `<span class="count bad">1</span>`) {
		t.Fatal("sidebar still shows the dismissed alert")
	}
	if !strings.Contains(fleet, `<div class="k">Open alerts</div><div class="v bad">0</div>`) {
		t.Fatal("fleet alert count did not drop to zero after dismiss")
	}
	rr = serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/alerts", nil))
	if !strings.Contains(rr.Body.String(), "dismissed") {
		t.Error("dismissed alert is not retained on the page")
	}
}

func TestRelayOutageAlertClearsFleetAndDeployment(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	store, err := alertstore.Open(t.TempDir() + "/alerts.json")
	if err != nil {
		t.Fatal(err)
	}
	srv.cfg.Alerts = store
	p, _ := project(t, st, "key-1", "diy-key")
	report := info.DeviceInfo{
		Schema: info.SchemaV1, CollectedAt: now, Kind: "diy-key",
		Instance: info.Instance{ID: "dev-1", Name: "dev-1", Health: "ok"},
		Outage: &info.Outage{
			Start: now.Add(-time.Minute), End: now, Failures: 3, LastError: "connection refused",
		},
	}
	if err := st.RecordReport(p.ID, p.Keys[0].ID, report, now); err != nil {
		t.Fatal(err)
	}

	fleet := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/", nil)).Body.String()
	if !strings.Contains(fleet, "report outage") {
		t.Fatal("fleet does not show the report outage")
	}
	alertsPage := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/alerts", nil)).Body.String()
	if !strings.Contains(alertsPage, "Report outage") {
		t.Fatal("alerts page does not list the report outage")
	}
	list := store.List()
	if len(list) != 1 || store.CountActive() != 1 {
		t.Fatalf("alerts = %+v active=%d", list, store.CountActive())
	}

	csrf, cookie := csrfPair(t, srv.Handler())
	form := url.Values{"csrf": {csrf}}
	req := httptest.NewRequest(http.MethodPost, "/alerts/"+list[0].ID+"/dismiss", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	if rr := serve(srv.Handler(), req); rr.Code != http.StatusSeeOther {
		t.Fatalf("dismiss status = %d", rr.Code)
	}
	fleet = serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/", nil)).Body.String()
	if strings.Contains(fleet, "report outage") {
		t.Error("dismissed report outage still appears on the fleet")
	}
	deployment := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil)).Body.String()
	if strings.Contains(deployment, "Last report outage") {
		t.Error("dismissed report outage still appears on the deployment page")
	}
}

func TestSecretResultOneTimeReveal(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "hub", "diy-sdwan")
	cmd, err := srv.cfg.Control.Submit(p.ID, "diy-sdwan", "site.config",
		map[string]any{"site_id": "site-a"}, false, "admin")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if _, ok := srv.cfg.Control.Next(p.ID); !ok {
		t.Fatal("command was not delivered")
	}
	if _, err := srv.cfg.Control.Result(p.ID, cmd.ID, "succeeded",
		map[string]any{"site_id": "site-a", "config": "SECRET-CONFIG"}, ""); err != nil {
		t.Fatalf("Result: %v", err)
	}
	h := srv.Handler()

	page := serve(h, httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil))
	if page.Code != http.StatusOK {
		t.Fatalf("page status = %d", page.Code)
	}
	body := page.Body.String()
	if !strings.Contains(body, "Reveal result once") {
		t.Fatal("page has no reveal control")
	}
	if strings.Contains(body, "SECRET-CONFIG") {
		t.Fatal("secret is in the command history")
	}

	csrf, cookie := csrfPair(t, h)
	form := url.Values{"csrf": {csrf}}
	req := httptest.NewRequest(http.MethodPost, "/deployments/"+p.ID+"/commands/"+cmd.ID+"/reveal",
		strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rr := serve(h, req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("reveal status = %d, body = %s", rr.Code, rr.Body.String())
	}
	loc := rr.Header().Get("Location")
	if !strings.HasPrefix(loc, "/deployments/results/") {
		t.Fatalf("location = %q", loc)
	}
	revealed := postReveal(t, h, loc, csrf, cookie)
	if !strings.Contains(revealed.Body.String(), "SECRET-CONFIG") {
		t.Fatal("reveal page is missing the result")
	}
	again := postReveal(t, h, loc, csrf, cookie)
	if strings.Contains(again.Body.String(), "SECRET-CONFIG") {
		t.Fatal("result was served twice")
	}
	if !strings.Contains(again.Body.String(), "already shown") {
		t.Fatal("second visit does not explain the one-time link")
	}
	after := serve(h, httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil))
	if !strings.Contains(after.Body.String(), "revealed and discarded") {
		t.Fatal("history does not mark the result as revealed")
	}
}

func TestProtectSettingsForm(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "garage-port", "diy-port")
	h := srv.Handler()
	csrf, cookie := csrfPair(t, h)
	post := func(values url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/deployments/"+p.ID+"/protect", strings.NewReader(values.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(cookie)
		return serve(h, req)
	}

	rr := post(url.Values{"csrf": {csrf}, "console_host": {"192.0.2.10"}, "api_key": {"test-key"}, "insecure": {"1"}})
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("save status = %d", rr.Code)
	}
	settings, ok, err := st.Protect(p.ID)
	if err != nil || !ok || settings.APIKey != "test-key" || !settings.Insecure || settings.Host != "192.0.2.10" {
		t.Fatalf("settings = %+v, %v, %v", settings, ok, err)
	}

	rr = post(url.Values{"csrf": {csrf}, "console_host": {"192.0.2.10"}, "insecure": {"1"}})
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("blank-key status = %d", rr.Code)
	}
	if settings, _, _ := st.Protect(p.ID); settings.APIKey != "test-key" {
		t.Fatal("blank key should keep the stored key")
	}

	rr = post(url.Values{"csrf": {csrf}, "action": {"clear"}})
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("clear status = %d", rr.Code)
	}
	if _, ok, _ := st.Protect(p.ID); ok {
		t.Fatal("key should be cleared")
	}

	// A legacy unpinned setting must not fall back to the console named by
	// the last report when the operator saves with an empty host field.
	if err := st.SetProtect(p.ID, store.ProtectSettings{APIKey: "legacy-key"}); err != nil {
		t.Fatal(err)
	}
	rr = post(url.Values{"csrf": {csrf}})
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Enter the Protect console host") {
		t.Fatalf("unpinned save = %d: %s", rr.Code, rr.Body.String())
	}
	if settings, _, _ := st.Protect(p.ID); settings.APIKey != "legacy-key" || settings.Host != "" {
		t.Fatalf("unpinned save changed settings: %+v", settings)
	}
}

func TestDeleteUnfinishedDeployment(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "unfinished-port", "diy-port") // never reported
	h := srv.Handler()

	page := serve(h, httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil))
	if page.Code != http.StatusOK {
		t.Fatalf("status = %d", page.Code)
	}
	if !strings.Contains(page.Body.String(), "Delete deployment") {
		t.Fatal("unfinished deployment has no delete action")
	}

	csrf, cookie := csrfPair(t, h)
	post := func(text string) *httptest.ResponseRecorder {
		form := url.Values{"csrf": {csrf}}
		if text != "" {
			form.Set("confirm", "1")
			form.Set("confirm_text", text)
		}
		req := httptest.NewRequest(http.MethodPost, "/deployments/"+p.ID+"/delete", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(cookie)
		return serve(h, req)
	}

	if rr := post(""); rr.Code != http.StatusOK {
		t.Fatalf("unconfirmed status = %d", rr.Code)
	}
	if _, ok := st.Get(p.ID); !ok {
		t.Fatal("unconfirmed delete removed the project")
	}
	if rr := post("delete"); rr.Code != http.StatusOK {
		t.Fatalf("wrong confirmation status = %d", rr.Code)
	}

	rr := post("Delete")
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/deployments" {
		t.Fatalf("delete status = %d, location = %q", rr.Code, rr.Header().Get("Location"))
	}
	if _, ok := st.Get(p.ID); ok {
		t.Fatal("deleted project is still present")
	}
}

func TestDeleteProjectAPI(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "api-port", "diy-port")
	h := srv.Handler()
	csrf, cookie := csrfPair(t, h)

	call := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/projects/"+p.ID, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		req.AddCookie(cookie)
		return serve(h, req)
	}

	if rr := call(`{"confirm":false}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed status = %d", rr.Code)
	}
	if rr := call(`{"confirm":true}`); rr.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d", rr.Code)
	}
	if _, ok := st.Get(p.ID); ok {
		t.Fatal("deleted project is still present")
	}
}

func TestDeploymentTypes(t *testing.T) {
	now := time.Now().UTC()
	srv, _ := testServer(t, 60, now)
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/new", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{
		"diy-port", "diy-key", "diy-switch", "diy-sdwan", "diy-phone", "Other",
		"Quick", "Quick soon", "Manual", "Import", "New deployment",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}
}

func TestDeploymentForms(t *testing.T) {
	now := time.Now().UTC()
	srv, _ := testServer(t, 60, now)
	cases := []struct {
		path string
		want string
	}{
		{"/setup/diy-port?mode=quick", "Quick install: diy-port"},
		{"/setup/diy-key?mode=manual", "Manual install: diy-key"},
		{"/setup/diy-sdwan?mode=import", "Import existing: diy-sdwan"},
		{"/setup/other?mode=manual", "Manual install: Other"},
	}
	for _, c := range cases {
		rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, c.path, nil))
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), c.want) {
			t.Errorf("%s: status = %d", c.path, rr.Code)
		}
	}

	for _, path := range []string{"/setup/diy-key?mode=quick", "/setup/other?mode=quick"} {
		rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusSeeOther {
			t.Errorf("%s: status = %d, want redirect", path, rr.Code)
		}
	}
}

func TestQuickSiteIssuesCommandAndRedeemsToken(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	h := srv.Handler()

	csrf := serve(h, httptest.NewRequest(http.MethodGet, "/csrf", nil))
	var tokenResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(csrf.Body.Bytes(), &tokenResp)
	form := url.Values{
		"name": {"quick-port"}, "mode": {"quick"}, "console": {"192.0.2.1"},
		"instance_name": {"main"}, "accel": {"cpu"}, "csrf": {tokenResp.Token},
	}
	req := httptest.NewRequest(http.MethodPost, "/setup/diy-port", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(csrf.Result().Cookies()[0])
	rr := serve(h, req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}

	created := postReveal(t, h, rr.Header().Get("Location"), tokenResp.Token, csrf.Result().Cookies()[0])
	if created.Code != http.StatusOK {
		t.Fatalf("created page status = %d", created.Code)
	}
	page := created.Body.String()
	for _, want := range []string{"Install command", "diyoe_", "/install/diy-port.sh", "Single use"} {
		if !strings.Contains(page, want) {
			t.Fatalf("created page is missing %q", want)
		}
	}
	if strings.Contains(page, "Report key") {
		t.Fatal("quick page leaked the report key")
	}

	token := regexp.MustCompile(`diyoe_[A-Za-z0-9_-]+`).FindString(page)
	if token == "" {
		t.Fatal("no enrollment token in the command")
	}

	body := `{"token":"` + token + `"}`
	enrollReq := httptest.NewRequest(http.MethodPost, "/api/v1/enroll", strings.NewReader(body))
	enrollReq.Header.Set("Content-Type", "application/json")
	enrolled := serve(h, enrollReq)
	if enrolled.Code != http.StatusOK {
		t.Fatalf("enroll status = %d, body = %s", enrolled.Code, enrolled.Body.String())
	}
	var out struct {
		Schema     string            `json:"schema"`
		Endpoint   string            `json:"report_endpoint"`
		Commands   string            `json:"commands_endpoint"`
		ReportKey  string            `json:"report_key"`
		ControlKey string            `json:"control_key"`
		Interval   int               `json:"interval_seconds"`
		Project    map[string]string `json:"project"`
	}
	if err := json.Unmarshal(enrolled.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Schema != "diy.enroll/v1" || out.Project["name"] != "quick-port" || out.Project["kind"] != "diy-port" {
		t.Fatalf("unexpected enroll response: %+v", out)
	}
	if !strings.HasPrefix(out.ReportKey, "diyo_") || !strings.HasPrefix(out.ControlKey, "diyo_") {
		t.Fatalf("keys missing: %+v", out)
	}
	if out.Interval != 30 || out.Endpoint != "http://example.com/api/v1/report" || out.Commands != "http://example.com/api/v1/commands" {
		t.Fatalf("unexpected endpoints: %+v", out)
	}
	if len(st.Snapshot()) != 1 {
		t.Fatalf("projects = %d, want 1", len(st.Snapshot()))
	}

	againReq := httptest.NewRequest(http.MethodPost, "/api/v1/enroll", strings.NewReader(body))
	againReq.Header.Set("Content-Type", "application/json")
	again := serve(h, againReq)
	if again.Code != http.StatusUnauthorized {
		t.Fatalf("second redeem status = %d, want 401", again.Code)
	}
}

func TestQuickFormRejectsBadInput(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	h := srv.Handler()

	csrf := serve(h, httptest.NewRequest(http.MethodGet, "/csrf", nil))
	var tokenResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(csrf.Body.Bytes(), &tokenResp)
	form := url.Values{
		"name": {"quick-port"}, "mode": {"quick"}, "console": {"bad host; rm -rf /"},
		"instance_name": {"main"}, "csrf": {tokenResp.Token},
	}
	req := httptest.NewRequest(http.MethodPost, "/setup/diy-port", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(csrf.Result().Cookies()[0])
	rr := serve(h, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "console host") {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if len(st.Snapshot()) != 0 {
		t.Fatal("a project was created for invalid input")
	}
}

func TestQuickInstallScript(t *testing.T) {
	now := time.Now().UTC()
	srv, _ := testServer(t, 60, now)
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/install/diy-port.sh", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{"#!/bin/sh", "--orchestrator", "/etc/diy-port/orchestrator.env", "DIYPORT_ORCHESTRATOR_CONTROL_KEY", "DIYPORT_ORCHESTRATOR_ENDPOINT="} {
		if !strings.Contains(body, want) {
			t.Errorf("script is missing %q", want)
		}
	}
	if strings.Contains(body, "printf 'DIY_ORCHESTRATOR_") {
		t.Error("script writes the legacy orchestrator env names")
	}
}

func TestOneTimeKeyPage(t *testing.T) {
	now := time.Now().UTC()
	srv, _ := testServer(t, 60, now)
	h := srv.Handler()

	csrf := serve(h, httptest.NewRequest(http.MethodGet, "/csrf", nil))
	var tokenResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(csrf.Body.Bytes(), &tokenResp)
	cookies := csrf.Result().Cookies()

	form := url.Values{"name": {"form-key"}, "mode": {"manual"}, "csrf": {tokenResp.Token}}
	req := httptest.NewRequest(http.MethodPost, "/setup/diy-key", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookies[0])
	rr := serve(h, req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	location := rr.Header().Get("Location")
	if !strings.HasPrefix(location, "/deployments/created/") {
		t.Fatalf("Location = %q", location)
	}

	created := postReveal(t, h, location, tokenResp.Token, cookies[0])
	if created.Code != http.StatusOK || !strings.Contains(created.Body.String(), "diyo_") {
		t.Fatalf("created page status = %d", created.Code)
	}
	createdBody := created.Body.String()
	for _, want := range []string{"Report key", "Control key"} {
		if !strings.Contains(createdBody, want) {
			t.Errorf("created page is missing %q", want)
		}
	}
	if strings.Count(createdBody, "diyo_") < 2 {
		t.Fatal("created page did not show both keys")
	}
	again := postReveal(t, h, location, tokenResp.Token, cookies[0])
	if !strings.Contains(again.Body.String(), "expired") {
		t.Fatal("one-time key page was reusable")
	}
}

func TestOldProjectRoutesRedirect(t *testing.T) {
	now := time.Now().UTC()
	srv, _ := testServer(t, 60, now)
	cases := map[string]string{
		"/projects":           "/deployments",
		"/projects/new":       "/deployments/new",
		"/projects/new/quick": "/setup/diy-port?mode=quick",
		"/projects/abc":       "/deployments/abc",
		"/projects/abc/sites": "/deployments/abc/sites",
	}
	for path, want := range cases {
		rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusMovedPermanently {
			t.Errorf("%s: status = %d, want 301", path, rr.Code)
			continue
		}
		if got := rr.Header().Get("Location"); got != want {
			t.Errorf("%s: Location = %q, want %q", path, got, want)
		}
	}
}

func TestOtherDeploymentRejectsUnknownKind(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	h := srv.Handler()

	csrf := serve(h, httptest.NewRequest(http.MethodGet, "/csrf", nil))
	var tokenResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(csrf.Body.Bytes(), &tokenResp)
	form := url.Values{"name": {"custom-1"}, "mode": {"manual"}, "kind": {"diy-custom"}, "csrf": {tokenResp.Token}}
	req := httptest.NewRequest(http.MethodPost, "/setup/other", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(csrf.Result().Cookies()[0])
	rr := serve(h, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "not installed") {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if projects := st.Snapshot(); len(projects) != 0 {
		t.Fatalf("projects = %+v, want none", projects)
	}
}

func TestSdwanKindKeepsItsOwnAccent(t *testing.T) {
	css, err := content.ReadFile("static/app.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(css), "\n") {
		if strings.Contains(line, "k-sdwan") && strings.Contains(line, "var(--accent)") {
			t.Fatalf("sdwan kind still follows the global accent: %s", line)
		}
	}
}

func TestCleanupCSSTokensAndWrapping(t *testing.T) {
	css, err := content.ReadFile("static/app.css")
	if err != nil {
		t.Fatal(err)
	}
	text := string(css)
	for _, want := range []string{
		".hint { font-size: 11.5px; color: var(--muted); margin: 6px 0 0; overflow-wrap: anywhere; }",
		"overflow-wrap: anywhere; word-break: break-word;",
		".kind.k-inference", ".kind.k-host", ".spark.k-inference", ".spark.k-host",
		".type-card.k-inference", ".type-card.k-host",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("app.css missing cleanup rule %q", want)
		}
	}
}

func TestTrustedProxyClientIP(t *testing.T) {
	_, network, err := net.ParseCIDR("127.0.0.1/32")
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{trustedProxies: []*net.IPNet{network}}
	var got string
	handler := srv.proxyHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.RemoteAddr
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.9, 127.0.0.1")
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if got != "203.0.113.9:0" {
		t.Fatalf("trusted proxy address = %q", got)
	}

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "198.51.100.5:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if got != "198.51.100.5:1234" {
		t.Fatalf("untrusted peer address = %q", got)
	}

	// nginx's $proxy_add_x_forwarded_for appends the real peer to whatever
	// the client sent, so a forged left-hand entry must be ignored.
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Forwarded-For", "10.0.0.1, 198.51.100.7") // leak-allow: test address
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if got != "198.51.100.7:0" {
		t.Fatalf("spoofed X-Forwarded-For address = %q, want the right-most untrusted hop", got)
	}
}

func TestHealthz(t *testing.T) {
	now := time.Now().UTC()
	srv, _ := testServer(t, 60, now)
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rr.Code != http.StatusOK || strings.TrimSpace(rr.Body.String()) != `{"status":"ok"}` {
		t.Fatalf("status = %d body = %q", rr.Code, rr.Body.String())
	}
}

func infoFrom(b []byte) info.DeviceInfo {
	var d info.DeviceInfo
	_ = json.Unmarshal(b, &d)
	return d
}

func TestUnknownPathReturnsNotFound(t *testing.T) {
	now := time.Now().UTC()
	srv, _ := testServer(t, 60, now)
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/no-such-page", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown path = %d, want 404", rr.Code)
	}
}
