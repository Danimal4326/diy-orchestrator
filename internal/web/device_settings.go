package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/hutchx86/diy-orchestrator/internal/control"
	"github.com/hutchx86/diy-orchestrator/internal/store"
)

// The device settings page is driven by the catalog the agent returns from
// settings.get. It renders the same fields, help and choices as the local
// console, so the two cannot drift apart. Nothing is cached: the snapshot is
// read from the newest succeeded settings.get or settings.set command result,
// which lives in memory with the rest of the command history.
var deviceSettingsActions = map[string]bool{
	"settings.get":     true,
	"settings.set":     true,
	"settings.restart": true,
}

type settingsField struct {
	Key         string   `json:"key"`
	Label       string   `json:"label"`
	Kind        string   `json:"kind"`
	Default     any      `json:"default"`
	Help        string   `json:"help"`
	Choices     []string `json:"choices"`
	Min         *float64 `json:"min"`
	Max         *float64 `json:"max"`
	Secret      bool     `json:"secret"`
	Advanced    bool     `json:"advanced"`
	LocalOnly   bool     `json:"local_only"`
	Placeholder string   `json:"placeholder"`
	Unit        string   `json:"unit"`
	Value       string   `json:"value"`
	Set         bool     `json:"set"`
	FromFile    bool     `json:"from_file"`
	FromEnv     bool     `json:"from_env"`
}

type settingsEnable struct {
	Control   string   `json:"control"`
	Key       string   `json:"key"`
	Kind      string   `json:"kind"`
	Label     string   `json:"label"`
	Choices   []string `json:"choices"`
	Default   string   `json:"default"`
	Value     string   `json:"value"`
	LocalOnly bool     `json:"local_only"`
}

type settingsModule struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	What      string          `json:"what"`
	Code      string          `json:"code"`
	Runs      string          `json:"runs"`
	Needs     string          `json:"needs"`
	BuildNote string          `json:"build_note"`
	On        bool            `json:"on"`
	Ready     bool            `json:"ready"`
	Enable    settingsEnable  `json:"enable"`
	Settings  []settingsField `json:"settings"`
}

type settingsTarget struct {
	Kind        string   `json:"kind"`
	Label       string   `json:"label"`
	Unit        string   `json:"unit"`
	Instance    string   `json:"instance"`
	EnvFile     string   `json:"env_file"`
	EnvWritable bool     `json:"env_writable"`
	Restart     string   `json:"restart"`
	Note        string   `json:"note"`
	Error       string   `json:"error"`
	Pending     int      `json:"pending"`
	PendingKeys []string `json:"pending_keys"`
}

type settingsSnapshot struct {
	Modules []settingsModule `json:"modules"`
	System  []settingsField  `json:"system"`
	Target  settingsTarget   `json:"target"`
	Pending int              `json:"pending"`
}

type settingsFieldView struct {
	Key         string
	FormName    string
	Label       string
	Kind        string
	Help        string
	Choices     []string
	Min         string
	Max         string
	Step        string
	Value       string
	Checked     bool
	Placeholder string
	Unit        string
	ReadOnly    bool
}

type settingsModuleView struct {
	ID        string
	Name      string
	What      string
	Code      string
	Runs      string
	Needs     string
	BuildNote string
	On        bool
	Ready     bool
	Enable    *settingsFieldView
	Fields    []settingsFieldView
	Advanced  []settingsFieldView
}

type deviceSettingsPage struct {
	baseData
	Project       store.ProjectView
	Kind          string
	KindClass     string
	Target        settingsTarget
	Modules       []settingsModuleView
	System        []settingsFieldView
	HasSnapshot   bool
	LastRefreshed string
	Waiting       bool
	PendingAction string
	LastError     string
	Notice        string
	Error         string

	CanEdit       bool
	CanRefresh    bool
	CanSave       bool
	CanRestart    bool
	Models        *modelEditorView
	Model         string
	ModelOptions  []string
	ModelBlocked  string
	ModelInstance string
	ModelCanApply bool
}

// currentModel turns the reported platform into the catalog choice.
func currentModel(project store.ProjectView) string {
	if project.Report == nil || project.Report.Instance.Model == "" {
		return ""
	}
	if strings.Contains(strings.ToUpper(project.Report.Instance.Model), "X") {
		return "AI Port X"
	}
	return "AI Port"
}

func isDeviceSettingsAction(name string) bool {
	return deviceSettingsActions[name]
}

func numberText(n *float64) string {
	if n == nil {
		return ""
	}
	return fmt.Sprintf("%g", *n)
}

func isOffText(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}

// effectiveBool matches catalog.as_bool: an unset value follows the default,
// and flags are on unless they are explicitly off.
func effectiveBool(value string, def any) bool {
	if strings.TrimSpace(value) != "" {
		return !isOffText(value)
	}
	if b, ok := def.(bool); ok {
		return b
	}
	if def == nil {
		return true
	}
	return !isOffText(fmt.Sprint(def))
}

func choicesWithValue(choices []string, value string) []string {
	for _, choice := range choices {
		if choice == value {
			return choices
		}
	}
	return append([]string{value}, choices...)
}

func settingsFieldViewOf(f settingsField) settingsFieldView {
	v := settingsFieldView{
		Key:         f.Key,
		FormName:    "set_" + f.Key,
		Label:       f.Label,
		Kind:        f.Kind,
		Help:        f.Help,
		Choices:     f.Choices,
		Min:         numberText(f.Min),
		Max:         numberText(f.Max),
		Value:       f.Value,
		Placeholder: f.Placeholder,
		Unit:        f.Unit,
	}
	switch f.Kind {
	case "bool":
		v.Kind = "bool"
		v.Checked = effectiveBool(f.Value, f.Default)
	case "int":
		v.Kind = "number"
		v.Step = "1"
	case "float":
		v.Kind = "number"
		v.Step = "any"
	case "select":
		v.Kind = "select"
		if v.Value == "" && f.Default != nil {
			v.Value = fmt.Sprint(f.Default)
		}
		v.Choices = choicesWithValue(v.Choices, v.Value)
	case "secret":
		v.Kind = "password"
		v.Value = ""
	default:
		v.Kind = "text"
	}
	return v
}

func settingsEnableView(e settingsEnable) *settingsFieldView {
	if e.Key == "" {
		return nil
	}
	v := settingsFieldView{
		Key:      e.Key,
		FormName: "set_" + e.Key,
		Value:    e.Value,
		Choices:  e.Choices,
	}
	switch e.Kind {
	case "flag":
		v.Label = "Enabled"
		v.Kind = "bool"
		v.Checked = effectiveBool(e.Value, nil)
	case "backend":
		v.Label = "Backend"
		v.Kind = "select"
		if v.Value == "" {
			v.Value = e.Default
		}
		v.Choices = choicesWithValue(v.Choices, v.Value)
	case "path":
		v.Label = "Model path"
		if e.Label != "" {
			v.Label = e.Label
		}
		if len(e.Choices) > 0 {
			v.Kind = "select"
			v.Choices = choicesWithValue(v.Choices, v.Value)
		} else {
			v.Kind = "text"
			v.Help = "Set a path to enable this module."
		}
	default:
		v.Label = "Enabled"
		v.Kind = "text"
	}
	return &v
}

func settingsModuleViews(snap *settingsSnapshot) []settingsModuleView {
	rows := make([]settingsModuleView, 0, len(snap.Modules))
	for _, m := range snap.Modules {
		row := settingsModuleView{
			ID:        m.ID,
			Name:      m.Name,
			What:      m.What,
			Code:      m.Code,
			Runs:      m.Runs,
			Needs:     m.Needs,
			BuildNote: m.BuildNote,
			On:        m.On,
			Ready:     m.Ready,
			Enable:    settingsEnableView(m.Enable),
		}
		for _, f := range m.Settings {
			v := settingsFieldViewOf(f)
			if f.Advanced {
				row.Advanced = append(row.Advanced, v)
			} else {
				row.Fields = append(row.Fields, v)
			}
		}
		rows = append(rows, row)
	}
	return rows
}

func settingsSystemViews(snap *settingsSnapshot) []settingsFieldView {
	rows := make([]settingsFieldView, 0, len(snap.System))
	for _, f := range snap.System {
		rows = append(rows, settingsFieldViewOf(f))
	}
	return rows
}

// settingsFormFields returns every editable field, including the module enable
// controls, in the order the page renders them.
func settingsFormFields(snap *settingsSnapshot, skip map[string]bool) []settingsField {
	fields := make([]settingsField, 0, len(snap.System)+len(snap.Modules)*4)
	keep := func(key string) bool { return key != "" && !skip[key] }
	for _, m := range snap.Modules {
		if keep(m.Enable.Key) {
			f := settingsField{
				Key:     m.Enable.Key,
				Kind:    m.Enable.Kind,
				Default: m.Enable.Default,
				Value:   m.Enable.Value,
			}
			switch m.Enable.Kind {
			case "flag":
				f.Kind = "bool"
				f.Default = nil
			case "backend":
				f.Kind = "select"
			case "path":
				f.Kind = "text"
				f.Default = nil
			}
			fields = append(fields, f)
		}
		for _, f := range m.Settings {
			if !skip[f.Key] {
				fields = append(fields, f)
			}
		}
	}
	for _, f := range snap.System {
		if !skip[f.Key] {
			fields = append(fields, f)
		}
	}
	return fields
}

func filterModuleViews(views []settingsModuleView, skip map[string]bool) []settingsModuleView {
	out := views[:0]
	for _, view := range views {
		if view.Enable != nil && skip[view.Enable.Key] {
			view.Enable = nil
		}
		fields := view.Fields[:0]
		for _, f := range view.Fields {
			if !skip[f.Key] {
				fields = append(fields, f)
			}
		}
		view.Fields = fields
		advanced := view.Advanced[:0]
		for _, f := range view.Advanced {
			if !skip[f.Key] {
				advanced = append(advanced, f)
			}
		}
		view.Advanced = advanced
		if view.Enable != nil || len(view.Fields) > 0 || len(view.Advanced) > 0 || view.BuildNote != "" {
			out = append(out, view)
		}
	}
	return out
}

func localOnlyControlKeys(snap *settingsSnapshot) map[string]bool {
	out := make(map[string]bool)
	if snap == nil {
		return out
	}
	for _, m := range snap.Modules {
		if m.Enable.LocalOnly && m.Enable.Key != "" {
			out[m.Enable.Key] = true
		}
		for _, f := range m.Settings {
			if f.LocalOnly {
				out[f.Key] = true
			}
		}
	}
	for _, f := range snap.System {
		if f.LocalOnly {
			out[f.Key] = true
		}
	}
	return out
}

func deviceControlSkip(kind string, snap *settingsSnapshot) map[string]bool {
	skip := modelControlKeys(kind)
	for key := range localOnlyControlKeys(snap) {
		skip[key] = true
	}
	return skip
}

func filterSystemViews(views []settingsFieldView, skip map[string]bool) []settingsFieldView {
	out := views[:0]
	for _, view := range views {
		if !skip[view.Key] {
			out = append(out, view)
		}
	}
	return out
}

// submittedSettings returns only the keys the operator changed. A blank secret
// keeps the stored value; an unchecked boolean is an explicit off.
func submittedSettings(r *http.Request, snap *settingsSnapshot, skip map[string]bool) map[string]string {
	values := make(map[string]string)
	for _, f := range settingsFormFields(snap, skip) {
		name := "set_" + f.Key
		if f.Kind == "bool" {
			on := strings.TrimSpace(r.PostFormValue(name)) != ""
			if on != effectiveBool(f.Value, f.Default) {
				if on {
					values[f.Key] = "1"
				} else {
					values[f.Key] = "0"
				}
			}
			continue
		}
		value := strings.TrimSpace(r.PostFormValue(name))
		if f.Kind == "secret" {
			if value != "" {
				values[f.Key] = value
			}
			continue
		}
		old := f.Value
		if f.Kind == "select" && strings.TrimSpace(old) == "" && f.Default != nil {
			old = fmt.Sprint(f.Default)
		}
		if value != old {
			values[f.Key] = value
		}
	}
	return values
}

// latestDeviceSettings returns the newest succeeded settings.get or settings.set
// result that carries a catalog snapshot.
func (s *Server) latestDeviceSettings(project store.ProjectView) (*settingsSnapshot, *control.Command) {
	for _, c := range s.cfg.Control.List(project.ID, 100) {
		if c.Status != control.StatusSucceeded || !deviceSettingsActions[c.Action] {
			continue
		}
		raw, ok := c.Result["settings"]
		if !ok {
			continue
		}
		b, err := json.Marshal(raw)
		if err != nil {
			continue
		}
		var snap settingsSnapshot
		if err := json.Unmarshal(b, &snap); err != nil {
			continue
		}
		return &snap, &c
	}
	return nil, nil
}

func (s *Server) newestSettingsCommand(projectID string) *control.Command {
	for _, c := range s.cfg.Control.List(projectID, 100) {
		if deviceSettingsActions[c.Action] {
			return &c
		}
	}
	return nil
}

func (s *Server) deviceSettingsPageData(w http.ResponseWriter, r *http.Request, project store.ProjectView, notice, errMsg string) deviceSettingsPage {
	snapshot := s.cfg.Store.Snapshot()
	s.buildDevices(snapshot)
	base := s.newBase(w, r, "Device settings", project.Name, "deployments")
	base.BackURL = "/deployments/" + project.ID
	base.DevicesCount = s.visibleDeploymentCount(r)

	kind := projectKind(project)
	snap, cmd := s.latestDeviceSettings(project)
	principal, _ := s.principal(r)
	level, _ := projectGrant(project, principal)
	canEdit := accessRank(level) >= accessRank(store.AccessEdit)
	data := deviceSettingsPage{
		baseData:    base,
		Project:     project,
		Kind:        kind,
		KindClass:   s.integrations.Class(kind),
		Notice:      notice,
		Error:       errMsg,
		HasSnapshot: snap != nil,
		CanEdit:     canEdit,
		CanRefresh:  canEdit && s.checkAction(project, "settings.get") == nil,
		CanSave:     canEdit && s.checkAction(project, "settings.set") == nil,
		CanRestart:  canEdit && s.checkAction(project, "settings.restart") == nil,
	}
	if snap != nil {
		data.Target = snap.Target
		skip := deviceControlSkip(kind, snap)
		data.Modules = filterModuleViews(settingsModuleViews(snap), skip)
		data.System = filterSystemViews(settingsSystemViews(snap), skip)
		if cmd != nil && cmd.CompletedAt != nil {
			data.LastRefreshed = cmd.CompletedAt.Format("2006-01-02 15:04:05")
		}
	}
	data.Models = s.modelsEditor(r, project, kind, data.CanEdit, "device", base.CSRF)
	if !data.CanEdit || !data.CanSave {
		for i := range data.System {
			data.System[i].ReadOnly = true
		}
		for i := range data.Modules {
			if data.Modules[i].Enable != nil {
				data.Modules[i].Enable.ReadOnly = true
			}
			for j := range data.Modules[i].Fields {
				data.Modules[i].Fields[j].ReadOnly = true
			}
			for j := range data.Modules[i].Advanced {
				data.Modules[i].Advanced[j].ReadOnly = true
			}
		}
	}
	if kind == "diy-port" {
		if action, ok := s.integrations.FindAction(kind, "instance.model"); ok {
			for _, field := range action.Fields {
				if field.Name == "model" {
					data.ModelOptions = field.Options
					break
				}
			}
			data.ModelInstance = data.Target.Instance
			data.Model = currentModel(project)
			cameras := countEntities(project, "camera")
			switch {
			case cameras > 0:
				data.ModelBlocked = "Unpair all cameras to switch model"
			case data.ModelInstance == "":
				data.ModelBlocked = "The agent did not report its instance name. Reload the settings."
			case data.Model == "":
				data.ModelBlocked = "The device did not report its model. Choose AI Port or AI Port X explicitly."
			}
			data.ModelCanApply = data.ModelBlocked == ""
		}
	}
	if newest := s.newestSettingsCommand(project.ID); newest != nil {
		switch newest.Status {
		case control.StatusPending, control.StatusDelivered:
			data.Waiting = true
			data.PendingAction = newest.Action
		case control.StatusFailed, control.StatusExpired:
			if newest.Error != "" {
				data.LastError = newest.Error
			} else {
				data.LastError = "The agent did not complete " + newest.Action + "."
			}
		}
	}
	return data
}

func (s *Server) handleDeviceSettings(w http.ResponseWriter, r *http.Request) {
	project, ok := s.cfg.Store.Get(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if isHostProject(project) {
		http.Redirect(w, r, "/hosts/"+project.ID, http.StatusSeeOther)
		return
	}
	if err := s.checkAction(project, "settings.get"); err != nil {
		s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "", err.Error()))
		return
	}
	notice := ""
	if q := r.URL.Query().Get("queued"); q != "" {
		notice = "Queued " + q + ". The agent runs it on its next poll."
	}
	s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, notice, ""))
}

func (s *Server) handleDeviceSettingsForm(w http.ResponseWriter, r *http.Request) {
	project, ok := s.cfg.Store.Get(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if isHostProject(project) {
		http.Redirect(w, r, "/hosts/"+project.ID, http.StatusSeeOther)
		return
	}
	kind := projectKind(project)
	if kind == "" {
		s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "", "The project has not reported a kind yet."))
		return
	}
	if err := r.ParseForm(); err != nil {
		s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "", "Could not read the form."))
		return
	}
	redirect := "/device-settings/" + project.ID
	if newest := s.newestSettingsCommand(project.ID); newest != nil &&
		(newest.Status == control.StatusPending || newest.Status == control.StatusDelivered) {
		s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "", "Wait for the pending settings command."))
		return
	}

	switch r.PostFormValue("op") {
	case "refresh":
		if err := s.checkAction(project, "settings.get"); err != nil {
			s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "", err.Error()))
			return
		}
		if _, err := s.cfg.Control.Submit(project.ID, kind, "settings.get", nil, false, requestedBy(r)); err != nil {
			s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "", controlFormError(err)))
			return
		}
		http.Redirect(w, r, redirect+"?queued="+r.PostFormValue("op"), http.StatusSeeOther)
	case "restart":
		if err := s.checkAction(project, "settings.restart"); err != nil {
			s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "", err.Error()))
			return
		}
		if _, err := s.cfg.Control.Submit(project.ID, kind, "settings.restart", nil, false, requestedBy(r)); err != nil {
			s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "", controlFormError(err)))
			return
		}
		http.Redirect(w, r, redirect+"?queued="+r.PostFormValue("op"), http.StatusSeeOther)
	case "apply":
		snap, _ := s.latestDeviceSettings(project)
		if snap == nil {
			s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "", "Load the settings before applying changes."))
			return
		}
		if !snap.Target.EnvWritable {
			s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "", "The settings file is not writable by the agent."))
			return
		}
		values := submittedSettings(r, snap, deviceControlSkip(kind, snap))
		restart := strings.TrimSpace(r.PostFormValue("restart")) != ""
		if len(values) == 0 {
			if restart {
				if err := s.checkAction(project, "settings.restart"); err != nil {
					s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "", err.Error()))
					return
				}
				if _, err := s.cfg.Control.Submit(project.ID, kind, "settings.restart", nil, false, requestedBy(r)); err != nil {
					s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "", controlFormError(err)))
					return
				}
				http.Redirect(w, r, redirect+"?queued=settings.restart", http.StatusSeeOther)
				return
			}
			s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "Nothing changed.", ""))
			return
		}
		if err := s.checkAction(project, "settings.set"); err != nil {
			s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "", err.Error()))
			return
		}
		encoded, err := json.Marshal(values)
		if err != nil {
			s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "", "Could not encode the settings."))
			return
		}
		params := map[string]any{
			"values":  string(encoded),
			"restart": restart,
		}
		if _, err := s.cfg.Control.Submit(project.ID, kind, "settings.set", params, false, requestedBy(r)); err != nil {
			s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "", controlFormError(err)))
			return
		}
		http.Redirect(w, r, redirect+"?queued=settings.set", http.StatusSeeOther)
	default:
		s.render(w, "device_settings", s.deviceSettingsPageData(w, r, project, "", "Unknown settings operation."))
	}
}
