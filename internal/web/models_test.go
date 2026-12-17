package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hutchx86/diy-orchestrator/internal/info"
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

func keyModelSnapshot() map[string]any {
	snap := modelSnapshot(
		modelField("DIYKEY_RAM_MODEL", "Detector", "select", "/key/a.onnx",
			"/key/a.onnx", "/key/b.onnx"),
		modelField("DIYKEY_FACE_MODELS", "Faces", "select", "/faces/a",
			"/faces/a"),
		modelField("DIYKEY_LPR_DETECTOR_MODEL", "Plate detector", "select", "",
			"", "cct-s"),
		modelField("DIYKEY_LPR_OCR_MODEL", "Plate OCR", "select", "",
			"", "cct-s"),
		modelField("DIYKEY_FACE_ENHANCE_MODEL", "Face Enhance (GFPGAN)", "text",
			"/key/gfpgan.onnx"),
	)
	snap["system"] = []any{
		map[string]any{"key": "DIYKEY_MODELD_MODE", "label": "Inference daemon",
			"kind": "select", "value": "local", "choices": []string{"auto", "local", "remote", "off"}},
		map[string]any{"key": "DIYKEY_MODELD_URL", "label": "Remote inference URL",
			"kind": "url", "value": ""},
		map[string]any{"key": "DIYKEY_MODELD_FALLBACK", "label": "Remote detector fallback",
			"kind": "select", "value": "", "choices": []string{"", "local"}},
		map[string]any{"key": "DIYKEY_MODELD_TOKEN", "label": "Remote inference token",
			"kind": "secret", "secret": true, "value": "", "set": false},
		map[string]any{"key": "DIYKEY_FACE_MODE", "label": "Face model mode",
			"kind": "select", "value": "local", "choices": []string{"local", "remote"}},
		map[string]any{"key": "DIYKEY_FACE_MODELD_URL", "label": "Face inference URL",
			"kind": "url", "value": ""},
		map[string]any{"key": "DIYKEY_FACE_FALLBACK", "label": "Remote face fallback",
			"kind": "select", "value": "", "choices": []string{"", "local"}},
		map[string]any{"key": "DIYKEY_FACE_MODELD_TOKEN", "label": "Face inference token",
			"kind": "secret", "secret": true, "value": "", "set": false},
		map[string]any{"key": "DIYKEY_LPR_MODE", "label": "Plate model mode",
			"kind": "select", "value": "local", "choices": []string{"local", "remote"}},
		map[string]any{"key": "DIYKEY_LPR_MODELD_URL", "label": "Plate inference URL",
			"kind": "url", "value": ""},
		map[string]any{"key": "DIYKEY_LPR_FALLBACK", "label": "Remote plate fallback",
			"kind": "select", "value": "", "choices": []string{"", "local"}},
		map[string]any{"key": "DIYKEY_LPR_MODELD_TOKEN", "label": "Plate inference token",
			"kind": "secret", "secret": true, "value": "", "set": false},
	}
	return snap
}

func recordInferenceHost(t *testing.T, st interface {
	RecordReport(string, string, info.DeviceInfo, time.Time) error
}, p store.ProjectView, now time.Time, address string, faceReady, lprReady bool) {
	t.Helper()
	d := info.DeviceInfo{
		Schema: info.SchemaV1, CollectedAt: now, Kind: "diy-inference",
		Instance: info.Instance{ID: "inference-1", Name: p.Name, Health: "ok", Address: address},
		States: []info.State{
			{Key: "face", Label: "Face models", Value: "ready", Severity: "ok"},
			{Key: "lpr", Label: "Plate models", Value: "ready", Severity: "ok"},
		},
		Capabilities: []string{"settings.get", "settings.set", "settings.restart"},
	}
	if !faceReady {
		d.States[0].Value, d.States[0].Severity = "unavailable", "warn"
	}
	if !lprReady {
		d.States[1].Value, d.States[1].Severity = "unavailable", "warn"
	}
	if err := st.RecordReport(p.ID, p.Keys[0].ID, d, now); err != nil {
		t.Fatalf("RecordReport: %v", err)
	}
}

func TestDeploymentModelEditorUsesSourceFirstRegisteredHosts(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	inf, _ := project(t, st, "inference-1", "diy-inference")
	key, _ := project(t, st, "key-1", "diy-key")
	recordInferenceHost(t, st, inf, now, "http://192.0.2.50:8092", true, true)
	recordCaps(t, st, key, "diy-key", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, key.ID, "diy-key", keyModelSnapshot())

	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+key.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("deployment status = %d: %s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{
		"Models", "Shared inference", "Local", "inference-1", "http://192.0.2.50:8092",
		"Wait for shared inference", "Use local fallback", "Face Enhance (GFPGAN)",
		"Apply and restart", "Choose a registered diy-inference host",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("deployment model editor missing %q", want)
		}
	}
	if strings.Index(body, "Shared inference") > strings.Index(body, `value="local"`) {
		t.Error("model source options are not source-first")
	}
	if strings.Contains(body, `href="/models"`) {
		t.Error("old global Models nav link is still rendered")
	}
	rr = serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/models", nil))
	if rr.Code != http.StatusMovedPermanently && rr.Code != http.StatusFound && rr.Code != http.StatusSeeOther {
		t.Fatalf("/models status = %d, want redirect", rr.Code)
	}
	if loc := rr.Header().Get("Location"); !strings.HasPrefix(loc, "/deployments") {
		t.Fatalf("/models redirect = %q", loc)
	}
}

func TestDeploymentModelEditorHidesHostsWithoutFeatureSupport(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	inf, _ := project(t, st, "inference-1", "diy-inference")
	key, _ := project(t, st, "key-1", "diy-key")
	recordInferenceHost(t, st, inf, now, "http://192.0.2.50:8092", false, false)
	recordCaps(t, st, key, "diy-key", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, key.ID, "diy-key", keyModelSnapshot())
	body := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+key.ID, nil)).Body.String()
	// The detector may use the host; Faces and LPR must not offer it.
	if strings.Count(body, `value="http://192.0.2.50:8092"`) != 1 {
		t.Fatalf("host offered to unsupported face/LPR features: %d", strings.Count(body, `value="http://192.0.2.50:8092"`))
	}
}

func TestDeploymentModelApplyMapsSharedSourceAtomically(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	inf, _ := project(t, st, "inference-1", "diy-inference")
	key, _ := project(t, st, "key-1", "diy-key")
	recordInferenceHost(t, st, inf, now, "http://192.0.2.50:8092", true, true)
	recordCaps(t, st, key, "diy-key", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, key.ID, "diy-key", keyModelSnapshot())

	body, cookie := csrfPair(t, srv.Handler())
	form := url.Values{
		"csrf": {body}, "op": {"apply"},
		"source_detector": {"shared"}, "host_detector": {"http://192.0.2.50:8092"},
		"fallback_detector": {"local"}, "token_detector": {"shared-token"},
	}
	req := httptest.NewRequest(http.MethodPost, "/deployments/"+key.ID+"/models",
		strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rr := serve(srv.Handler(), req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("model apply status = %d: %s", rr.Code, rr.Body.String())
	}
	if loc := rr.Header().Get("Location"); loc != "/deployments/"+key.ID+"?queued=settings.set" {
		t.Fatalf("model apply redirect = %q", loc)
	}
	params := deliveredAction(t, srv, key.ID, "settings.set")
	if params["restart"] != true {
		t.Fatalf("restart = %#v, want true", params["restart"])
	}
	var values map[string]string
	if err := json.Unmarshal([]byte(params["values"].(string)), &values); err != nil {
		t.Fatalf("values JSON: %v", err)
	}
	if values["DIYKEY_MODELD_MODE"] != "remote" ||
		values["DIYKEY_MODELD_URL"] != "http://192.0.2.50:8092" ||
		values["DIYKEY_MODELD_FALLBACK"] != "local" ||
		values["DIYKEY_MODELD_TOKEN"] != "shared-token" {
		t.Fatalf("shared detector values = %#v", values)
	}
}

func TestDeploymentModelApplyRejectsUnregisteredHost(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	key, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, key, "diy-key", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, key.ID, "diy-key", keyModelSnapshot())
	body, cookie := csrfPair(t, srv.Handler())
	form := url.Values{
		"csrf": {body}, "op": {"apply"},
		"source_detector": {"shared"}, "host_detector": {"http://192.0.2.99:8092"},
	}
	req := httptest.NewRequest(http.MethodPost, "/deployments/"+key.ID+"/models",
		strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rr := serve(srv.Handler(), req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "registered diy-inference host") {
		t.Fatalf("unregistered host response = %d: %s", rr.Code, rr.Body.String())
	}
	for _, c := range srv.cfg.Control.List(key.ID, 10) {
		if c.Action == "settings.set" {
			t.Fatal("unregistered host queued settings.set")
		}
	}
}

func TestInferenceModelApplyUsesDeploymentEditor(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	inf, _ := project(t, st, "inference-1", "diy-inference")
	recordInferenceHost(t, st, inf, now, "http://192.0.2.50:8092", true, true)
	installSettingsSnapshot(t, srv, inf.ID, "diy-inference", modelSnapshot(
		modelField("DIY_INFERENCE_MODEL", "Object detector", "select", "/models/a.rknn",
			"/models/a.rknn", "/models/b.rknn"),
		modelField("DIY_INFERENCE_FACE_MODELS", "Face models", "select", "/models/face",
			"/models/face"),
	))
	body := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+inf.ID, nil)).Body.String()
	if !strings.Contains(body, "Host models") || !strings.Contains(body, "/models/b.rknn") {
		t.Fatalf("inference deployment missing host model editor: %s", body)
	}
	csrf, cookie := csrfPair(t, srv.Handler())
	form := url.Values{
		"csrf": {csrf}, "op": {"apply"},
		"model_DIY_INFERENCE_MODEL": {"/models/b.rknn"},
	}
	req := httptest.NewRequest(http.MethodPost, "/deployments/"+inf.ID+"/models",
		strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rr := serve(srv.Handler(), req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("inference model apply = %d: %s", rr.Code, rr.Body.String())
	}
	params := deliveredAction(t, srv, inf.ID, "settings.set")
	if params["restart"] != true {
		t.Fatalf("restart = %#v, want true", params["restart"])
	}
	var values map[string]string
	if err := json.Unmarshal([]byte(params["values"].(string)), &values); err != nil {
		t.Fatalf("values JSON: %v", err)
	}
	if len(values) != 1 || values["DIY_INFERENCE_MODEL"] != "/models/b.rknn" {
		t.Fatalf("values = %#v", values)
	}
}

func portModelSnapshot() map[string]any {
	snap := modelSnapshot(
		modelField("AIPORT_MODEL_PATH", "Model path", "select", "/port/a.onnx", "/port/a.onnx"),
		modelField("AIPORT_MODELD_URL", "Remote inference URL", "text", ""),
		modelField("AIPORT_MODELD_FALLBACK", "Remote detector fallback", "select", "", "", "local"),
		modelField("AIPORT_FACE_MODE", "Face model mode", "select", "local", "local", "remote"),
		modelField("AIPORT_FACE_MODELD_URL", "Face inference URL", "text", ""),
		modelField("AIPORT_FACE_FALLBACK", "Remote face fallback", "select", "", "", "local"),
		modelField("AIPORT_LPR_MODE", "Plate model mode", "select", "local", "local", "remote"),
		modelField("AIPORT_LPR_MODELD_URL", "Plate inference URL", "text", ""),
		modelField("AIPORT_LPR_FALLBACK", "Remote plate fallback", "select", "", "", "local"),
	)
	snap["modules"] = []any{
		map[string]any{
			"id": "detector", "name": "Object detection", "on": true, "ready": true,
			"enable": map[string]any{"control": "select", "key": "AIPORT_DETECTOR",
				"kind": "backend", "value": "remote",
				"choices": []string{"auto", "shared", "remote", "rknn", "edgetpu", "openvino", "cpu", "none"}},
			"settings": []any{
				map[string]any{"key": "AIPORT_MODEL_PATH", "label": "Model path", "kind": "select",
					"value": "/port/a.onnx", "choices": []string{"/port/a.onnx"}},
				map[string]any{"key": "AIPORT_MODELD_URL", "label": "Remote inference URL",
					"kind": "text", "value": ""},
				map[string]any{"key": "AIPORT_MODELD_FALLBACK", "label": "Remote detector fallback",
					"kind": "select", "value": "", "choices": []string{"", "local"}},
			},
		},
		map[string]any{
			"id": "faces", "name": "Faces", "on": true, "ready": true,
			"enable": map[string]any{"control": "select", "key": "AIPORT_FACE", "kind": "backend",
				"value": "auto", "choices": []string{"auto", "1", "0"}},
			"settings": []any{
				map[string]any{"key": "AIPORT_FACE_MODE", "label": "Face model mode", "kind": "select",
					"value": "local", "choices": []string{"local", "remote"}},
				map[string]any{"key": "AIPORT_FACE_MODELD_URL", "label": "Face inference URL",
					"kind": "text", "value": ""},
				map[string]any{"key": "AIPORT_FACE_FALLBACK", "label": "Remote face fallback",
					"kind": "select", "value": "", "choices": []string{"", "local"}},
			},
		},
		map[string]any{
			"id": "lpr", "name": "Licence plates", "on": true, "ready": true,
			"enable": map[string]any{"control": "select", "key": "AIPORT_LPR", "kind": "backend",
				"value": "auto", "choices": []string{"auto", "1", "0"}},
			"settings": []any{
				map[string]any{"key": "AIPORT_LPR_MODE", "label": "Plate model mode", "kind": "select",
					"value": "local", "choices": []string{"local", "remote"}},
				map[string]any{"key": "AIPORT_LPR_MODELD_URL", "label": "Plate inference URL",
					"kind": "text", "value": ""},
				map[string]any{"key": "AIPORT_LPR_FALLBACK", "label": "Remote plate fallback",
					"kind": "select", "value": "", "choices": []string{"", "local"}},
			},
		},
	}
	return snap
}

func TestPortDeploymentModelEditorMapsFixedLocalModels(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	inf, _ := project(t, st, "inference-1", "diy-inference")
	port, _ := project(t, st, "port-1", "diy-port")
	recordInferenceHost(t, st, inf, now, "http://192.0.2.50:8092", true, true)
	recordCaps(t, st, port, "diy-port", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, port.ID, "diy-port", portModelSnapshot())

	body := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+port.ID, nil)).Body.String()
	for _, want := range []string{"YuNet", "fixed package model",
		"fast-alpr", "fixed package models", "Shared inference", "Local"} {
		if !strings.Contains(body, want) {
			t.Fatalf("port model editor missing %q in %s", want, body)
		}
	}
	csrf, cookie := csrfPair(t, srv.Handler())
	form := url.Values{
		"csrf": {csrf}, "op": {"apply"},
		"source_faces": {"shared"}, "host_faces": {"http://192.0.2.50:8092"},
		"fallback_faces": {"local"},
	}
	req := httptest.NewRequest(http.MethodPost, "/deployments/"+port.ID+"/models",
		strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rr := serve(srv.Handler(), req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("port model apply = %d: %s", rr.Code, rr.Body.String())
	}
	params := deliveredAction(t, srv, port.ID, "settings.set")
	var values map[string]string
	if err := json.Unmarshal([]byte(params["values"].(string)), &values); err != nil {
		t.Fatalf("values JSON: %v", err)
	}
	if values["AIPORT_FACE_MODE"] != "remote" ||
		values["AIPORT_FACE_MODELD_URL"] != "http://192.0.2.50:8092" ||
		values["AIPORT_FACE_FALLBACK"] != "local" {
		t.Fatalf("port face values = %#v", values)
	}
	if _, ok := values["AIPORT_MODEL_PATH"]; ok {
		t.Fatalf("unchanged detector model was submitted: %#v", values)
	}
}

func TestKeyDeviceSettingsIncludesModelsEditor(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	inf, _ := project(t, st, "inference-1", "diy-inference")
	key, _ := project(t, st, "key-1", "diy-key")
	recordInferenceHost(t, st, inf, now, "http://192.0.2.50:8092", true, true)
	recordCaps(t, st, key, "diy-key", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, key.ID, "diy-key", keyModelSnapshot())
	body, cookie := csrfPair(t, srv.Handler())
	_ = body
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/device-settings/"+key.ID, nil))
	_ = cookie
	if rr.Code != http.StatusOK {
		t.Fatalf("device settings = %d", rr.Code)
	}
	for _, want := range []string{"Models", "Shared inference", "inference-1",
		"http://192.0.2.50:8092", "Key-only models"} {
		if !strings.Contains(rr.Body.String(), want) {
			t.Errorf("key device settings missing %q", want)
		}
	}
}

func TestDeploymentModelEditorKeepsUnlistedCurrentValue(t *testing.T) {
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

func TestModelFieldsKeepTextFieldsEditable(t *testing.T) {
	snap := &settingsSnapshot{Modules: []settingsModule{{
		ID: "models",
		Settings: []settingsField{
			{Key: "DIYKEY_VLM_MODEL", Label: "Model", Kind: "text", Value: "qwen"},
			{Key: "AIPORT_MODEL_PATH", Label: "Model path", Kind: "path", Value: "/port/a.onnx"},
		},
	}}}
	key := modelFieldsFor("diy-key", snap)
	if len(key) != 1 || key[0].Kind != "text" || key[0].Value != "qwen" || len(key[0].Options) != 0 {
		t.Fatalf("key text model field = %+v", key)
	}
	port := modelFieldsFor("diy-port", snap)
	if len(port) != 1 || port[0].Kind != "text" || port[0].Value != "/port/a.onnx" {
		t.Fatalf("port path model field = %+v", port)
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

func applyModelsForm(t *testing.T, srv *Server, projectID string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	csrf, cookie := csrfPair(t, srv.Handler())
	form.Set("csrf", csrf)
	form.Set("op", "apply")
	req := httptest.NewRequest(http.MethodPost, "/deployments/"+projectID+"/models",
		strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	return serve(srv.Handler(), req)
}

func TestModelsIgnoreHiddenFieldsAndTokenWhenSourceLocal(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	inf, _ := project(t, st, "inference-1", "diy-inference")
	key, _ := project(t, st, "key-1", "diy-key")
	recordInferenceHost(t, st, inf, now, "http://192.0.2.50:8092", true, true)
	recordCaps(t, st, key, "diy-key", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, key.ID, "diy-key", keyModelSnapshot())
	form := url.Values{
		"source_detector": {"local"}, "host_detector": {"http://192.0.2.50:8092"},
		"fallback_detector": {"local"}, "token_detector": {"typed-token"},
		"model_DIYKEY_RAM_MODEL": {"/key/b.onnx"},
	}
	rr := applyModelsForm(t, srv, key.ID, form)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("apply status = %d: %s", rr.Code, rr.Body.String())
	}
	params := deliveredAction(t, srv, key.ID, "settings.set")
	var values map[string]string
	if err := json.Unmarshal([]byte(params["values"].(string)), &values); err != nil {
		t.Fatal(err)
	}
	if values["DIYKEY_RAM_MODEL"] != "/key/b.onnx" {
		t.Fatalf("local model change missing: %#v", values)
	}
	for _, hidden := range []string{"DIYKEY_MODELD_TOKEN", "DIYKEY_MODELD_URL", "DIYKEY_MODELD_FALLBACK"} {
		if _, ok := values[hidden]; ok {
			t.Fatalf("local source applied hidden field %s: %#v", hidden, values)
		}
	}
}

func TestModelsIgnoreHiddenLocalFieldsWhenSharedFallbackWaits(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	inf, _ := project(t, st, "inference-1", "diy-inference")
	key, _ := project(t, st, "key-1", "diy-key")
	recordInferenceHost(t, st, inf, now, "http://192.0.2.50:8092", true, true)
	recordCaps(t, st, key, "diy-key", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, key.ID, "diy-key", keyModelSnapshot())
	form := url.Values{
		"source_detector": {"shared"}, "host_detector": {"http://192.0.2.50:8092"},
		"fallback_detector": {"wait"}, "model_DIYKEY_RAM_MODEL": {"/key/b.onnx"},
	}
	rr := applyModelsForm(t, srv, key.ID, form)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("apply status = %d: %s", rr.Code, rr.Body.String())
	}
	params := deliveredAction(t, srv, key.ID, "settings.set")
	var values map[string]string
	if err := json.Unmarshal([]byte(params["values"].(string)), &values); err != nil {
		t.Fatal(err)
	}
	if values["DIYKEY_MODELD_MODE"] != "remote" || values["DIYKEY_MODELD_URL"] != "http://192.0.2.50:8092" {
		t.Fatalf("shared values = %#v", values)
	}
	if _, ok := values["DIYKEY_RAM_MODEL"]; ok {
		t.Fatalf("hidden local model was applied with fallback=wait: %#v", values)
	}
}

func TestModelsApplyDisabledWhenEnvNotWritable(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	key, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, key, "diy-key", now, "settings.get", "settings.set", "settings.restart")
	snap := keyModelSnapshot()
	snap["target"].(map[string]any)["env_writable"] = false
	installSettingsSnapshot(t, srv, key.ID, "diy-key", snap)
	body := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+key.ID, nil)).Body.String()
	if strings.Contains(body, ">Apply and restart<") || !strings.Contains(body, "not writable by the agent") {
		t.Fatalf("unwritable Models editor still offers Apply: %s", body)
	}
	rr := applyModelsForm(t, srv, key.ID, url.Values{"source_detector": {"local"}})
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "not writable") {
		t.Fatalf("unwritable apply response = %d: %s", rr.Code, rr.Body.String())
	}
	for _, c := range srv.cfg.Control.List(key.ID, 10) {
		if c.Action == "settings.set" {
			t.Fatal("unwritable apply queued settings.set")
		}
	}
}

func TestPortModelEditorMapsSharedAndLocalModes(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	inf, _ := project(t, st, "inference-1", "diy-inference")
	port, _ := project(t, st, "port-1", "diy-port")
	recordInferenceHost(t, st, inf, now, "http://192.0.2.50:8092", true, true)
	recordCaps(t, st, port, "diy-port", now, "settings.get", "settings.set", "settings.restart")
	snap := portModelSnapshot()
	snap["modules"].([]any)[0].(map[string]any)["enable"].(map[string]any)["value"] = "shared"
	snap["modules"].([]any)[0].(map[string]any)["settings"].([]any)[0] = map[string]any{
		"key": "AIPORT_MODELD_URL", "label": "Remote inference URL", "kind": "url", "value": "",
	}
	installSettingsSnapshot(t, srv, port.ID, "diy-port", snap)
	body := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+port.ID, nil)).Body.String()
	if !strings.Contains(body, `<option value="shared" selected>Shared inference</option>`) {
		t.Fatalf("port shared detector mode was not rendered as Shared: %s", body)
	}
	rr := applyModelsForm(t, srv, port.ID, url.Values{"source_detector": {"local"}})
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("apply status = %d: %s", rr.Code, rr.Body.String())
	}
	params := deliveredAction(t, srv, port.ID, "settings.set")
	var values map[string]string
	if err := json.Unmarshal([]byte(params["values"].(string)), &values); err != nil {
		t.Fatal(err)
	}
	if values["AIPORT_DETECTOR"] != "local" {
		t.Fatalf("local port detector mode = %#v, want local", values)
	}
}

func TestModelsStaleInferenceHostIsDisabledAndRejected(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	inf, _ := project(t, st, "inference-1", "diy-inference")
	key, _ := project(t, st, "key-1", "diy-key")
	recordInferenceHost(t, st, inf, now.Add(-2*time.Hour), "http://192.0.2.50:8092", true, true)
	recordCaps(t, st, key, "diy-key", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, key.ID, "diy-key", keyModelSnapshot())
	body := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+key.ID, nil)).Body.String()
	if !strings.Contains(body, "report stale") {
		t.Fatalf("stale host not marked: %s", body)
	}
	rr := applyModelsForm(t, srv, key.ID, url.Values{
		"source_detector": {"shared"}, "host_detector": {"http://192.0.2.50:8092"},
	})
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "registered diy-inference host") {
		t.Fatalf("stale host apply = %d: %s", rr.Code, rr.Body.String())
	}
	for _, c := range srv.cfg.Control.List(key.ID, 10) {
		if c.Action == "settings.set" {
			t.Fatal("stale host queued settings.set")
		}
	}
}

func TestModelsWaitingDisablesApplyAndRejectsSecondSet(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	key, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, key, "diy-key", now, "settings.get", "settings.set", "settings.restart")
	installSettingsSnapshot(t, srv, key.ID, "diy-key", keyModelSnapshot())
	if _, err := srv.cfg.Control.Submit(key.ID, "diy-key", "settings.get", nil, false, "test"); err != nil {
		t.Fatal(err)
	}
	body := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+key.ID, nil)).Body.String()
	if strings.Contains(body, ">Apply and restart<") || !strings.Contains(body, "Waiting for the pending settings command") {
		t.Fatalf("waiting editor still offers Apply: %s", body)
	}
	rr := applyModelsForm(t, srv, key.ID, url.Values{"source_detector": {"local"}})
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Wait for the pending settings command") {
		t.Fatalf("waiting apply = %d: %s", rr.Code, rr.Body.String())
	}
}

func TestDeviceSettingsHideLocalOnlyFieldsAndGateCapabilities(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	key, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, key, "diy-key", now, "settings.get")
	snap := keyModelSnapshot()
	snap["system"] = append(snap["system"].([]any), map[string]any{
		"key": "DIYKEY_VLM_URL", "label": "VLM URL", "kind": "url",
		"value": "https://vlm.example", "local_only": true,
	})
	installSettingsSnapshot(t, srv, key.ID, "diy-key", snap)
	body := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/device-settings/"+key.ID, nil)).Body.String()
	if strings.Contains(body, "DIYKEY_VLM_URL") || strings.Contains(body, "set_DIYKEY_VLM_URL") {
		t.Fatalf("local-only setting rendered in device settings: %s", body)
	}
	if strings.Contains(body, ">Save settings<") || strings.Contains(body, ">Restart now<") {
		t.Fatalf("unsupported settings actions rendered: %s", body)
	}
	if !strings.Contains(body, "does not advertise settings.set") ||
		!strings.Contains(body, "does not advertise settings.restart") {
		t.Fatalf("capability hints missing: %s", body)
	}
	rr := settingsForm(t, srv.Handler(), key.ID, url.Values{
		"op": {"apply"}, "set_DIYKEY_VLM_URL": {"https://other.example"},
	})
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Nothing changed") {
		t.Fatalf("local-only submit response = %d: %s", rr.Code, rr.Body.String())
	}
	for _, c := range srv.cfg.Control.List(key.ID, 10) {
		if c.Action == "settings.set" {
			t.Fatal("local-only field was queued")
		}
	}
}
