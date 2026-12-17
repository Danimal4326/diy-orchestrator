package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hutchx86/diy-orchestrator/integrations/diyport"
	"github.com/hutchx86/diy-orchestrator/internal/info"
	"github.com/hutchx86/diy-orchestrator/internal/store"
)

func TestPortProtectNames(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "garage-port", "diy-port")
	d := infoFrom(reportBody("diy-port", now))
	d.Entities = []info.Entity{{
		ID: "020000000001", Kind: "camera", Name: "020000000001", Health: "ok", // leak-allow: documentation MAC
	}}
	d.States = []info.State{{Key: "console", Label: "Console", Value: "192.0.2.10:7442", Severity: "ok"}}
	if err := st.RecordReport(p.ID, p.Keys[0].ID, d, now); err != nil {
		t.Fatal(err)
	}
	if err := st.SetProtect(p.ID, store.ProtectSettings{APIKey: "test-key", Host: "192.0.2.10:7442", Insecure: true}); err != nil {
		t.Fatal(err)
	}
	var gotHost, gotKey string
	var gotInsecure bool
	srv.cfg.ProtectCameraNames = func(host, key string, insecure bool) (map[string]string, error) {
		gotHost, gotKey, gotInsecure = host, key, insecure
		return map[string]string{"020000000001": "Driveway"}, nil
	}

	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{"Protect integration", "Driveway", "02:00:00:00:00:01", "API key <b>set"} { // leak-allow: documentation MAC
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}
	if strings.Contains(body, "test-key") {
		t.Fatal("API key was rendered into the page")
	}
	if gotHost != "192.0.2.10:7442" || gotKey != "test-key" || !gotInsecure {
		t.Fatalf("fetch args = %q %q %v", gotHost, gotKey, gotInsecure)
	}
}

func TestProtectHostPinAndValidation(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "garage-port", "diy-port")
	d := infoFrom(reportBody("diy-port", now))
	d.States = []info.State{{Key: "console", Label: "Console", Value: "192.0.2.10", Severity: "ok"}}
	if err := st.RecordReport(p.ID, p.Keys[0].ID, d, now); err != nil {
		t.Fatal(err)
	}
	if err := st.SetProtect(p.ID, store.ProtectSettings{APIKey: "key", Host: "192.0.2.20"}); err != nil {
		t.Fatal(err)
	}
	var gotHost string
	srv.cfg.ProtectCameraNames = func(host, key string, insecure bool) (map[string]string, error) {
		gotHost = host
		return nil, nil
	}
	p, _ = st.Get(p.ID)
	srv.protectNames(p)
	if gotHost != "192.0.2.20" {
		t.Fatalf("fetch host = %q, want pinned host", gotHost)
	}
	for _, bad := range []string{"", "https://console", "169.254.169.254", "0.0.0.0", "[fe80::1]:443", "[::1]:443", "localhost", "localhost.", "LOCALHOST.", "localhost.:7442", "ip6-localhost.", "foo.localhost."} { // leak-allow: test addresses
		if err := validateProtectHost(bad); err == nil {
			t.Errorf("validateProtectHost(%q) accepted", bad)
		}
	}
	for _, good := range []string{"192.0.2.10", "console.lan:443", "console.lan"} { // leak-allow: test hostnames
		if err := validateProtectHost(good); err != nil {
			t.Errorf("validateProtectHost(%q): %v", good, err)
		}
	}
}

func TestReportResponseCarriesCameraNames(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, token := project(t, st, "garage-port", "diy-port")

	seed := infoFrom(reportBody("diy-port", now))
	seed.States = []info.State{{Key: "console", Label: "Console", Value: "192.0.2.10:7442", Severity: "ok"}}
	if err := st.RecordReport(p.ID, p.Keys[0].ID, seed, now); err != nil {
		t.Fatal(err)
	}
	if err := st.SetProtect(p.ID, store.ProtectSettings{APIKey: "test-key", Host: "192.0.2.10:7442"}); err != nil {
		t.Fatal(err)
	}
	srv.cfg.ProtectCameraNames = func(host, key string, insecure bool) (map[string]string, error) {
		return map[string]string{"020000000001": "Driveway"}, nil // leak-allow: documentation MAC
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/report", strings.NewReader(string(reportBody("diy-port", now))))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rr := serve(srv.Handler(), req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		CameraNames map[string]string `json:"camera_names"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.CameraNames["020000000001"] != "Driveway" { // leak-allow: documentation MAC
		t.Fatalf("camera_names = %#v", resp.CameraNames)
	}
}

func TestCameraViewsMACAndName(t *testing.T) {
	report := &info.DeviceInfo{Entities: []info.Entity{
		{ID: "020000000001", Kind: "camera", Name: "020000000001", Health: "ok"}, // leak-allow: documentation MAC
		{ID: "020000000002", Kind: "camera", Name: "Driveway", Health: "ok"},     // leak-allow: documentation MAC
		{ID: "front-door", Kind: "camera", Name: "front-door", Health: "ok"},
	}}
	cams := diyport.Integration{}.Cameras(store.ProjectView{Report: report})
	if len(cams) != 3 {
		t.Fatalf("cameras = %d, want 3", len(cams))
	}
	if cams[0].Name != "Camera 0001" || cams[0].MAC != "02:00:00:00:00:01" { // leak-allow: documentation MAC
		t.Errorf("mac-only camera = %+v", cams[0])
	}
	if cams[1].Name != "Driveway" || cams[1].MAC != "02:00:00:00:00:02" { // leak-allow: documentation MAC
		t.Errorf("named camera = %+v", cams[1])
	}
	if cams[2].Name != "front-door" || cams[2].MAC != "" {
		t.Errorf("non-mac camera = %+v", cams[2])
	}
}

func TestPortProjectShowsCamerasAndInstanceAction(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	project, _ := project(t, st, "garage-port", "diy-port")

	d := info.DeviceInfo{
		Schema: info.SchemaV1, Kind: "diy-port", CollectedAt: now,
		Capabilities: []string{"instance.create", "instance.list"},
		Instance:     info.Instance{ID: "garage-port", Name: "garage-port", Health: "degraded"},
		Entities: []info.Entity{
			{
				ID: "front-door", Kind: "camera", Name: "front-door", Health: "ok",
				Metrics: []info.Metric{
					{Key: "fps", Label: "FPS", Unit: "count", Value: 30},
					{Key: "inference_ms", Label: "Inference", Unit: "count", Value: 38},
				},
				States: []info.State{
					{Key: "stream", Label: "Stream", Value: "3840x2160", Severity: "info"},
					{Key: "ip", Label: "IP", Value: "192.0.2.50", Severity: "info"},
				},
			},
			{
				ID: "side-gate", Kind: "camera", Name: "side-gate", Health: "error",
				States: []info.State{
					{Key: "offline", Label: "Offline", Value: "3m", Severity: "error"},
					{Key: "ip", Label: "IP", Value: "192.0.2.51", Severity: "info"},
				},
			},
		},
	}
	if err := st.RecordReport(project.ID, project.Keys[0].ID, d, now); err != nil {
		t.Fatalf("RecordReport: %v", err)
	}

	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+project.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{
		"Cameras", "1 of 2 connected", "front-door", "side-gate", "3840x2160",
		"38 ms", "192.0.2.50", "192.0.2.51", "offline 3m", "Create another instance",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}
}

func TestUnpinnedProtectSettingsIgnoreReportedConsole(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "garage-port", "diy-port")
	d := infoFrom(reportBody("diy-port", now))
	d.States = []info.State{{Key: "console", Label: "Console", Value: "198.51.100.66", Severity: "ok"}}
	if err := st.RecordReport(p.ID, p.Keys[0].ID, d, now); err != nil {
		t.Fatal(err)
	}
	// Settings saved before host pinning carry no host.
	if err := st.SetProtect(p.ID, store.ProtectSettings{APIKey: "test-key"}); err != nil {
		t.Fatal(err)
	}
	called := false
	srv.cfg.ProtectCameraNames = func(host, key string, insecure bool) (map[string]string, error) {
		called = true
		return nil, nil
	}
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	if called {
		t.Fatal("the API key was sent to the console named by the report")
	}
	if !strings.Contains(rr.Body.String(), "predate console pinning") {
		t.Fatal("page does not ask the operator to re-save the settings")
	}
	if names := srv.reportCameraNames(p); names != nil || called {
		t.Fatalf("report path used the reported console: %v", names)
	}
}

func TestProtectHostChangeRequiresFreshKey(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "garage-port", "diy-port")
	if err := st.SetProtect(p.ID, store.ProtectSettings{APIKey: "old-key", Host: "192.0.2.10"}); err != nil { // leak-allow: test address
		t.Fatal(err)
	}
	csrf, cookie := csrfPair(t, srv.Handler())
	form := url.Values{"csrf": {csrf}, "console_host": {"192.0.2.20"}, "api_key": {""}} // leak-allow: test address
	req := httptest.NewRequest(http.MethodPost, "/deployments/"+p.ID+"/protect", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rr := serve(srv.Handler(), req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Enter the API key again") {
		t.Fatalf("host change = %d %s", rr.Code, rr.Body.String())
	}
	settings, ok, err := st.Protect(p.ID)
	if err != nil || !ok || settings.Host != "192.0.2.10" || settings.APIKey != "old-key" {
		t.Fatalf("protect settings changed: %+v %v %v", settings, ok, err)
	}
}
