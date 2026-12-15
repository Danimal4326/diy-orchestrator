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
		"DIYKEY_FACE_ENHANCE_MODEL",
		"DIYKEY_REID_MODEL",
		"DIYKEY_CLIP_MODEL",
		"DIYKEY_RAM_PLUS_MODEL",
		"DIYKEY_PACKAGE_MODEL",
		"DIYKEY_E5_MODEL",
		"DIYKEY_RERANK_MODEL",
		"DIYKEY_LPR_OCR_MODEL",
		"DIYKEY_LPR_DETECTOR_MODEL",
		"DIYKEY_VLM_MODEL",
		"DIYKEY_STT_MODEL",
	},
	"diy-port": {"AIPORT_MODEL_PATH"},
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
		return "Shared object detector, face models and LPR are loaded here for key and port clients in remote or shared mode."
	case "diy-key":
		return "Shared detector, face and LPR models are loaded by diy-inference. These are the key's local or fallback models."
	case "diy-port":
		return "Shared detector, face and LPR models are loaded by diy-inference. This is the port's local detector model."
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
	Kind    string
	Value   string
	Help    string
	Options []modelsOption
}

type modelsCard struct {
	Project       store.ProjectView
	KindLabel     string
	Note          string
	Snapshot      bool
	Waiting       bool
	LastError     string
	LastRefreshed string
	Fields        []modelsFieldView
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
		view := modelsFieldView{
			Key: key, Label: f.Label, Kind: f.Kind, Value: f.Value, Help: f.Help,
		}
		choices := f.Choices
		if f.Value == "" && !containsString(choices, "") {
			choices = append([]string{""}, choices...)
		}
		for _, choice := range choices {
			label := filepath.Base(choice)
			if label == "." || label == "" || label == string(filepath.Separator) {
				label = choice
			}
			if choice == "" {
				label = "Default"
			}
			view.Options = append(view.Options, modelsOption{
				Value: choice, Label: label, Selected: choice == f.Value,
			})
		}
		out = append(out, view)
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
			card.Fields = modelFieldsFor(kind, snap)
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
