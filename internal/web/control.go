package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hutchx86/diy-orchestrator/integrations"
	"github.com/hutchx86/diy-orchestrator/internal/apikey"
	"github.com/hutchx86/diy-orchestrator/internal/authn"
	"github.com/hutchx86/diy-orchestrator/internal/control"
	"github.com/hutchx86/diy-orchestrator/internal/oidcauth"
	"github.com/hutchx86/diy-orchestrator/internal/store"
)

var (
	errNoCapabilities    = errors.New("the agent has not advertised control capabilities")
	errUnsupportedAction = errors.New("the agent does not advertise this action")
)

// maxCommandWait stays below the HTTP server's 30 second write timeout.
const maxCommandWait = 25 * time.Second

func commandWait(raw string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	wait, err := time.ParseDuration(raw)
	if err != nil {
		seconds, secondsErr := strconv.Atoi(raw)
		if secondsErr != nil {
			return 0, fmt.Errorf("wait must be a duration or number of seconds")
		}
		wait = time.Duration(seconds) * time.Second
	}
	if wait < 0 {
		return 0, fmt.Errorf("wait must not be negative")
	}
	if wait > maxCommandWait {
		wait = maxCommandWait
	}
	return wait, nil
}

func (s *Server) handleCommandNext(w http.ResponseWriter, r *http.Request) {
	token, ok := bearerToken(r)
	if !ok {
		s.auditAuthFailure(r, "command_unauthorized", map[string]any{
			"remote": remoteHost(r), "key_id": "",
		})
		writeUnauthorized(w)
		return
	}
	now := s.now()
	project, key, err := s.cfg.Store.Authenticate(token, now, apikey.ScopeControl)
	if err != nil {
		id, _, _ := apikey.Parse(token)
		s.auditAuthFailure(r, "command_unauthorized", map[string]any{
			"remote": remoteHost(r), "key_id": id,
		})
		writeUnauthorized(w)
		return
	}
	kind := projectKind(project)
	if kind == "" {
		writeJSONError(w, http.StatusConflict, "no_kind", "the project has not reported a kind yet")
		return
	}
	if problem := s.integrationProblem(kind); problem != nil {
		problem.write(w)
		return
	}
	s.cfg.Store.MaybeRenewExpiry(project.ID, key.ID, now)
	wait, err := commandWait(r.URL.Query().Get("wait"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_wait", err.Error())
		return
	}
	if wait <= 0 {
		cmd, ok := s.cfg.Control.Next(project.ID)
		if !ok {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"command": cmd})
		return
	}
	deadline := time.Now().Add(wait)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		ready, err := s.cfg.Control.WaitReady(r.Context(), project.ID, remaining)
		if err != nil {
			if errors.Is(err, control.ErrTooManyWaiters) {
				w.Header().Set("Retry-After", "1")
				writeJSONError(w, http.StatusTooManyRequests, "too_many_waiters",
					"too many open command waits for this project")
				return
			}
			writeJSONError(w, http.StatusInternalServerError, "wait_failed", err.Error())
			return
		}
		if !ready {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// Re-check the key and project before claiming so a revocation or
		// integration change during the wait cannot receive a command.
		now := s.now()
		freshProject, _, authErr := s.cfg.Store.Authenticate(token, now, apikey.ScopeControl)
		if authErr != nil {
			id, _, _ := apikey.Parse(token)
			s.auditAuthFailure(r, "command_unauthorized", map[string]any{
				"remote": remoteHost(r), "key_id": id,
			})
			writeUnauthorized(w)
			return
		}
		freshKind := projectKind(freshProject)
		if freshKind == "" {
			writeJSONError(w, http.StatusConflict, "no_kind", "the project has not reported a kind yet")
			return
		}
		if problem := s.integrationProblem(freshKind); problem != nil {
			problem.write(w)
			return
		}
		cmd, ok := s.cfg.Control.Next(freshProject.ID)
		if !ok {
			continue
		}
		writeJSON(w, http.StatusOK, map[string]any{"command": cmd})
		return
	}
}

type commandResultRequest struct {
	Status string         `json:"status"`
	Result map[string]any `json:"result"`
	Error  string         `json:"error"`
}

func (s *Server) handleCommandResult(w http.ResponseWriter, r *http.Request) {
	token, ok := bearerToken(r)
	if !ok {
		s.auditAuthFailure(r, "command_unauthorized", map[string]any{
			"remote": remoteHost(r), "key_id": "",
		})
		writeUnauthorized(w)
		return
	}
	now := s.now()
	project, key, err := s.cfg.Store.Authenticate(token, now, apikey.ScopeControl)
	if err != nil {
		id, _, _ := apikey.Parse(token)
		s.auditAuthFailure(r, "command_unauthorized", map[string]any{
			"remote": remoteHost(r), "key_id": id,
		})
		writeUnauthorized(w)
		return
	}
	kind := projectKind(project)
	if kind == "" {
		writeJSONError(w, http.StatusConflict, "no_kind", "the project has not reported a kind yet")
		return
	}
	if problem := s.integrationProblem(kind); problem != nil {
		problem.write(w)
		return
	}
	var req commandResultRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	cmd, err := s.cfg.Control.Result(project.ID, r.PathValue("id"), req.Status, req.Result, req.Error)
	if err != nil {
		writeControlError(w, err)
		return
	}
	s.cfg.Store.MaybeRenewExpiry(project.ID, key.ID, now)
	success := cmd.Status == control.StatusSucceeded
	s.finishRetryKeys(cmd.ID, success)
	if success && cmd.Action == "host.undeploy" {
		if projectID, _ := cmd.Params["project_id"].(string); projectID != "" {
			if err := s.cfg.Store.SetHostInstall(projectID, nil); err != nil && !errors.Is(err, store.ErrNotFound) {
				log.Printf("web: clear host install for %s: %v", projectID, err)
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"command": cmd})
}

func (s *Server) handleListCommands(w http.ResponseWriter, r *http.Request) {
	project, ok := s.cfg.Store.Get(r.PathValue("id"))
	if !ok {
		writeJSONError(w, http.StatusNotFound, "not_found", "project not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"schema":   "diy.orchestrator.commands/v1",
		"commands": s.cfg.Control.List(project.ID, 50),
	})
}

type createCommandRequest struct {
	Action  string         `json:"action"`
	Params  map[string]any `json:"params"`
	Confirm bool           `json:"confirm"`
}

func (s *Server) handleCreateCommand(w http.ResponseWriter, r *http.Request) {
	project, ok := s.cfg.Store.Get(r.PathValue("id"))
	if !ok {
		writeJSONError(w, http.StatusNotFound, "not_found", "project not found")
		return
	}
	kind := projectKind(project)
	if kind == "" {
		writeJSONError(w, http.StatusConflict, "no_kind", "the project has not reported a kind yet")
		return
	}
	if problem := s.integrationProblem(kind); problem != nil {
		problem.write(w)
		return
	}
	var req createCommandRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if err := s.checkAction(project, req.Action); err != nil {
		writeJSONError(w, http.StatusConflict, "unsupported_action", err.Error())
		return
	}
	if err := s.checkCommandPreconditions(project, req.Action, req.Params); err != nil {
		writeJSONError(w, http.StatusBadRequest, "precondition_failed", err.Error())
		return
	}
	cmd, err := s.cfg.Control.Submit(project.ID, kind, req.Action, req.Params, req.Confirm, requestedBy(r))
	if err != nil {
		writeControlError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"command": cmd})
}

func (s *Server) handleCancelCommand(w http.ResponseWriter, r *http.Request) {
	project, ok := s.cfg.Store.Get(r.PathValue("id"))
	if !ok {
		writeJSONError(w, http.StatusNotFound, "not_found", "project not found")
		return
	}
	cmd, err := s.cfg.Control.Cancel(project.ID, r.PathValue("cmdID"))
	if err != nil {
		writeControlError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"command": cmd})
}

type deploymentPage struct {
	baseData
	Project          store.ProjectView
	Kind             string
	KindClass        string
	HostID           string
	HostName         string
	Hosts            []hostOption
	CanReassign      bool
	Endpoint         string
	LastReport       string
	Capabilities     []string
	HasCaps          bool
	EntityLabel      string
	EntityCount      int
	ControlKeys      int
	SiteFirst        bool
	Sites            []integrations.Site
	IsHub            bool
	HubName          string
	AddSite          bool
	CameraFirst      bool
	Cameras          []integrations.Camera
	CamerasConnected int
	Protect          protectView
	ShowProtectHint  bool
	AddInstance      bool
	SettingsParity   bool
	Models           *modelEditorView
	ManageTitle      string
	Groups           []actionGroup
	Usage            []usageView
	Panels           []integrations.Panel
	Inference        *integrations.Inference
	Keys             []keyRow
	Commands         []commandView
	Outage           *outageView
	Notice           string
	Error            string
	CanEdit          bool
	CanDecommission  bool
	CanDeploy        bool
	CanManageAccess  bool
	AccessRows       []accessRow
	AccessGroups     []authn.Group
	AccessUsers      []authn.UserView
}

type actionGroup struct {
	Name    string
	Summary string
	Count   int
	Actions []actionView
}

type actionPage struct {
	baseData
	Project store.ProjectView
	Action  actionView
	CanEdit bool
	Error   string
}

type actionView struct {
	Name         string
	Label        string
	Description  string
	Verb         string
	Destructive  bool
	Interruptive bool
	Blocked      string
	SubmitLabel  string
	SiteID       string
	SiteName     string
	Fields       []fieldView
}

type fieldView struct {
	Name          string
	Label         string
	Type          string
	Required      bool
	Help          string
	ConfirmSource string
	Options       []fieldOption
}

type fieldOption struct {
	Value string
	Label string
}

type commandView struct {
	ID              string
	Action          string
	Status          string
	StatusClass     string
	Created         string
	Completed       string
	Error           string
	Params          string
	Result          string
	CanCancel       bool
	HasSecretResult bool
	ResultRevealed  bool
}

func (s *Server) commandViews(projectID string, limit int) []commandView {
	commands := make([]commandView, 0)
	for _, c := range s.cfg.Control.List(projectID, limit) {
		commands = append(commands, commandView{
			ID:              c.ID,
			Action:          c.Action,
			Status:          string(c.Status),
			StatusClass:     commandStatusClass(c.Status),
			Created:         c.CreatedAt.Format("2006-01-02 15:04:05"),
			Completed:       formatOptionalTime(c.CompletedAt),
			Error:           c.Error,
			Params:          jsonText(c.Params),
			Result:          jsonText(c.Result),
			CanCancel:       c.Status == control.StatusPending,
			HasSecretResult: c.HasSecretResult,
			ResultRevealed:  c.ResultRevealed,
		})
	}
	return commands
}

func (s *Server) handleDeployment(w http.ResponseWriter, r *http.Request) {
	project, ok := s.cfg.Store.Get(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if isHostProject(project) {
		http.Redirect(w, r, "/hosts/"+project.ID, http.StatusSeeOther)
		return
	}
	notice := r.URL.Query().Get("notice")
	if q := r.URL.Query().Get("queued"); q != "" {
		notice = "Command queued: " + q
	}
	s.render(w, "deployment", s.deploymentPageData(w, r, project, notice, r.URL.Query().Get("error")))
}

func (s *Server) handleAssignDeploymentHost(w http.ResponseWriter, r *http.Request) {
	project, ok := s.cfg.Store.Get(r.PathValue("id"))
	if !ok || isHostProject(project) {
		http.NotFound(w, r)
		return
	}
	if !s.hostManagerEnabled() {
		http.NotFound(w, r)
		return
	}
	if project.HostInstall != nil {
		http.Error(w, "uninstall the host deployment before reassigning it", http.StatusConflict)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	hostID := strings.TrimSpace(r.PostFormValue("host_id"))
	if hostID != "" {
		host, ok := s.cfg.Store.Get(hostID)
		if !ok || !isHostProject(host) || !s.canDeployToHost(r, host) {
			http.Error(w, "host not found", http.StatusNotFound)
			return
		}
	}
	if err := s.cfg.Store.SetHost(project.ID, hostID); err != nil {
		http.Error(w, formError(err), http.StatusBadRequest)
		return
	}
	s.cfg.Store.Audit("host_assignment_changed", map[string]any{
		"project_id": project.ID, "host_id": hostID, "actor": requestActor(r),
	})
	http.Redirect(w, r, "/deployments/"+project.ID, http.StatusSeeOther)
}

func (s *Server) handleActionPage(w http.ResponseWriter, r *http.Request) {
	project, ok := s.cfg.Store.Get(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if isHostProject(project) {
		http.Redirect(w, r, "/hosts/"+project.ID, http.StatusSeeOther)
		return
	}
	action, ok := s.integrations.FindAction(projectKind(project), r.PathValue("action"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if action.Name == "instance.model" {
		http.Redirect(w, r, "/device-settings/"+project.ID, http.StatusSeeOther)
		return
	}
	if err := s.checkAction(project, action.Name); err != nil {
		s.render(w, "deployment", s.deploymentPageData(w, r, project, "", err.Error()))
		return
	}
	if siteID := r.URL.Query().Get("site_id"); siteID != "" {
		if _, ok := s.findSite(project, siteID); !ok {
			http.NotFound(w, r)
			return
		}
		if action.Name == "routes.set_enabled" {
			http.Redirect(w, r, "/deployments/"+project.ID+"/sites/"+siteID, http.StatusSeeOther)
			return
		}
	}
	s.render(w, "action", s.actionPageData(w, r, project, action, ""))
}

func (s *Server) actionPageData(w http.ResponseWriter, r *http.Request, project store.ProjectView, action control.Action, errMsg string) actionPage {
	av := s.buildActionView(project, action)
	if siteID := r.URL.Query().Get("site_id"); siteID != "" && siteScoped(action) {
		if site, ok := s.findSite(project, siteID); ok {
			av = applySitePreselect(av, site)
		}
	}
	snapshot := s.cfg.Store.Snapshot()
	s.buildDevices(snapshot)
	base := s.newBase(w, r, "Deployment control", project.Name, "deployments")
	base.BackURL = "/deployments/" + project.ID
	if av.SiteID != "" {
		base.BackURL = "/deployments/" + project.ID + "/sites/" + av.SiteID
	}
	base.DevicesCount = s.visibleDeploymentCount(r)
	principal, _ := s.principal(r)
	level, _ := projectGrant(project, principal)
	return actionPage{
		baseData: base,
		Project:  project,
		Action:   av,
		CanEdit:  accessRank(level) >= accessRank(store.AccessEdit),
		Error:    errMsg,
	}
}

func (s *Server) buildActionView(project store.ProjectView, action control.Action) actionView {
	av := actionView{
		Name:         action.Name,
		Label:        action.Label,
		Description:  action.Description,
		Verb:         actionVerb(action.Name),
		Destructive:  action.Destructive,
		Interruptive: action.Interruptive,
		SubmitLabel:  submitLabel(action.Name),
		Fields:       s.fieldsFor(project, action.Fields),
	}
	for _, f := range action.Fields {
		if f.OptionsFrom != "" && countEntities(project, f.OptionsFrom) == 0 {
			av.Blocked = fmt.Sprintf("No %s records are in the last report yet.", plural(f.OptionsFrom))
			break
		}
	}
	return av
}

func (s *Server) fieldsFor(project store.ProjectView, fields []control.Field) []fieldView {
	out := make([]fieldView, 0, len(fields))
	for _, f := range fields {
		fv := fieldView{
			Name:          f.Name,
			Label:         f.Label,
			Type:          f.Type,
			Required:      f.Required,
			Help:          f.Help,
			ConfirmSource: f.ConfirmSource,
		}
		if f.OptionsFrom != "" {
			if project.Report != nil {
				for _, e := range project.Report.Entities {
					if e.Kind == f.OptionsFrom {
						label := e.Name
						if label == "" {
							label = e.ID
						}
						fv.Options = append(fv.Options, fieldOption{Value: e.ID, Label: label})
					}
				}
			}
		} else {
			for _, o := range f.Options {
				fv.Options = append(fv.Options, fieldOption{Value: o, Label: o})
			}
		}
		out = append(out, fv)
	}
	return out
}

func submitLabel(action string) string {
	switch action {
	case "site.delete":
		return "Delete site"
	case "instance.destroy":
		return "Destroy instance"
	case "host.reboot":
		return "Reboot host"
	case "hub.apply":
		return "Apply hub config"
	case "settings.set_interval":
		return "Set interval"
	case "endpoint.set":
		return "Save endpoint"
	case "cert.pin":
		return "Pin certificate"
	case "site.sync":
		return "Sync now"
	case "orchestrator.retry":
		return "Retry now"
	case "site.config":
		return "Get config"
	case "host.deploy":
		return "Deploy"
	case "host.undeploy":
		return "Uninstall"
	}
	return "Queue action"
}

func actionVerb(action string) string {
	switch action {
	case "site.create":
		return "Add"
	case "site.update":
		return "Edit"
	case "site.delete":
		return "Delete"
	case "site.sync":
		return "Sync now"
	case "orchestrator.retry":
		return "Retry"
	case "site.config":
		return "View config"
	case "routes.set_enabled":
		return "Manage"
	case "endpoint.set":
		return "Change"
	case "cert.pin":
		return "Pin"
	case "fritzbox.add":
		return "Add"
	case "hub.apply":
		return "Apply"
	case "instance.create":
		return "Create"
	case "instance.restart":
		return "Restart"
	case "instance.model":
		return "Set"
	case "instance.destroy":
		return "Destroy"
	case "instance.list":
		return "View"
	case "host.reboot":
		return "Reboot"
	case "host.deploy":
		return "Deploy"
	case "host.undeploy":
		return "Uninstall"
	}
	return "Open"
}

func plural(s string) string {
	if s == "site" {
		return "sites"
	}
	return s + "s"
}

func (s *Server) deploymentPageData(w http.ResponseWriter, r *http.Request, project store.ProjectView, notice, errMsg string) deploymentPage {
	snapshot := s.cfg.Store.Snapshot()
	base := s.newBase(w, r, "Deployment control", project.Name, "deployments")
	base.BackURL = "/deployments"
	base.DevicesCount = s.visibleDeploymentCount(r)

	principal, _ := s.principal(r)
	level, canDeploy := projectGrant(project, principal)
	canEdit := accessRank(level) >= accessRank(store.AccessEdit)
	var accessRows []accessRow
	var accessGroups []authn.Group
	var accessUsers []authn.UserView
	if principal.Admin {
		accessRows = s.accessRows(project)
		if s.cfg.Auth != nil {
			accessGroups = s.cfg.Auth.Groups()
			accessUsers = s.cfg.Auth.Users()
		}
	}

	kind := projectKind(project)
	hostID, hostName := "", ""
	var hosts []hostOption
	if s.hostManagerEnabled() {
		hostID = project.HostID
		if project.HostID != "" {
			if host, ok := s.cfg.Store.Get(project.HostID); ok && isHostProject(host) {
				hostName = host.Name
			}
		}
		hosts = s.assignableHostOptions(r, snapshot)
	}
	var (
		sites        []integrations.Site
		siteFirst    bool
		cameras      []integrations.Camera
		cameraFirst  bool
		protectState protectView
		entityLabel  string
		entityCount  int
		panels       []integrations.Panel
		inference    *integrations.Inference
	)
	var pluginCalls sync.WaitGroup
	pluginCalls.Add(4)
	go func() {
		defer pluginCalls.Done()
		if provider, ok := s.integrations.Sites(kind); ok {
			siteFirst = true
			sites = provider.Sites(project)
		}
	}()
	go func() {
		defer pluginCalls.Done()
		provider, ok := s.integrations.Cameras(kind)
		if !ok {
			return
		}
		cameraFirst = true
		cameras = provider.Cameras(project)
		names, state := s.protectNames(project)
		provider.ApplyCameraNames(cameras, names)
		protectState = state
	}()
	go func() {
		defer pluginCalls.Done()
		entityLabel, entityCount = s.projectEntityMeta(kind, project)
	}()
	go func() {
		defer pluginCalls.Done()
		panels = s.buildPanels(project, kind)
		inference = s.buildInference(project)
	}()
	pluginCalls.Wait()
	spokes := make([]integrations.Site, 0, len(sites))
	isHub, hubName := false, ""
	for _, site := range sites {
		if site.Hub {
			isHub, hubName = true, site.Name
			continue
		}
		spokes = append(spokes, site)
	}
	showProtectHint := canEdit && cameraFirst && len(cameras) > 0 && !protectState.Configured &&
		!s.cfg.Store.ProtectHintDismissed(project.ID) && !protectHintMuted(r, project.ID)
	caps := capabilities(project)
	allowed := make(map[string]bool, len(caps))
	for _, c := range caps {
		allowed[c] = true
	}

	addSite := false
	addInstance := false
	// settings.get alone still gives a useful read-only device settings page.
	settingsParity := allowed["settings.get"]
	groupOrder := make([]string, 0)
	grouped := make(map[string][]actionView)
	for _, a := range s.integrations.Actions(kind) {
		if !allowed[a.Name] {
			continue
		}
		// Settings and the model switch have a rendered page of their own.
		if isDeviceSettingsAction(a.Name) || a.Name == "instance.model" {
			continue
		}
		if siteFirst && siteScoped(a) {
			continue
		}
		if canEdit && siteFirst && a.Name == "site.create" {
			addSite = true
			continue
		}
		if canEdit && cameraFirst && a.Name == "instance.create" {
			addInstance = true
		}
		av := s.buildActionView(project, a)
		group := a.Group
		if group == "" {
			group = "Actions"
		}
		if _, ok := grouped[group]; !ok {
			groupOrder = append(groupOrder, group)
		}
		grouped[group] = append(grouped[group], av)
	}
	groups := make([]actionGroup, 0, len(groupOrder))
	for _, name := range groupOrder {
		groups = append(groups, actionGroup{Name: name, Summary: s.integrations.GroupSummary(kind, name), Count: len(grouped[name]), Actions: grouped[name]})
	}

	commands := s.commandViews(project.ID, 50)

	last := "never"
	if project.LastReportAt != nil {
		last = shortDuration(s.now().Sub(*project.LastReportAt)) + " ago"
	}

	manageTitle := "Manage"
	if siteFirst {
		manageTitle = "Deployment settings"
	}

	return deploymentPage{
		baseData:         base,
		Project:          project,
		Kind:             kind,
		KindClass:        s.integrations.Class(kind),
		HostID:           hostID,
		HostName:         hostName,
		Hosts:            hosts,
		CanReassign:      project.HostInstall == nil && canEdit && canDeploy,
		Endpoint:         s.reportEndpoint(r),
		LastReport:       last,
		Capabilities:     caps,
		HasCaps:          len(caps) > 0,
		EntityLabel:      entityLabel,
		EntityCount:      entityCount,
		ControlKeys:      activeControlKeys(project, s.now()),
		SiteFirst:        siteFirst,
		Sites:            spokes,
		IsHub:            isHub,
		HubName:          hubName,
		AddSite:          addSite,
		CameraFirst:      cameraFirst,
		Cameras:          cameras,
		CamerasConnected: integrations.CamerasConnected(cameras),
		Protect:          protectState,
		ShowProtectHint:  showProtectHint,
		AddInstance:      addInstance,
		SettingsParity:   settingsParity,
		ManageTitle:      manageTitle,
		Groups:           groups,
		Usage:            s.buildUsage(project),
		Panels:           panels,
		Inference:        inference,
		Keys:             keyRows(project, s.now(), s.cfg.Store.KeyRenewWindow()),
		Commands:         commands,
		Outage:           s.activeOutageView(project, s.now()),
		Notice:           notice,
		Error:            errMsg,
		CanEdit:          canEdit,
		CanDecommission:  accessRank(level) >= accessRank(store.AccessDecommission),
		CanDeploy:        canEdit && canDeploy,
		CanManageAccess:  principal.Admin,
		Models: func() *modelEditorView {
			if len(modelSettingKeys[kind]) == 0 {
				return nil
			}
			return s.modelsEditor(r, project, kind, canEdit, "deployment", base.CSRF)
		}(),
		AccessRows:   accessRows,
		AccessGroups: accessGroups,
		AccessUsers:  accessUsers,
	}
}

func (s *Server) handleCreateCommandForm(w http.ResponseWriter, r *http.Request) {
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
		s.render(w, "deployment", s.deploymentPageData(w, r, project, "", "The project has not reported a kind yet."))
		return
	}
	if err := r.ParseForm(); err != nil {
		s.render(w, "deployment", s.deploymentPageData(w, r, project, "", "Could not read the form."))
		return
	}
	action, ok := s.integrations.FindAction(kind, r.PostFormValue("action"))
	if !ok {
		s.render(w, "deployment", s.deploymentPageData(w, r, project, "", "Unknown action."))
		return
	}
	if err := s.checkAction(project, action.Name); err != nil {
		s.render(w, "deployment", s.deploymentPageData(w, r, project, "", err.Error()))
		return
	}
	params := make(map[string]any, len(action.Fields))
	for _, f := range action.Fields {
		key := "param_" + f.Name
		if f.Type == "bool" {
			switch strings.ToLower(strings.TrimSpace(r.PostFormValue(key))) {
			case "", "false", "0", "off", "no":
				params[f.Name] = false
			default:
				params[f.Name] = true
			}
			continue
		}
		if v := strings.TrimSpace(r.PostFormValue(key)); v != "" {
			params[f.Name] = v
		}
	}
	confirm := r.PostFormValue("confirm") != ""
	if err := s.checkCommandPreconditions(project, action.Name, params); err != nil {
		s.render(w, "action", s.actionPageData(w, r, project, action, err.Error()))
		return
	}
	if _, err := s.cfg.Control.Submit(project.ID, kind, action.Name, params, confirm, requestedBy(r)); err != nil {
		s.render(w, "action", s.actionPageData(w, r, project, action, controlFormError(err)))
		return
	}
	target := "/deployments/" + project.ID
	if ret := strings.TrimSpace(r.PostFormValue("return")); strings.HasPrefix(ret, "/deployments/") && !strings.HasPrefix(ret, "//") {
		target = ret
	}
	sep := "?"
	if strings.Contains(target, "?") {
		sep = "&"
	}
	http.Redirect(w, r, target+sep+"queued="+url.QueryEscape(action.Name), http.StatusSeeOther)
}

func (s *Server) checkCommandPreconditions(project store.ProjectView, actionName string, params map[string]any) error {
	switch actionName {
	case "site.delete":
		siteID, _ := params["site_id"].(string)
		confirm, _ := params["confirm_name"].(string)
		if project.Report == nil {
			return errors.New("the hub has not reported any sites yet")
		}
		for _, e := range project.Report.Entities {
			if e.Kind == "site" && e.ID == siteID {
				name := e.Name
				if name == "" {
					name = e.ID
				}
				if strings.TrimSpace(confirm) != name {
					return fmt.Errorf("the confirmation must match the selected site name (%s)", name)
				}
				return nil
			}
		}
		return errors.New("the selected site is not in the hub's last report")
	case "host.deploy", "host.undeploy":
		// The host agent runs these as root. Accept only a deployment that
		// is assigned to this host, and install settings the forms accept.
		projectID, _ := params["project_id"].(string)
		target, ok := s.cfg.Store.Get(strings.TrimSpace(projectID))
		if !ok || target.HostID != project.ID {
			return errors.New("project_id must name a deployment assigned to this host")
		}
		if actionName == "host.undeploy" {
			return nil
		}
		text := func(key string) string {
			v, _ := params[key].(string)
			return strings.TrimSpace(v)
		}
		kind, instance, accel := text("kind"), text("instance_name"), text("accel")
		if kind != target.Kind {
			return errors.New("kind must match the deployment's kind")
		}
		if problem := s.integrationProblem(kind); problem != nil {
			return errors.New(problem.Message)
		}
		if instance == "" {
			instance = "main"
		}
		if accel == "" {
			accel = "auto"
		}
		install, ok := s.integrations.Install(kind)
		if !ok {
			return errors.New("unknown integration")
		}
		return validateQuickForm(install, text("console"), instance, text("parent_iface"), accel)
	case "instance.destroy":
		name, _ := params["name"].(string)
		confirm, _ := params["confirm_name"].(string)
		if strings.TrimSpace(confirm) != strings.TrimSpace(name) {
			return errors.New("the confirmation must match the instance name")
		}
	}
	return nil
}

func (s *Server) handleCancelCommandForm(w http.ResponseWriter, r *http.Request) {
	project, ok := s.cfg.Store.Get(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if _, err := s.cfg.Control.Cancel(project.ID, r.PathValue("cmdID")); err != nil {
		s.render(w, "deployment", s.deploymentPageData(w, r, project, "", controlFormError(err)))
		return
	}
	http.Redirect(w, r, "/deployments/"+project.ID, http.StatusSeeOther)
}

func (s *Server) checkAction(project store.ProjectView, action string) error {
	caps := capabilities(project)
	if len(caps) == 0 {
		return errNoCapabilities
	}
	for _, c := range caps {
		if c == action {
			return nil
		}
	}
	return fmt.Errorf("%w: %s", errUnsupportedAction, action)
}

func projectKind(p store.ProjectView) string {
	if p.Kind != "" {
		return strings.ToLower(p.Kind)
	}
	if p.Report != nil {
		return strings.ToLower(p.Report.Kind)
	}
	return ""
}

func capabilities(p store.ProjectView) []string {
	if p.Report == nil {
		return nil
	}
	return p.Report.Capabilities
}

func countEntities(p store.ProjectView, kind string) int {
	if p.Report == nil {
		return 0
	}
	n := 0
	for _, e := range p.Report.Entities {
		if e.Kind == kind {
			n++
		}
	}
	return n
}

// projectEntityMeta names the sub-entities that matter for the kind.
func (s *Server) projectEntityMeta(kind string, p store.ProjectView) (string, int) {
	if provider, ok := s.integrations.EntityMetaFor(kind); ok {
		return provider.EntityMeta(p)
	}
	if p.Report == nil {
		return "Entities", 0
	}
	return "Entities", len(p.Report.Entities)
}

func activeControlKeys(p store.ProjectView, now time.Time) int {
	n := 0
	for _, k := range p.Keys {
		if k.RevokedAt != nil {
			continue
		}
		if k.ExpiresAt != nil && !now.Before(*k.ExpiresAt) {
			continue
		}
		for _, scope := range k.Scopes {
			if scope == apikey.ScopeControl {
				n++
				break
			}
		}
	}
	return n
}

func requestedBy(r *http.Request) string {
	if sess, ok := oidcauth.SessionFromContext(r.Context()); ok {
		if sess.Email != "" {
			return sess.Email
		}
		return sess.Subject
	}
	return "dev"
}

func commandStatusClass(s control.Status) string {
	switch s {
	case control.StatusSucceeded:
		return "ok"
	case control.StatusFailed, control.StatusExpired:
		return "bad"
	case control.StatusPending, control.StatusDelivered:
		return "warn"
	}
	return "muted"
}

func formatOptionalTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format("15:04:05")
}

func jsonText(v any) string {
	if v == nil {
		return ""
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return ""
	}
	const max = 12000
	if len(b) > max {
		return string(b[:max]) + "\n... (truncated)"
	}
	return string(b)
}

func writeControlError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, control.ErrInvalidAction):
		writeJSONError(w, http.StatusBadRequest, "unknown_action", err.Error())
	case errors.Is(err, control.ErrInvalidParams):
		writeJSONError(w, http.StatusBadRequest, "invalid_params", err.Error())
	case errors.Is(err, control.ErrConfirmation):
		writeJSONError(w, http.StatusBadRequest, "confirmation_required", "destructive actions require confirm:true")
	case errors.Is(err, control.ErrQueueFull):
		writeJSONError(w, http.StatusTooManyRequests, "queue_full", "the project command queue is full")
	case errors.Is(err, control.ErrNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", "command not found")
	case errors.Is(err, control.ErrNotDelivered):
		writeJSONError(w, http.StatusConflict, "not_delivered", "the command has not been delivered")
	case errors.Is(err, control.ErrInFlight):
		writeJSONError(w, http.StatusConflict, "in_flight", "the command is already in flight")
	case errors.Is(err, control.ErrInvalidStatus):
		writeJSONError(w, http.StatusBadRequest, "invalid_status", "status must be succeeded or failed")
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal", "control operation failed")
	}
}

func controlFormError(err error) string {
	switch {
	case errors.Is(err, control.ErrConfirmation):
		return "Tick the confirmation box for a destructive action."
	case errors.Is(err, control.ErrInvalidAction):
		return "That action is not available for this kind."
	case errors.Is(err, control.ErrInvalidParams):
		return "Check the fields: " + err.Error()
	case errors.Is(err, control.ErrQueueFull):
		return "The queue is full. Wait for the pending commands to finish."
	case errors.Is(err, errNoCapabilities):
		return "The agent has not advertised control capabilities. Update it and let it report first."
	case errors.Is(err, errUnsupportedAction):
		return "The agent does not advertise this action."
	default:
		return "The command could not be queued. Check the daemon log."
	}
}
