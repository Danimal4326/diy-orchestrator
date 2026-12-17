package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hutchx86/diy-orchestrator/integrations/builtin"
	"github.com/hutchx86/diy-orchestrator/internal/control"
	"github.com/hutchx86/diy-orchestrator/internal/info"
)

func controlAction(kind, name string) (control.Action, bool) {
	return builtin.MustNew().FindAction(kind, name)
}

func testSettingsSnapshot() map[string]any {
	return map[string]any{
		"modules": []any{
			map[string]any{
				"id": "faces", "name": "Faces", "what": "Face matching",
				"on": true, "ready": true,
				"enable": map[string]any{
					"control": "select", "key": "AIPORT_FACE", "kind": "backend",
					"choices": []string{"auto", "1", "0"}, "default": "auto", "value": "auto",
				},
				"settings": []any{
					map[string]any{
						"key": "AIPORT_FACE_THRESH", "label": "Detector floor",
						"kind": "float", "default": 0.8, "value": "0.8",
						"min": 0.0, "max": 1.0,
					},
					map[string]any{
						"key": "AIPORT_FACE_DB_MARGIN", "label": "Face DB margin",
						"kind": "float", "value": "0.05", "advanced": true,
					},
					map[string]any{
						"key": "AIPORT_FACE_SECRET", "label": "Secret",
						"kind": "secret", "secret": true, "value": "",
					},
				},
			},
			map[string]any{
				"id": "motion", "name": "Motion gate", "what": "Static scene gate",
				"on": false, "ready": true,
				"enable": map[string]any{
					"control": "flag", "key": "AIPORT_MOTION_GATE", "kind": "flag", "value": "0",
				},
				"settings": []any{
					map[string]any{
						"key": "AIPORT_MOTION_GATE_THRESH", "label": "Change floor",
						"kind": "float", "value": "0.02",
					},
				},
			},
		},
		"system": []any{
			map[string]any{
				"key": "AIPORT_DEBUG", "label": "Debug logging",
				"kind": "bool", "default": false, "value": "1",
			},
		},
		"target": map[string]any{
			"kind": "systemd", "instance": "main",
			"env_file":     "/etc/diy-port/instances/main/diyport.env",
			"env_writable": true, "restart": "systemctl restart aiport-instance-main.service",
		},
	}
}

func installSettingsSnapshot(t *testing.T, srv *Server, projectID, kind string, snapshot map[string]any) {
	t.Helper()
	if _, err := srv.cfg.Control.Submit(projectID, kind, "settings.get", nil, false, "test"); err != nil {
		t.Fatalf("Submit settings.get: %v", err)
	}
	cmd, ok := srv.cfg.Control.Next(projectID)
	if !ok {
		t.Fatal("settings.get was not delivered")
	}
	if _, err := srv.cfg.Control.Result(projectID, cmd.ID, "succeeded", map[string]any{"settings": snapshot}, ""); err != nil {
		t.Fatalf("Result settings.get: %v", err)
	}
}

func settingsForm(t *testing.T, h http.Handler, projectID string, fields url.Values) *httptest.ResponseRecorder {
	t.Helper()
	csrf, cookie := csrfPair(t, h)
	fields.Set("csrf", csrf)
	req := httptest.NewRequest(http.MethodPost, "/device-settings/"+projectID, strings.NewReader(fields.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	return serve(h, req)
}

func findQueuedAction(t *testing.T, srv *Server, projectID, action string) map[string]any {
	t.Helper()
	for _, c := range srv.cfg.Control.List(projectID, 20) {
		if c.Action == action {
			return c.Params
		}
	}
	return nil
}

func deliveredAction(t *testing.T, srv *Server, projectID, action string) map[string]any {
	t.Helper()
	cmd, ok := srv.cfg.Control.Next(projectID)
	if !ok || cmd.Action != action {
		t.Fatalf("next command = %+v, want %s", cmd, action)
	}
	return cmd.Params
}

func TestDeviceSettingsCatalog(t *testing.T) {
	for _, kind := range []string{"diy-port", "diy-key"} {
		get, ok := controlAction(kind, "settings.get")
		if !ok || len(get.Fields) != 0 {
			t.Errorf("%s settings.get = %+v, want no fields", kind, get)
		}
		set, ok := controlAction(kind, "settings.set")
		if !ok {
			t.Errorf("%s has no settings.set", kind)
			continue
		}
		names := map[string]string{}
		for _, f := range set.Fields {
			names[f.Name] = f.Type
		}
		if names["values"] != "secret" || names["restart"] != "bool" {
			t.Errorf("%s settings.set fields = %+v", kind, set.Fields)
		}
		if _, ok := controlAction(kind, "settings.restart"); !ok {
			t.Errorf("%s has no settings.restart", kind)
		}
	}
}

func TestDeploymentShowsDeviceSettingsLink(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "port-1", "diy-port")
	recordCaps(t, st, p, "diy-port", now, "settings.get", "settings.set", "settings.restart")
	h := srv.Handler()

	rr := serve(h, httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("deployment status = %d", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, "Open device settings") {
		t.Fatal("deployment page has no device settings link")
	}
	if strings.Contains(body, `value="settings.get"`) || strings.Contains(body, `value="settings.set"`) {
		t.Fatal("settings actions should not be rendered in the generic action panel")
	}
}

func TestDeviceSettingsPageRendersSnapshot(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "port-1", "diy-port")
	recordCaps(t, st, p, "diy-port", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, p.ID, "diy-port", testSettingsSnapshot())

	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/device-settings/"+p.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("settings status = %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{
		"AIPORT_FACE_THRESH", "Detector floor", `value="0.8"`,
		"/etc/diy-port/instances/main/diyport.env", "Save settings", "Advanced",
		"AIPORT_FACE_SECRET", `type="password"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("settings page missing %q", want)
		}
	}
}

func TestDeviceSettingsApplyQueuesChangedOnly(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "port-1", "diy-port")
	recordCaps(t, st, p, "diy-port", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, p.ID, "diy-port", testSettingsSnapshot())
	h := srv.Handler()

	form := url.Values{
		"op":                            {"apply"},
		"set_AIPORT_FACE":               {"auto"},
		"set_AIPORT_FACE_THRESH":        {"0.9"},
		"set_AIPORT_FACE_DB_MARGIN":     {"0.05"},
		"set_AIPORT_FACE_SECRET":        {""},
		"set_AIPORT_MOTION_GATE_THRESH": {"0.02"},
		"set_AIPORT_DEBUG":              {"1"},
		"restart":                       {"1"},
	}
	rr := settingsForm(t, h, p.ID, form)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("apply status = %d, body = %s", rr.Code, rr.Body.String())
	}
	params := deliveredAction(t, srv, p.ID, "settings.set")
	if params == nil {
		t.Fatal("settings.set not queued")
	}
	if params["restart"] != true {
		t.Errorf("restart = %#v, want true", params["restart"])
	}
	raw, _ := params["values"].(string)
	var values map[string]string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		t.Fatalf("values JSON: %v (%q)", err, raw)
	}
	if len(values) != 1 || values["AIPORT_FACE_THRESH"] != "0.9" {
		t.Fatalf("values = %#v, want only AIPORT_FACE_THRESH", values)
	}
}

func TestDeviceSettingsApplyBooleanOff(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "port-1", "diy-port")
	recordCaps(t, st, p, "diy-port", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, p.ID, "diy-port", testSettingsSnapshot())

	// Debug logging is on in the snapshot; leaving the box unchecked turns it off.
	form := url.Values{
		"op":                            {"apply"},
		"set_AIPORT_FACE":               {"auto"},
		"set_AIPORT_FACE_THRESH":        {"0.8"},
		"set_AIPORT_FACE_DB_MARGIN":     {"0.05"},
		"set_AIPORT_MOTION_GATE_THRESH": {"0.02"},
	}
	if rr := settingsForm(t, srv.Handler(), p.ID, form); rr.Code != http.StatusSeeOther {
		t.Fatalf("apply status = %d", rr.Code)
	}
	params := deliveredAction(t, srv, p.ID, "settings.set")
	raw, _ := params["values"].(string)
	var values map[string]string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		t.Fatalf("values JSON: %v", err)
	}
	if len(values) != 1 || values["AIPORT_DEBUG"] != "0" {
		t.Fatalf("values = %#v, want AIPORT_DEBUG=0", values)
	}
}

func TestDeviceSettingsSaveAndRestartWithoutChangesQueuesRestart(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "port-1", "diy-port")
	recordCaps(t, st, p, "diy-port", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, p.ID, "diy-port", modelSnapshot())
	h := srv.Handler()
	form := url.Values{"op": {"apply"}, "restart": {"1"}}
	rr := settingsForm(t, h, p.ID, form)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("apply status = %d, body = %s", rr.Code, rr.Body.String())
	}
	params := deliveredAction(t, srv, p.ID, "settings.restart")
	if params == nil {
		t.Fatal("settings.restart not queued")
	}
}

func TestDeviceSettingsApplyNothingChanged(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "port-1", "diy-port")
	recordCaps(t, st, p, "diy-port", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, p.ID, "diy-port", testSettingsSnapshot())

	form := url.Values{
		"op":                            {"apply"},
		"set_AIPORT_FACE":               {"auto"},
		"set_AIPORT_FACE_THRESH":        {"0.8"},
		"set_AIPORT_FACE_DB_MARGIN":     {"0.05"},
		"set_AIPORT_MOTION_GATE_THRESH": {"0.02"},
		"set_AIPORT_DEBUG":              {"1"},
	}
	rr := settingsForm(t, srv.Handler(), p.ID, form)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "Nothing changed.") {
		t.Fatal("expected the nothing changed notice")
	}
	if params := findQueuedAction(t, srv, p.ID, "settings.set"); params != nil {
		t.Fatalf("settings.set was queued with %#v", params)
	}
}

func TestDeviceSettingsRefreshRequiresCapability(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "port-1", "diy-port")
	recordCaps(t, st, p, "diy-port", now, "instance.list")

	form := url.Values{"op": {"refresh"}}
	rr := settingsForm(t, srv.Handler(), p.ID, form)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "does not advertise") {
		t.Fatal("expected an unsupported action notice")
	}
}

func TestDeviceSettingsRequiresExplicitLoad(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, p, "diy-key", now, "settings.get", "settings.set", "settings.restart")

	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/device-settings/"+p.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("settings status = %d", rr.Code)
	}
	if body := rr.Body.String(); !strings.Contains(body, "No settings loaded yet") {
		t.Fatalf("settings page did not show the explicit load state:\n%s", body)
	}
	for _, c := range srv.cfg.Control.List(p.ID, 20) {
		if c.Action == "settings.get" {
			t.Fatal("settings.get was queued by a GET")
		}
	}

	rr = settingsForm(t, srv.Handler(), p.ID, url.Values{"op": {"refresh"}})
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("refresh = %d: %s", rr.Code, rr.Body.String())
	}
	next, ok := srv.cfg.Control.Next(p.ID)
	if !ok || next.Action != "settings.get" {
		t.Fatal("explicit refresh did not queue settings.get")
	}
	if _, err := srv.cfg.Control.Result(p.ID, next.ID, "succeeded",
		map[string]any{"settings": testSettingsSnapshot()}, ""); err != nil {
		t.Fatal(err)
	}

	rr = serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/device-settings/"+p.ID, nil))
	body := rr.Body.String()
	for _, want := range []string{"Faces", "AIPORT_FACE_THRESH", "Save settings"} {
		if !strings.Contains(body, want) {
			t.Errorf("loaded page missing %q", want)
		}
	}
	if strings.Contains(body, "Loading settings") || strings.Contains(body, "No settings loaded yet") {
		t.Error("loaded page still shows a loading state")
	}
	count := 0
	for _, c := range srv.cfg.Control.List(p.ID, 20) {
		if c.Action == "settings.get" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("settings.get queued %d times, want once", count)
	}
}

func TestDeploymentLinksReadOnlyDeviceSettings(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, p, "diy-key", now, "settings.get")
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("deployment status = %d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "Open device settings") {
		t.Fatal("read-only device settings page has no route from the deployment")
	}
}

func TestDeviceSettingsWaitingAutoRefreshIsExternal(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, p, "diy-key", now, "settings.get", "settings.set", "settings.restart")

	rr := settingsForm(t, srv.Handler(), p.ID, url.Values{"op": {"refresh"}})
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("refresh status = %d", rr.Code)
	}
	rr = serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/device-settings/"+p.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("waiting page status = %d", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, "Waiting for the agent to run settings.get") ||
		!strings.Contains(body, `data-auto-refresh="2000"`) {
		t.Fatalf("waiting page missing auto-refresh state: %s", body)
	}
	if strings.Contains(body, "<script>setTimeout") || strings.Contains(body, "location.reload();") {
		t.Fatal("waiting page contains an inline reload script")
	}
	if csp := rr.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("Content-Security-Policy = %q", csp)
	}
}

func TestDeviceSettingsSaveAndRestartWithoutSetCapability(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "port-1", "diy-port")
	recordCaps(t, st, p, "diy-port", now, "settings.get", "settings.restart")
	installSettingsSnapshot(t, srv, p.ID, "diy-port", modelSnapshot())
	form := url.Values{"op": {"apply"}, "restart": {"1"}}
	rr := settingsForm(t, srv.Handler(), p.ID, form)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("apply status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if deliveredAction(t, srv, p.ID, "settings.restart") == nil {
		t.Fatal("settings.restart not queued")
	}
}

func TestDeviceSettingsUnknownModelRequiresChoice(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "port-1", "diy-port")
	d := infoFrom(reportBody("diy-port", now))
	d.Capabilities = []string{"settings.get", "settings.set", "settings.restart", "instance.model"}
	d.Instance.Model = ""
	if err := st.RecordReport(p.ID, p.Keys[0].ID, d, now); err != nil {
		t.Fatal(err)
	}
	installSettingsSnapshot(t, srv, p.ID, "diy-port", testSettingsSnapshot())
	body := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/device-settings/"+p.ID, nil)).Body.String()
	for _, want := range []string{"Choose a model", "The device did not report its model", "disabled"} {
		if !strings.Contains(body, want) {
			t.Errorf("device settings missing %q", want)
		}
	}
}

func TestDeviceSettingsShowsModelSwitch(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "port-1", "diy-port")
	recordCaps(t, st, p, "diy-port", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, p.ID, "diy-port", testSettingsSnapshot())

	body := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/device-settings/"+p.ID, nil)).Body.String()
	for _, want := range []string{"Advertised model", "AI Port X", "Apply model"} {
		if !strings.Contains(body, want) {
			t.Errorf("device settings missing %q", want)
		}
	}
	if strings.Contains(body, "has not advertised model switching") {
		t.Error("model switch is shown as unavailable")
	}
}

func TestDeviceSettingsModelBlockedByCamera(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "port-1", "diy-port")
	d := infoFrom(reportBody("diy-port", now))
	d.Capabilities = []string{"settings.get", "settings.set", "settings.restart", "instance.model"}
	d.Entities = []info.Entity{{ID: "cam-1", Kind: "camera", Health: "ok"}}
	if err := st.RecordReport(p.ID, p.Keys[0].ID, d, now); err != nil {
		t.Fatal(err)
	}
	installSettingsSnapshot(t, srv, p.ID, "diy-port", testSettingsSnapshot())

	body := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/device-settings/"+p.ID, nil)).Body.String()
	if !strings.Contains(body, "Unpair all cameras to switch model") {
		t.Fatal("model switch does not explain the camera block")
	}
}

func TestDeploymentPageKeepsModelUnderDeviceSettings(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "port-1", "diy-port")
	recordCaps(t, st, p, "diy-port", now, "instance.model")
	body := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil)).Body.String()
	if strings.Contains(body, "Set advertised model") {
		t.Fatal("model switch is still on the deployment page")
	}
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID+"/actions/instance.model", nil))
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/device-settings/"+p.ID {
		t.Fatalf("model action page = %d location %q", rr.Code, rr.Header().Get("Location"))
	}
}

func TestDeviceSettingsModelCameraWarningWins(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "port-1", "diy-port")
	d := infoFrom(reportBody("diy-port", now))
	d.Capabilities = []string{"settings.get", "settings.set", "settings.restart"}
	d.Entities = []info.Entity{{ID: "cam-1", Kind: "camera", Health: "ok"}}
	if err := st.RecordReport(p.ID, p.Keys[0].ID, d, now); err != nil {
		t.Fatal(err)
	}
	installSettingsSnapshot(t, srv, p.ID, "diy-port", testSettingsSnapshot())

	body := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/device-settings/"+p.ID, nil)).Body.String()
	if !strings.Contains(body, "Unpair all cameras to switch model") {
		t.Fatal("camera warning is not shown")
	}
}

func TestDeviceSettingsSecretIsRedactedInHistory(t *testing.T) {
	now := time.Unix(0, 0)
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "port-secret", "diy-port")
	recordCaps(t, st, p, "diy-port", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, p.ID, "diy-port", testSettingsSnapshot())
	h := srv.Handler()
	form := url.Values{
		"op":                     {"apply"},
		"set_AIPORT_FACE_SECRET": {"super-secret-value"},
	}
	rr := settingsForm(t, h, p.ID, form)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("apply status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if body := get(t, srv, "/deployments/"+p.ID).Body.String(); strings.Contains(body, "super-secret-value") {
		t.Fatal("deployment page exposes the secret settings value")
	}
	params := findQueuedAction(t, srv, p.ID, "settings.set")
	if params == nil {
		t.Fatal("settings.set not queued")
	}
	if params["values"] != "[redacted]" {
		t.Fatalf("queued values = %#v, want redacted", params["values"])
	}
}
