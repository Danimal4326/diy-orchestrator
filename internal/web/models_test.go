package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hutchx86/diy-orchestrator/internal/store"
)

func modelSnapshot(fields ...map[string]any) map[string]any {
	settingRows := make([]any, 0, len(fields))
	for _, field := range fields {
		settingRows = append(settingRows, field)
	}
	return map[string]any{
		"modules": []any{map[string]any{
			"id": "models", "name": "Models", "on": true, "ready": true,
			"enable": map[string]any{"control": "none"}, "settings": settingRows,
		}},
		"system": []any{},
		"target": map[string]any{"kind": "systemd", "env_file": "/tmp/test.env", "env_writable": true},
	}
}

func modelField(key, label, kind, value string, choices ...string) map[string]any {
	return map[string]any{
		"key": key, "label": label, "kind": kind, "value": value, "choices": choices,
	}
}

func TestModelsPageShowsChoicesAndRoutesByDaemon(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	inf, _ := project(t, st, "inference-1", "diy-inference")
	key, _ := project(t, st, "key-1", "diy-key")
	port, _ := project(t, st, "port-1", "diy-port")
	for _, p := range []store.ProjectView{inf, key, port} {
		recordCaps(t, st, p, projectKind(p), now, "settings.get", "settings.set", "settings.restart")
	}
	installSettingsSnapshot(t, srv, inf.ID, "diy-inference", modelSnapshot(
		modelField("DIY_INFERENCE_MODEL", "Object detector", "select", "/models/a.rknn",
			"/models/a.rknn", "/models/b.rknn"),
		modelField("DIY_INFERENCE_FACE_MODELS", "Face models", "select", "/models/face",
			"/models/face"),
	))
	installSettingsSnapshot(t, srv, key.ID, "diy-key", modelSnapshot(
		modelField("DIYKEY_RAM_MODEL", "Detector", "select", "/key/a.onnx",
			"/key/a.onnx", "/key/b.onnx"),
		modelField("DIYKEY_FACE_ENHANCE_MODEL", "Model", "text", "/key/gfpgan.onnx"),
	))
	installSettingsSnapshot(t, srv, port.ID, "diy-port", modelSnapshot(
		modelField("AIPORT_MODEL_PATH", "Model path", "select", "/port/a.onnx",
			"/port/a.onnx"),
	))

	h := srv.Handler()
	rr := serve(h, httptest.NewRequest(http.MethodGet, "/models", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("models status = %d, body = %s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{
		"inference-1", "key-1", "port-1",
		"/models/a.rknn", "/models/b.rknn", "/key/b.onnx", "/port/a.onnx",
		"Shared inference", "Shared models", "Local fallback for shared inference",
		"Key-only models", "Face Enhance (GFPGAN)", "Setting file", "Apply and restart",
		"Port-local face and LPR model paths are fixed by the port package",
		"are not configurable here",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("models page missing %q", want)
		}
	}
	if !strings.Contains(body, `href="/models"`) {
		t.Error("sidebar has no Models link")
	}
}

func TestModelsPageApplyQueuesSettingsSetWithRestart(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	key, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, key, "diy-key", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, key.ID, "diy-key", modelSnapshot(
		modelField("DIYKEY_RAM_MODEL", "Object detector", "select", "/key/a.onnx",
			"/key/a.onnx", "/key/b.onnx"),
	))
	body, cookie := csrfPair(t, srv.Handler())
	form := url.Values{
		"csrf": {body}, "op": {"apply"}, "project_id": {key.ID},
		"model_DIYKEY_RAM_MODEL": {"/key/b.onnx"},
	}
	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rr := serve(srv.Handler(), req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("apply status = %d, body = %s", rr.Code, rr.Body.String())
	}
	params := deliveredAction(t, srv, key.ID, "settings.set")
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
	if values["DIYKEY_RAM_MODEL"] != "/key/b.onnx" || len(values) != 1 {
		t.Fatalf("values = %#v", values)
	}
}

func TestModelFieldsKeepUnlistedCurrentValue(t *testing.T) {
	snap := &settingsSnapshot{Modules: []settingsModule{{
		ID: "models",
		Settings: []settingsField{{
			Key: "DIYKEY_RAM_MODEL", Label: "Detector", Kind: "select",
			Value: "/custom/current.onnx", Choices: []string{"/models/a.onnx"},
		}},
	}}}
	fields := modelFieldsFor("diy-key", snap)
	if len(fields) != 1 || len(fields[0].Options) != 2 {
		t.Fatalf("fields = %+v", fields)
	}
	if fields[0].Options[0].Value != "/custom/current.onnx" ||
		!fields[0].Options[0].Selected ||
		!strings.HasPrefix(fields[0].Options[0].Label, "Current:") {
		t.Fatalf("current option = %+v", fields[0].Options[0])
	}
}

func TestSettingsFieldKeepsUnlistedSelectValue(t *testing.T) {
	v := settingsFieldViewOf(settingsField{
		Key: "AIPORT_FACE_MODE", Kind: "select", Value: "unlisted",
		Choices: []string{"local", "remote"},
	})
	if v.Choices[0] != "unlisted" || v.Value != "unlisted" {
		t.Fatalf("select choices = %+v", v.Choices)
	}
	e := settingsEnableView(settingsEnable{
		Key: "DIYKEY_RAM_MODEL", Kind: "path", Value: "/custom/model.onnx",
		Choices: []string{"/models/a.onnx"},
	})
	if e == nil || e.Choices[0] != "/custom/model.onnx" || e.Value != "/custom/model.onnx" {
		t.Fatalf("enable = %+v", e)
	}
}

func TestModelFieldsUseEnableChoices(t *testing.T) {
	snap := &settingsSnapshot{Modules: []settingsModule{{
		ID: "tags",
		Enable: settingsEnable{
			Control: "switch", Key: "DIYKEY_RAM_MODEL", Kind: "path", Label: "Detector",
			Value: "/models/a.onnx", Choices: []string{"/models/a.onnx", "/models/b.onnx"},
		},
	}}}
	fields := modelFieldsFor("diy-key", snap)
	if len(fields) != 1 || fields[0].Key != "DIYKEY_RAM_MODEL" || fields[0].Kind != "select" ||
		fields[0].Label != "Object detector" || fields[0].Group != "fallback" ||
		len(fields[0].Options) != 2 {
		t.Fatalf("model fields = %+v", fields)
	}
	v := settingsEnableView(snap.Modules[0].Enable)
	if v == nil || v.Kind != "select" || len(v.Choices) != 2 || v.Label != "Detector" {
		t.Fatalf("enable view = %+v", v)
	}
}

func TestModelsRefreshRedirectsAndQueuesRead(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	key, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, key, "diy-key", now, "settings.get", "settings.set", "settings.restart")
	csrf, cookie := csrfPair(t, srv.Handler())
	form := url.Values{"csrf": {csrf}, "op": {"refresh"}}
	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rr := serve(srv.Handler(), req)
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/models?queued=settings.get" {
		t.Fatalf("refresh status=%d location=%q", rr.Code, rr.Header().Get("Location"))
	}
	cmd, ok := srv.cfg.Control.Next(key.ID)
	if !ok || cmd.Action != "settings.get" {
		t.Fatalf("queued command = %+v", cmd)
	}
}

func TestModelsPageReadsAfterSuccessfulRestart(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	key, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, key, "diy-key", now, "settings.get", "settings.set", "settings.restart")
	if _, err := srv.cfg.Control.Submit(key.ID, "diy-key", "settings.restart", nil, false, "test"); err != nil {
		t.Fatal(err)
	}
	cmd, ok := srv.cfg.Control.Next(key.ID)
	if !ok {
		t.Fatal("restart not delivered")
	}
	if _, err := srv.cfg.Control.Result(key.ID, cmd.ID, "succeeded", map[string]any{"restart_requested": true}, ""); err != nil {
		t.Fatal(err)
	}
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/models", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Waiting for key-1") {
		t.Fatalf("models after restart status=%d body=%s", rr.Code, rr.Body.String())
	}
	next, ok := srv.cfg.Control.Next(key.ID)
	if !ok || next.Action != "settings.get" {
		t.Fatalf("next = %+v, want settings.get", next)
	}
}

func TestModelsRefreshWithoutSettingsCapabilityReportsError(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	key, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, key, "diy-key", now, "host.reboot")
	csrf, cookie := csrfPair(t, srv.Handler())
	form := url.Values{"csrf": {csrf}, "op": {"refresh"}}
	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rr := serve(srv.Handler(), req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "No editable deployment supports") {
		t.Fatalf("refresh status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestModelsPageReadsMissingSnapshot(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	key, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, key, "diy-key", now, "settings.get", "settings.set", "settings.restart")
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/models", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("models status = %d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "Waiting for key-1") {
		t.Fatalf("page did not show waiting state: %s", rr.Body.String())
	}
	cmd, ok := srv.cfg.Control.Next(key.ID)
	if !ok || cmd.Action != "settings.get" {
		t.Fatalf("queued command = %+v, want settings.get", cmd)
	}
}

func TestModelsWaitingAutoRefreshIsCSPCompatible(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	key, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, key, "diy-key", now, "settings.get", "settings.set", "settings.restart")
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/models", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("models status = %d", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, `data-auto-refresh="2000"`) {
		t.Fatalf("waiting page missing external refresh marker: %s", body)
	}
	if strings.Contains(body, "<script>setTimeout") || strings.Contains(body, "location.reload();") {
		t.Fatal("waiting page still contains an inline reload script")
	}
	csp := rr.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe-inline") {
		t.Fatalf("Content-Security-Policy = %q", csp)
	}
	app := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/static/app.js", nil))
	if app.Code != http.StatusOK {
		t.Fatalf("app.js status = %d", app.Code)
	}
	for _, want := range []string{"[data-auto-refresh]", "setTimeout", "window.location.reload", "initAutoRefresh"} {
		if !strings.Contains(app.Body.String(), want) {
			t.Errorf("app.js missing %q", want)
		}
	}
}
