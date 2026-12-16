package web

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/hutchx86/diy-orchestrator/internal/control"
	"github.com/hutchx86/diy-orchestrator/internal/store"
)

// The Models page is a front end over each daemon's settings catalog. The
// daemon owns the files and validation; the orchestrator only shows the
// choices its settings.get returned and submits selected values via
// settings.set. Shared roles live on diy-inference; key and port show their
// local and fallback models.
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

type modelGroupSpec struct {
	ID   string
	Name string
	Hint string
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

var modelGroups = map[string][]modelGroupSpec{
	"diy-inference": {{
		ID: "shared", Name: "Shared models",
		Hint: "Loaded by diy-inference. Key and port clients use these in remote or shared inference mode.",
	}},
	"diy-key": {
		{
			ID: "fallback", Name: "Local fallback for shared inference",
			Hint: "Used only in local mode or with explicit local fallback. While remote or shared inference is active, the shared models above are used.",
		},
		{
			ID: "key", Name: "Key-only models",
			Hint: "Loaded by the key itself. diy-inference does not serve these.",
		},
	},
	"diy-port": {{
		ID: "fallback", Name: "Local detector fallback",
		Hint: "Used only when the port runs its detector locally or falls back locally. In remote or shared mode, diy-inference owns the detector. Port-local face and LPR model paths are fixed and not configurable.",
	}},
}

func modelKindLabel(kind string) string {
	switch kind {
	case "diy-inference":
		return "Shared inference"
	case "diy-key":
		return "AI Key"
	case "diy-port":
		return "AI Port"
	}
	return kind
}

func modelKindNote(kind string) string {
	switch kind {
	case "diy-inference":
		return "Shared models for key and port clients in remote or shared inference mode."
	case "diy-key":
		return "The key's local fallback and key-only models. This card does not change the shared model on diy-inference."
	case "diy-port":
		return "The port's local detector fallback. This card does not change the shared model on diy-inference. Port-local face and LPR model paths are fixed by the port package and are not configurable here; Face and LPR use shared inference in remote or shared mode."
	}
	return ""
}

type modelsOption struct {
	Value    string
	Label    string
	Selected bool
}

type modelsFieldView struct {
	Key     string
	Label   string
	Group   string
	Kind    string
	Value   string
	Help    string
	Options []modelsOption
}

type modelsSection struct {
	Name   string
	Hint   string
	Fields []modelsFieldView
}

type modelsCard struct {
	Project       store.ProjectView
	KindLabel     string
	Note          string
	Target        settingsTarget
	Snapshot      bool
	Waiting       bool
	LastError     string
	LastRefreshed string
	Fields        []modelsFieldView
	Sections      []modelsSection
	CanEdit       bool
}

type modelsPage struct {
	baseData
	Cards      []modelsCard
	Notice     string
	Error      string
	Waiting    bool
	CanRefresh bool
}

func modelFieldsFor(kind string, snap *settingsSnapshot) []modelsFieldView {
	if snap == nil {
		return nil
	}
	wanted := modelSettingKeys[kind]
	fields := make(map[string]settingsField)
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
				Value: m.Enable.Value, Choices: m.Enable.Choices,
			}
		}
	}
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
		view := modelsFieldView{
			Key: key, Label: label, Group: role.Group, Kind: f.Kind,
			Value: f.Value, Help: f.Help,
		}
		choices := f.Choices
		currentMissing := f.Value != "" && !containsString(choices, f.Value)
		if currentMissing {
			choices = append([]string{f.Value}, choices...)
		}
		if f.Value == "" && !containsString(choices, "") {
			choices = append([]string{""}, choices...)
		}
		for _, choice := range choices {
			label := modelChoiceLabel(key, choice)
			if currentMissing && choice == f.Value {
				label = "Current: " + label
			}
			view.Options = append(view.Options, modelsOption{
				Value: choice, Label: label, Selected: choice == f.Value,
			})
		}
		out = append(out, view)
	}
	return out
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

func modelSections(kind string, fields []modelsFieldView) []modelsSection {
	byGroup := make(map[string][]modelsFieldView)
	for _, field := range fields {
		byGroup[field.Group] = append(byGroup[field.Group], field)
	}
	sections := make([]modelsSection, 0, len(modelGroups[kind]))
	for _, group := range modelGroups[kind] {
		if len(byGroup[group.ID]) == 0 {
			continue
		}
		sections = append(sections, modelsSection{
			Name: group.Name, Hint: group.Hint, Fields: byGroup[group.ID],
		})
		delete(byGroup, group.ID)
	}
	if len(byGroup) > 0 {
		var rest []modelsFieldView
		for _, fields := range byGroup {
			rest = append(rest, fields...)
		}
		sections = append(sections, modelsSection{Name: "Other models", Fields: rest})
	}
	return sections
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func (s *Server) modelProjects(r *http.Request) []store.ProjectView {
	projects := s.accessibleProjects(r, s.visibleDeploymentProjects(s.cfg.Store.Snapshot()))
	out := make([]store.ProjectView, 0)
	for _, p := range projects {
		if len(modelSettingKeys[projectKind(p)]) == 0 {
			continue
		}
		out = append(out, p)
	}
	return out
}

func (s *Server) modelsPageData(w http.ResponseWriter, r *http.Request, notice, errMsg string) modelsPage {
	base := s.newBase(w, r, "Models", "Choose the models each daemon loads.", "models")
	principal, _ := s.principal(r)
	data := modelsPage{baseData: base, Notice: notice, Error: errMsg}
	for _, project := range s.modelProjects(r) {
		kind := projectKind(project)
		card := modelsCard{
			Project:   project,
			KindLabel: modelKindLabel(kind),
			Note:      modelKindNote(kind),
		}
		level, _ := projectGrant(project, principal)
		card.CanEdit = accessRank(level) >= accessRank(store.AccessEdit)
		if card.CanEdit {
			data.CanRefresh = true
		}
		snap, cmd := s.latestDeviceSettings(project)
		if snap != nil {
			card.Snapshot = true
			card.Target = snap.Target
			card.Fields = modelFieldsFor(kind, snap)
			card.Sections = modelSections(kind, card.Fields)
			if cmd != nil && cmd.CompletedAt != nil {
				card.LastRefreshed = cmd.CompletedAt.Format("2006-01-02 15:04:05")
			}
		}
		newest := s.newestSettingsCommand(project.ID)
		if newest != nil {
			switch newest.Status {
			case control.StatusPending, control.StatusDelivered:
				card.Waiting = true
				data.Waiting = true
			case control.StatusFailed, control.StatusExpired:
				if newest.Error != "" {
					card.LastError = newest.Error
				} else {
					card.LastError = "The agent did not complete " + newest.Action + "."
				}
			}
		}
		produced := newest != nil &&
			(newest.Action == "settings.get" || newest.Action == "settings.set") &&
			newest.Result["settings"] != nil
		if card.CanEdit && !card.Snapshot && !card.Waiting &&
			(newest == nil || (newest.Status == control.StatusSucceeded && !produced)) {
			if err := s.checkAction(project, "settings.get"); err != nil {
				card.LastError = err.Error()
			} else if _, err := s.cfg.Control.Submit(project.ID, kind, "settings.get", nil, false, requestedBy(r)); err != nil {
				card.LastError = controlFormError(err)
			} else {
				card.Waiting = true
				data.Waiting = true
			}
		}
		data.Cards = append(data.Cards, card)
	}
	return data
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	notice := ""
	if q := r.URL.Query().Get("queued"); q != "" {
		notice = "Queued " + q + ". The agent runs it on its next poll."
	}
	s.render(w, "models", s.modelsPageData(w, r, notice, ""))
}

func (s *Server) queueModelReads(r *http.Request) (int, error) {
	principal, ok := s.principal(r)
	if !ok {
		return 0, nil
	}
	queued := 0
	for _, project := range s.modelProjects(r) {
		if !canProject(project, principal, store.AccessEdit) {
			continue
		}
		if err := s.checkAction(project, "settings.get"); err != nil {
			continue
		}
		kind := projectKind(project)
		if _, err := s.cfg.Control.Submit(project.ID, kind, "settings.get", nil, false, requestedBy(r)); err != nil {
			return queued, err
		}
		queued++
	}
	return queued, nil
}

func (s *Server) handleModelsForm(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.render(w, "models", s.modelsPageData(w, r, "", "Could not read the form."))
		return
	}
	switch r.PostFormValue("op") {
	case "refresh":
		principal, ok := s.principal(r)
		editable := 0
		if ok {
			for _, project := range s.modelProjects(r) {
				if canProject(project, principal, store.AccessEdit) {
					editable++
				}
			}
		}
		if editable == 0 {
			http.Error(w, "edit access required", http.StatusForbidden)
			return
		}
		n, err := s.queueModelReads(r)
		if err != nil {
			s.render(w, "models", s.modelsPageData(w, r, "", controlFormError(err)))
			return
		}
		if n == 0 {
			s.render(w, "models", s.modelsPageData(w, r, "",
				"No editable deployment supports reading model settings."))
			return
		}
		http.Redirect(w, r, "/models?queued=settings.get", http.StatusSeeOther)
	case "apply":
		project, ok := s.cfg.Store.Get(r.PostFormValue("project_id"))
		if !ok {
			http.NotFound(w, r)
			return
		}
		principal, ok := s.principal(r)
		if !ok || isHostProject(project) ||
			s.integrationDisabled(projectKind(project)) ||
			!canProject(project, principal, store.AccessEdit) {
			http.NotFound(w, r)
			return
		}
		kind := projectKind(project)
		if len(modelSettingKeys[kind]) == 0 {
			s.render(w, "models", s.modelsPageData(w, r, "", "This deployment has no model settings."))
			return
		}
		if err := s.checkAction(project, "settings.set"); err != nil {
			s.render(w, "models", s.modelsPageData(w, r, "", err.Error()))
			return
		}
		snap, _ := s.latestDeviceSettings(project)
		if snap == nil {
			s.render(w, "models", s.modelsPageData(w, r, "", "Reload the model settings before applying changes."))
			return
		}
		values := map[string]string{}
		for _, field := range modelFieldsFor(kind, snap) {
			posted := strings.TrimSpace(r.PostFormValue("model_" + field.Key))
			if posted != field.Value {
				values[field.Key] = posted
			}
		}
		if len(values) == 0 {
			s.render(w, "models", s.modelsPageData(w, r, "Nothing changed.", ""))
			return
		}
		encoded, err := json.Marshal(values)
		if err != nil {
			s.render(w, "models", s.modelsPageData(w, r, "", "Could not encode the model selections."))
			return
		}
		params := map[string]any{"values": string(encoded), "restart": true}
		if _, err := s.cfg.Control.Submit(project.ID, kind, "settings.set", params, false, requestedBy(r)); err != nil {
			s.render(w, "models", s.modelsPageData(w, r, "", controlFormError(err)))
			return
		}
		http.Redirect(w, r, "/models?queued=settings.set", http.StatusSeeOther)
	default:
		s.render(w, "models", s.modelsPageData(w, r, "", "Unknown model operation."))
	}
}
