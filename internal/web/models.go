package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	urlpkg "net/url"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hutchx86/diy-orchestrator/internal/store"
)

// modelSettingKeys are the local model fields each daemon exposes through
// settings.get. Source, host and fallback controls map to the mode, URL and
// fallback keys in the same snapshot.
var modelSettingKeys = map[string][]string{
	"diy-inference": {
		"DIY_INFERENCE_MODEL",
		"DIY_INFERENCE_FACE_MODELS",
		"DIY_INFERENCE_LPR_DETECTOR_MODEL",
		"DIY_INFERENCE_LPR_OCR_MODEL",
	},
	"diy-key": {
		"DIYKEY_RAM_MODEL",
		"DIYKEY_FACE_MODELS",
		"DIYKEY_LPR_DETECTOR_MODEL",
		"DIYKEY_LPR_OCR_MODEL",
		"DIYKEY_FACE_ENHANCE_MODEL",
		"DIYKEY_REID_MODEL",
		"DIYKEY_CLIP_MODEL",
		"DIYKEY_RAM_PLUS_MODEL",
		"DIYKEY_PACKAGE_MODEL",
		"DIYKEY_E5_MODEL",
		"DIYKEY_RERANK_MODEL",
		"DIYKEY_VLM_MODEL",
		"DIYKEY_STT_MODEL",
	},
	"diy-port": {"AIPORT_MODEL_PATH"},
}

type modelRoleSpec struct {
	Label string
	Group string
}

var modelRoles = map[string]map[string]modelRoleSpec{
	"diy-inference": {
		"DIY_INFERENCE_MODEL":              {Label: "Object detector", Group: "shared"},
		"DIY_INFERENCE_FACE_MODELS":        {Label: "Face recognition (YuNet + SFace)", Group: "shared"},
		"DIY_INFERENCE_LPR_DETECTOR_MODEL": {Label: "Licence plate detector", Group: "shared"},
		"DIY_INFERENCE_LPR_OCR_MODEL":      {Label: "Licence plate OCR", Group: "shared"},
	},
	"diy-key": {
		"DIYKEY_RAM_MODEL":          {Label: "Object detector", Group: "fallback"},
		"DIYKEY_FACE_MODELS":        {Label: "Face recognition (YuNet + SFace)", Group: "fallback"},
		"DIYKEY_LPR_DETECTOR_MODEL": {Label: "Licence plate detector", Group: "fallback"},
		"DIYKEY_LPR_OCR_MODEL":      {Label: "Licence plate OCR", Group: "fallback"},
		"DIYKEY_FACE_ENHANCE_MODEL": {Label: "Face Enhance (GFPGAN)", Group: "key"},
		"DIYKEY_REID_MODEL":         {Label: "Person re-ID (OSNet)", Group: "key"},
		"DIYKEY_CLIP_MODEL":         {Label: "Find Anything (CLIP)", Group: "key"},
		"DIYKEY_RAM_PLUS_MODEL":     {Label: "RAM++ tagger", Group: "key"},
		"DIYKEY_PACKAGE_MODEL":      {Label: "Package detection (OWLv2)", Group: "key"},
		"DIYKEY_E5_MODEL":           {Label: "Search text embeddings (e5)", Group: "key"},
		"DIYKEY_RERANK_MODEL":       {Label: "Search reranker", Group: "key"},
		"DIYKEY_VLM_MODEL":          {Label: "AI Summary (VLM)", Group: "key"},
		"DIYKEY_STT_MODEL":          {Label: "Speech to text (Whisper)", Group: "key"},
	},
	"diy-port": {
		"AIPORT_MODEL_PATH": {Label: "Object detector model", Group: "fallback"},
	},
}

type modelsOption struct {
	Value    string
	Label    string
	Selected bool
}

type modelsFieldView struct {
	Key      string
	Label    string
	Group    string
	Kind     string
	Value    string
	Help     string
	Options  []modelsOption
	Disabled bool
}

type modelHostView struct {
	ProjectID string
	Name      string
	Address   string
	Detail    string
	Disabled  bool
	Selected  bool
	Supports  map[string]bool
}

type modelFeatureSpec struct {
	ID          string
	Name        string
	Help        string
	ModeKey     string
	URLKey      string
	FallbackKey string
	TokenKey    string
	DefaultMode string
	SharedModes []string
	LocalKeys   []string
	LocalFixed  string
}

var modelFeatureSpecs = map[string][]modelFeatureSpec{
	"diy-key": {
		{
			ID: "detector", Name: "Object detector",
			Help:    "Shared inference tags events with the host's detector. Local uses the key's detector.",
			ModeKey: "DIYKEY_MODELD_MODE", URLKey: "DIYKEY_MODELD_URL",
			FallbackKey: "DIYKEY_MODELD_FALLBACK", TokenKey: "DIYKEY_MODELD_TOKEN",
			DefaultMode: "auto", SharedModes: []string{"remote", "auto"},
			LocalKeys: []string{"DIYKEY_RAM_MODEL"},
		},
		{
			ID: "faces", Name: "Faces",
			Help:    "Shared inference finds faces and embeddings through the host. Local uses the key's face pair.",
			ModeKey: "DIYKEY_FACE_MODE", URLKey: "DIYKEY_FACE_MODELD_URL",
			FallbackKey: "DIYKEY_FACE_FALLBACK", TokenKey: "DIYKEY_FACE_MODELD_TOKEN",
			DefaultMode: "local", SharedModes: []string{"remote"},
			LocalKeys: []string{"DIYKEY_FACE_MODELS"},
		},
		{
			ID: "lpr", Name: "Licence plates",
			Help:    "Shared inference reads plates through the host. Local uses the key's fast-alpr models.",
			ModeKey: "DIYKEY_LPR_MODE", URLKey: "DIYKEY_LPR_MODELD_URL",
			FallbackKey: "DIYKEY_LPR_FALLBACK", TokenKey: "DIYKEY_LPR_MODELD_TOKEN",
			DefaultMode: "local", SharedModes: []string{"remote"},
			LocalKeys: []string{"DIYKEY_LPR_DETECTOR_MODEL", "DIYKEY_LPR_OCR_MODEL"},
		},
	},
	"diy-port": {
		{
			ID: "detector", Name: "Object detector",
			Help:    "Shared inference uses the host's detector. Local uses the port's detector model.",
			ModeKey: "AIPORT_DETECTOR", URLKey: "AIPORT_MODELD_URL",
			FallbackKey: "AIPORT_MODELD_FALLBACK", TokenKey: "AIPORT_MODELD_TOKEN",
			DefaultMode: "auto", SharedModes: []string{"auto", "shared", "remote"},
			LocalKeys: []string{"AIPORT_MODEL_PATH"},
		},
		{
			ID: "faces", Name: "Faces",
			Help:    "Shared inference uses the host's /faces endpoint. Port-local face models are fixed by the package.",
			ModeKey: "AIPORT_FACE_MODE", URLKey: "AIPORT_FACE_MODELD_URL",
			FallbackKey: "AIPORT_FACE_FALLBACK", TokenKey: "AIPORT_FACE_MODELD_TOKEN",
			DefaultMode: "local", SharedModes: []string{"remote"},
			LocalFixed: "YuNet + SFace (fixed package model)",
		},
		{
			ID: "lpr", Name: "Licence plates",
			Help:    "Shared inference uses the host's /lpr endpoint. Port-local plate models are fixed by the package.",
			ModeKey: "AIPORT_LPR_MODE", URLKey: "AIPORT_LPR_MODELD_URL",
			FallbackKey: "AIPORT_LPR_FALLBACK", TokenKey: "AIPORT_LPR_MODELD_TOKEN",
			DefaultMode: "local", SharedModes: []string{"remote"},
			LocalFixed: "fast-alpr (fixed package models)",
		},
	},
}

type modelFeatureView struct {
	ID             string
	Name           string
	Help           string
	Source         string
	Host           string
	HostRegistered bool
	Hosts          []modelHostView
	Fallback       string
	LocalFields    []modelsFieldView
	LocalFixed     string
	TokenKey       string
	TokenSet       bool
	ReadOnly       bool
}

type modelEditorView struct {
	ProjectID      string
	CSRF           string
	Return         string
	Kind           string
	Note           string
	Features       []modelFeatureView
	LocalTitle     string
	LocalNote      string
	LocalModels    []modelsFieldView
	HasSnapshot    bool
	Waiting        bool
	PendingAction  string
	LastError      string
	Blocked        string
	ReadOnlyReason string
	CanEdit        bool
	CanLoad        bool
	CanApply       bool
}

func snapshotFieldMap(snap *settingsSnapshot) map[string]settingsField {
	fields := make(map[string]settingsField)
	if snap == nil {
		return fields
	}
	for _, m := range snap.Modules {
		for _, f := range m.Settings {
			fields[f.Key] = f
		}
		if m.Enable.Key != "" {
			kind := m.Enable.Kind
			if kind == "path" && len(m.Enable.Choices) > 0 {
				kind = "select"
			}
			label := m.Enable.Label
			if label == "" {
				label = m.Name
			}
			fields[m.Enable.Key] = settingsField{
				Key: m.Enable.Key, Label: label, Kind: kind,
				Default: m.Enable.Default, Choices: m.Enable.Choices, Value: m.Enable.Value,
			}
		}
	}
	for _, f := range snap.System {
		fields[f.Key] = f
	}
	return fields
}

func effectiveSettingValue(f settingsField) string {
	if f.Secret {
		return ""
	}
	if strings.TrimSpace(f.Value) != "" {
		return f.Value
	}
	if f.Kind == "select" && f.Default != nil {
		return fmt.Sprint(f.Default)
	}
	return f.Value
}

func modelChoiceLabel(key, choice string) string {
	if choice == "" {
		return "Default"
	}
	base := filepath.Base(choice)
	if base == "." || base == "" || base == string(filepath.Separator) {
		base = choice
	}
	if key == "DIYKEY_FACE_MODELS" || key == "DIY_INFERENCE_FACE_MODELS" {
		if base == "models" || base == "face" {
			return "YuNet + SFace"
		}
	}
	return base
}

func modelFieldView(key, label, group string, f settingsField) modelsFieldView {
	view := modelsFieldView{
		Key: key, Label: label, Group: group, Kind: "text",
		Value: f.Value, Help: f.Help,
	}
	if f.Kind != "select" {
		return view
	}
	choices := append([]string(nil), f.Choices...)
	value := f.Value
	if value == "" && !containsString(choices, "") {
		choices = append([]string{""}, choices...)
	}
	if value != "" && !containsString(choices, value) {
		choices = append([]string{value}, choices...)
	}
	view.Kind = "select"
	for _, choice := range choices {
		label := modelChoiceLabel(key, choice)
		if value != "" && choice == value && !containsString(f.Choices, value) {
			label = "Current: " + label
		}
		view.Options = append(view.Options, modelsOption{
			Value: choice, Label: label, Selected: choice == value,
		})
	}
	return view
}

func modelFieldsFor(kind string, snap *settingsSnapshot) []modelsFieldView {
	if snap == nil {
		return nil
	}
	fields := snapshotFieldMap(snap)
	wanted := modelSettingKeys[kind]
	out := make([]modelsFieldView, 0, len(wanted))
	for _, key := range wanted {
		f, ok := fields[key]
		if !ok {
			continue
		}
		role := modelRoles[kind][key]
		label := role.Label
		if label == "" {
			label = f.Label
		}
		out = append(out, modelFieldView(key, label, role.Group, f))
	}
	return out
}

func setFieldsDisabled(fields []modelsFieldView, disabled bool) []modelsFieldView {
	for i := range fields {
		fields[i].Disabled = disabled
	}
	return fields
}

func fieldsByKey(fields []modelsFieldView) map[string]modelsFieldView {
	out := make(map[string]modelsFieldView, len(fields))
	for _, f := range fields {
		out[f.Key] = f
	}
	return out
}

func fieldsForKeys(fields map[string]modelsFieldView, keys []string, disabled bool) []modelsFieldView {
	out := make([]modelsFieldView, 0, len(keys))
	for _, key := range keys {
		if f, ok := fields[key]; ok {
			f.Disabled = disabled
			out = append(out, f)
		}
	}
	return out
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func reportedHostAddress(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := urlpkg.ParseRequestURI(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
		u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") {
		return ""
	}
	return strings.TrimRight(raw, "/")
}

func hostStateReady(v any) bool {
	switch strings.ToLower(strings.TrimSpace(fmt.Sprint(v))) {
	case "ready", "available", "ok", "true":
		return true
	default:
		return false
	}
}

func hostReportSupports(p store.ProjectView) map[string]bool {
	supports := map[string]bool{"detector": true, "faces": true, "lpr": true}
	if p.Report == nil {
		return supports
	}
	for _, st := range p.Report.States {
		switch strings.ToLower(st.Key) {
		case "face", "faces":
			supports["faces"] = hostStateReady(st.Value)
		case "lpr":
			supports["lpr"] = hostStateReady(st.Value)
		}
	}
	return supports
}

func (s *Server) registeredInferenceHosts(r *http.Request) []modelHostView {
	projects := s.accessibleProjects(r, s.visibleDeploymentProjects(s.cfg.Store.Snapshot()))
	hosts := make([]modelHostView, 0)
	for _, p := range projects {
		if projectKind(p) != "diy-inference" || s.integrationDisabled("diy-inference") {
			continue
		}
		h := modelHostView{
			ProjectID: p.ID, Name: p.Name,
			Supports: hostReportSupports(p),
		}
		if p.Report != nil {
			h.Address = reportedHostAddress(p.Report.Instance.Address)
			if p.Report.Instance.Health != "" {
				h.Detail = "health " + p.Report.Instance.Health
			}
		}
		stale := p.LastReportAt != nil && s.now().Sub(*p.LastReportAt) > s.cfg.StaleAfter
		if stale {
			h.Disabled = true
			h.Detail = "report stale"
		} else if h.Address == "" {
			h.Disabled = true
			h.Detail = "no reported address"
		}
		hosts = append(hosts, h)
	}
	sort.Slice(hosts, func(i, j int) bool {
		if hosts[i].Name != hosts[j].Name {
			return hosts[i].Name < hosts[j].Name
		}
		return hosts[i].ProjectID < hosts[j].ProjectID
	})
	return hosts
}

func hostsForFeature(hosts []modelHostView, feature, current string) ([]modelHostView, bool) {
	out := make([]modelHostView, 0, len(hosts))
	matched := false
	for _, h := range hosts {
		if feature == "faces" && !h.Supports["faces"] {
			continue
		}
		if feature == "lpr" && !h.Supports["lpr"] {
			continue
		}
		h.Selected = h.Address != "" && current != "" && h.Address == current
		if h.Selected {
			matched = true
		}
		out = append(out, h)
	}
	return out, matched
}

func modelControlKeys(kind string) map[string]bool {
	out := make(map[string]bool)
	for _, key := range modelSettingKeys[kind] {
		out[key] = true
	}
	for _, spec := range modelFeatureSpecs[kind] {
		for _, key := range []string{spec.ModeKey, spec.URLKey, spec.FallbackKey, spec.TokenKey} {
			if key != "" {
				out[key] = true
			}
		}
	}
	return out
}

func (s *Server) modelsEditor(r *http.Request, project store.ProjectView, kind string,
	canEdit bool, returnTo, csrf string) *modelEditorView {
	if len(modelSettingKeys[kind]) == 0 {
		return nil
	}
	editor := &modelEditorView{
		ProjectID: project.ID, CSRF: csrf, Return: returnTo, Kind: kind, CanEdit: canEdit,
	}
	snap, _ := s.latestDeviceSettings(project)
	editor.HasSnapshot = snap != nil
	newest := s.newestSettingsCommand(project.ID)
	if newest != nil {
		switch newest.Status {
		case "pending", "delivered":
			editor.Waiting = true
			editor.PendingAction = newest.Action
		case "failed", "expired":
			if newest.Error != "" {
				editor.LastError = newest.Error
			} else {
				editor.LastError = "The agent did not complete " + newest.Action + "."
			}
		}
	}
	if canEdit && !editor.Waiting {
		if err := s.checkAction(project, "settings.get"); err != nil {
			editor.Blocked = err.Error()
		} else {
			editor.CanLoad = true
		}
		if snap != nil {
			if err := s.checkAction(project, "settings.set"); err != nil {
				if editor.Blocked == "" {
					editor.Blocked = err.Error()
				}
			} else if !snap.Target.EnvWritable {
				editor.ReadOnlyReason = "Applying is disabled because the settings file is not writable by the agent."
			} else {
				editor.CanApply = true
			}
		}
	}
	if snap == nil {
		return editor
	}
	if !editor.CanApply && editor.ReadOnlyReason == "" {
		switch {
		case !canEdit:
			editor.ReadOnlyReason = "View only. Model changes require edit access and settings.set."
		case editor.Waiting:
			editor.ReadOnlyReason = "Waiting for the pending settings command before editing."
		case editor.Blocked != "":
			editor.ReadOnlyReason = "Model changes are unavailable: " + editor.Blocked
		default:
			editor.ReadOnlyReason = "View only. Model changes require edit access and settings.set."
		}
	}
	readOnly := !editor.CanApply
	fields := snapshotFieldMap(snap)
	modelFields := modelFieldsFor(kind, snap)
	switch kind {
	case "diy-inference":
		editor.Note = "These are the shared models loaded by this diy-inference deployment. Key and port clients use them when configured with this host."
		editor.LocalTitle = "Host models"
		editor.LocalNote = "The detector, face pair, LPR detector and LPR OCR are selected here and applied by restarting this deployment."
		editor.LocalModels = setFieldsDisabled(modelFields, readOnly)
	case "diy-key", "diy-port":
		editor.Note = "Choose where each shared-capable feature runs. Shared inference uses a registered diy-inference deployment; local uses this deployment's own models. The host's loaded model is managed on that host."
		byKey := fieldsByKey(modelFields)
		hosts := s.registeredInferenceHosts(r)
		for _, spec := range modelFeatureSpecs[kind] {
			modeField := fields[spec.ModeKey]
			mode := effectiveSettingValue(modeField)
			if mode == "" {
				mode = spec.DefaultMode
			}
			source := "local"
			if containsString(spec.SharedModes, strings.ToLower(mode)) {
				source = "shared"
			}
			currentHost := ""
			if f, ok := fields[spec.URLKey]; ok {
				currentHost = effectiveSettingValue(f)
			}
			fallback := "wait"
			if f, ok := fields[spec.FallbackKey]; ok && effectiveSettingValue(f) == "local" {
				fallback = "local"
			}
			feature := modelFeatureView{
				ID: spec.ID, Name: spec.Name, Help: spec.Help,
				Source: source, Host: currentHost, Fallback: fallback,
				ReadOnly: readOnly,
			}
			if spec.LocalFixed != "" {
				feature.LocalFixed = spec.LocalFixed
			}
			feature.LocalFields = fieldsForKeys(byKey, spec.LocalKeys, readOnly)
			if spec.TokenKey != "" {
				feature.TokenKey = spec.TokenKey
				if tf, ok := fields[spec.TokenKey]; ok {
					feature.TokenSet = tf.Set || tf.Value != ""
				}
			}
			feature.Hosts, feature.HostRegistered = hostsForFeature(hosts, spec.ID, currentHost)
			editor.Features = append(editor.Features, feature)
		}
		if kind == "diy-key" {
			editor.LocalTitle = "Key-only models"
			editor.LocalNote = "These models run in the key and are not served by diy-inference."
			for _, f := range modelFields {
				if f.Group == "key" {
					f.Disabled = readOnly
					editor.LocalModels = append(editor.LocalModels, f)
				}
			}
		}
	}
	return editor
}

func featureCurrent(spec modelFeatureSpec, fields map[string]settingsField, kind string) (string, string, string, string) {
	mode := effectiveSettingValue(fields[spec.ModeKey])
	if mode == "" {
		mode = spec.DefaultMode
	}
	source := "local"
	if containsString(spec.SharedModes, strings.ToLower(mode)) {
		source = "shared"
	}
	host := effectiveSettingValue(fields[spec.URLKey])
	fallback := ""
	if strings.EqualFold(effectiveSettingValue(fields[spec.FallbackKey]), "local") {
		fallback = "local"
	}
	return mode, source, host, fallback
}

func (s *Server) modelSettingsChanges(r *http.Request, kind string, snap *settingsSnapshot) (map[string]string, string) {
	if snap == nil {
		return nil, "Load the model settings before applying changes."
	}
	fields := snapshotFieldMap(snap)
	modelFields := modelFieldsFor(kind, snap)
	changes := map[string]string{}
	addModelChange := func(f modelsFieldView) {
		vals, ok := r.PostForm["model_"+f.Key]
		if !ok || len(vals) == 0 {
			return
		}
		posted := strings.TrimSpace(vals[0])
		if posted != f.Value {
			changes[f.Key] = posted
		}
	}
	if kind == "diy-inference" {
		for _, f := range modelFields {
			addModelChange(f)
		}
		if len(changes) == 0 {
			return nil, ""
		}
		return changes, ""
	}
	featureLocal := make(map[string]bool)
	for _, spec := range modelFeatureSpecs[kind] {
		for _, key := range spec.LocalKeys {
			featureLocal[key] = true
		}
	}
	for _, f := range modelFields {
		if !featureLocal[f.Key] {
			addModelChange(f)
		}
	}
	hosts := s.registeredInferenceHosts(r)
	for _, spec := range modelFeatureSpecs[kind] {
		curMode, curSource, curHost, curFallback := featureCurrent(spec, fields, kind)
		source := strings.TrimSpace(r.PostFormValue("source_" + spec.ID))
		if source == "" {
			source = curSource
		}
		if source != "shared" && source != "local" {
			return nil, "Choose shared inference or local for " + spec.Name + "."
		}
		sourceChanged := source != curSource
		targetMode := curMode
		targetHost := curHost
		targetFallback := curFallback
		if source == "shared" {
			host := strings.TrimSpace(r.PostFormValue("host_" + spec.ID))
			if sourceChanged && host == "" {
				return nil, "Choose a registered diy-inference host for " + spec.Name + "."
			}
			if host != "" && host != curHost {
				allowed := false
				for _, h := range hosts {
					if h.Address == host && !h.Disabled && h.Supports[spec.ID] {
						allowed = true
						break
					}
				}
				if !allowed && !(sourceChanged == false && host == curHost) {
					return nil, "Choose a registered diy-inference host for " + spec.Name + "."
				}
				targetHost = host
				targetMode = "remote"
			}
			if sourceChanged {
				if targetHost == "" {
					return nil, "Choose a registered diy-inference host for " + spec.Name + "."
				}
				allowed := false
				for _, h := range hosts {
					if h.Address == targetHost && !h.Disabled && h.Supports[spec.ID] {
						allowed = true
						break
					}
				}
				if !allowed {
					return nil, "Choose a registered diy-inference host for " + spec.Name + "."
				}
				targetMode = "remote"
			}
			if vals, ok := r.PostForm["fallback_"+spec.ID]; ok && len(vals) > 0 {
				if strings.TrimSpace(vals[0]) == "local" {
					targetFallback = "local"
				} else {
					targetFallback = ""
				}
			}
			if token := strings.TrimSpace(r.PostFormValue("token_" + spec.ID)); token != "" {
				changes[spec.TokenKey] = token
			}
		} else if sourceChanged {
			targetMode = localModeFor(spec, kind, curMode)
		}
		if targetMode != curMode {
			changes[spec.ModeKey] = targetMode
		}
		if targetHost != curHost {
			changes[spec.URLKey] = targetHost
		}
		if targetFallback != curFallback {
			changes[spec.FallbackKey] = targetFallback
		}
		if source == "local" || targetFallback == "local" {
			for _, f := range modelFields {
				if containsString(spec.LocalKeys, f.Key) {
					addModelChange(f)
				}
			}
		}
	}
	if len(changes) == 0 {
		return nil, ""
	}
	return changes, ""
}

func localModeFor(spec modelFeatureSpec, kind, current string) string {
	if kind == "diy-port" && spec.ID == "detector" {
		switch strings.ToLower(current) {
		case "rknn", "edgetpu", "openvino", "cpu":
			return current
		}
		return "local"
	}
	return "local"
}

func redirectModels(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/deployments", http.StatusSeeOther)
}

func (s *Server) renderModelError(w http.ResponseWriter, r *http.Request, project store.ProjectView, back, message string) {
	if back == "device" {
		s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "", message))
		return
	}
	s.render(w, "deployment", s.deploymentPageData(w, r, project, "", message))
}

func modelBack(r *http.Request, project store.ProjectView) (string, string) {
	if r.PostFormValue("return") == "device" {
		return "device", "/device-settings/" + project.ID
	}
	return "deployment", "/deployments/" + project.ID
}

func (s *Server) handleDeploymentModelsForm(w http.ResponseWriter, r *http.Request) {
	project, ok := s.cfg.Store.Get(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if isHostProject(project) {
		http.NotFound(w, r)
		return
	}
	kind := projectKind(project)
	if len(modelSettingKeys[kind]) == 0 {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.render(w, "deployment", s.deploymentPageData(w, r, project, "", "Could not read the model form."))
		return
	}
	back, target := modelBack(r, project)
	switch r.PostFormValue("op") {
	case "refresh":
		if newest := s.newestSettingsCommand(project.ID); newest != nil &&
			(newest.Status == "pending" || newest.Status == "delivered") {
			s.renderModelError(w, r, project, back, "Wait for the pending settings command before reloading models.")
			return
		}
		if err := s.checkAction(project, "settings.get"); err != nil {
			s.renderModelError(w, r, project, back, err.Error())
			return
		}
		if _, err := s.cfg.Control.Submit(project.ID, kind, "settings.get", nil, false, requestedBy(r)); err != nil {
			s.renderModelError(w, r, project, back, controlFormError(err))
			return
		}
		http.Redirect(w, r, target+"?queued=settings.get", http.StatusSeeOther)
	case "apply":
		if newest := s.newestSettingsCommand(project.ID); newest != nil &&
			(newest.Status == "pending" || newest.Status == "delivered") {
			s.renderModelError(w, r, project, back, "Wait for the pending settings command before editing models.")
			return
		}
		snap, _ := s.latestDeviceSettings(project)
		if snap == nil {
			s.renderModelError(w, r, project, back, "Load the model settings before applying changes.")
			return
		}
		if !snap.Target.EnvWritable {
			s.renderModelError(w, r, project, back, "The settings file is not writable by the agent.")
			return
		}
		if err := s.checkAction(project, "settings.set"); err != nil {
			s.renderModelError(w, r, project, back, err.Error())
			return
		}
		values, msg := s.modelSettingsChanges(r, kind, snap)
		if msg != "" {
			s.renderModelError(w, r, project, back, msg)
			return
		}
		if len(values) == 0 {
			if back == "device" {
				s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "Nothing changed.", ""))
			} else {
				s.render(w, "deployment", s.deploymentPageData(w, r, project, "Nothing changed.", ""))
			}
			return
		}
		encoded, err := json.Marshal(values)
		if err != nil {
			s.renderModelError(w, r, project, back, "Could not encode the model settings.")
			return
		}
		params := map[string]any{"values": string(encoded), "restart": true}
		if _, err := s.cfg.Control.Submit(project.ID, kind, "settings.set", params, false, requestedBy(r)); err != nil {
			s.renderModelError(w, r, project, back, controlFormError(err))
			return
		}
		http.Redirect(w, r, target+"?queued=settings.set", http.StatusSeeOther)
	default:
		s.renderModelError(w, r, project, back, "Unknown model operation.")
	}
}
