package web

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hutchx86/diy-orchestrator/internal/apikey"
	"github.com/hutchx86/diy-orchestrator/internal/control"
	"github.com/hutchx86/diy-orchestrator/internal/store"
)

func (s *Server) handleFleet(w http.ResponseWriter, r *http.Request) {
	projects := s.accessibleProjects(r, s.visibleDeploymentProjects(s.cfg.Store.Snapshot()))
	devices, healthy, degraded, _ := s.buildDevices(projects)
	base := s.newBase(w, r, "Fleet overview", fmt.Sprintf("%d deployments enrolled", len(projects)), "fleet")
	base.DevicesCount = s.visibleDeploymentCount(r)
	s.render(w, "fleet", fleetData{
		baseData:      base,
		HealthyCount:  healthy,
		DegradedCount: degraded,
		Devices:       devices,
	})
}

func (s *Server) handleAddKeyForm(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.renderDeploymentError(w, r, "Could not read the form.")
		return
	}
	ttl := time.Duration(0)
	if raw := strings.TrimSpace(r.PostFormValue("ttl_days")); raw != "" {
		days, err := strconv.Atoi(raw)
		if err != nil || days < 1 || days > 365 {
			s.renderDeploymentError(w, r, "Key lifetime must be between 1 and 365 days.")
			return
		}
		ttl = time.Duration(days) * 24 * time.Hour
	}
	scopes := []string{apikey.ScopeReport}
	if r.PostFormValue("scope") == "control" {
		scopes = []string{apikey.ScopeControl}
	}
	project, key, err := s.cfg.Store.AddKey(r.PathValue("id"), r.PostFormValue("name"), scopes, ttl)
	if err != nil {
		s.renderDeploymentError(w, r, formError(err))
		return
	}
	action := "Key issued"
	if scopes[0] == apikey.ScopeControl {
		action = "Control key issued"
	}
	s.finishKey(w, r, oneTimeItem{
		Action:      action,
		ProjectID:   project.ID,
		ProjectName: project.Name,
		Kind:        project.Kind,
		Endpoint:    s.reportEndpoint(r),
		APIKey:      key,
	})
}

func (s *Server) handleRevokeKeyForm(w http.ResponseWriter, r *http.Request) {
	if err := s.cfg.Store.RevokeKey(r.PathValue("id"), r.PathValue("keyID")); err != nil {
		s.renderDeploymentError(w, r, formError(err))
		return
	}
	http.Redirect(w, r, "/deployments/"+r.PathValue("id"), http.StatusSeeOther)
}

func (s *Server) handleDeleteKeyForm(w http.ResponseWriter, r *http.Request) {
	if err := s.cfg.Store.DeleteKey(r.PathValue("id"), r.PathValue("keyID")); err != nil {
		s.renderDeploymentError(w, r, formError(err))
		return
	}
	http.Redirect(w, r, "/deployments/"+r.PathValue("id"), http.StatusSeeOther)
}

func (s *Server) handleDeleteDeployment(w http.ResponseWriter, r *http.Request) {
	project, ok := s.cfg.Store.Get(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.PostFormValue("confirm") != "1" || r.PostFormValue("confirm_text") != "Delete" {
		s.render(w, "deployment", s.deploymentPageData(w, r, project, "",
			"Type Delete before deleting this deployment."))
		return
	}
	if project.HostInstall != nil {
		s.render(w, "deployment", s.deploymentPageData(w, r, project, "",
			"Uninstall this deployment from its host before deleting it."))
		return
	}
	if err := s.cfg.Store.DeleteProject(project.ID); err != nil {
		s.renderDeploymentError(w, r, formError(err))
		return
	}
	s.cfg.Control.DeleteProject(project.ID)
	s.invalidateProtect(project.ID)
	http.Redirect(w, r, "/deployments", http.StatusSeeOther)
}

type resultRevealData struct {
	baseData
	Action      string
	ProjectName string
	Result      string
}

func (s *Server) handleRevealResult(w http.ResponseWriter, r *http.Request) {
	project, ok := s.cfg.Store.Get(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	commandID := r.PathValue("cmdID")
	cmd, ok := s.cfg.Control.Get(project.ID, commandID)
	if !ok {
		http.NotFound(w, r)
		return
	}
	result, err := s.cfg.Control.RevealResult(project.ID, commandID)
	if err != nil {
		s.render(w, "deployment", s.deploymentPageData(w, r, project, "", revealError(err)))
		return
	}
	token, err := s.oneTime.stash(oneTimeItem{
		Action:      "Secret result: " + cmd.Action,
		ProjectID:   project.ID,
		Actor:       s.actorID(r),
		ProjectName: project.Name,
		ResultJSON:  jsonText(result),
	})
	if err != nil {
		http.Error(w, "could not prepare the result page", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/deployments/results/"+token, http.StatusSeeOther)
}

type revealData struct {
	baseData
	Heading   string
	Message   string
	ActionURL string
}

func (s *Server) handleResultConfirm(w http.ResponseWriter, r *http.Request) {
	base := s.newBase(w, r, "Reveal result", "This link can be used once.", "deployments")
	base.BackURL = "/deployments"
	s.render(w, "reveal", revealData{
		baseData:  base,
		Heading:   "Reveal command result",
		Message:   "The secret result is shown once. Opening the link again will not reveal it.",
		ActionURL: "/deployments/results/" + r.PathValue("token") + "/reveal",
	})
}

func (s *Server) handleResultPage(w http.ResponseWriter, r *http.Request) {
	item, ok := s.oneTime.take(r.PathValue("token"), s.actorID(r))
	if !ok || !s.tokenProjectVisible(r, item.ProjectID) {
		s.render(w, "deployments", s.deploymentsData(w, r, s.cfg.Store.Snapshot(),
			"This result was already shown or the link expired. Run the action again for a new one."))
		return
	}
	projects := s.cfg.Store.Snapshot()
	s.buildDevices(projects)
	base := s.newBase(w, r, item.Action, item.ProjectName, "deployments")
	base.BackURL = "/deployments"
	base.DevicesCount = s.visibleDeploymentCount(r)
	s.render(w, "result_reveal", resultRevealData{
		baseData:    base,
		Action:      item.Action,
		ProjectName: item.ProjectName,
		Result:      item.ResultJSON,
	})
}

func revealError(err error) string {
	switch {
	case errors.Is(err, control.ErrAlreadyRevealed):
		return "This result was already revealed. Run the action again to generate a new one."
	case errors.Is(err, control.ErrNoSecretResult):
		return "This result has no secret to reveal."
	default:
		return "Could not reveal the result."
	}
}

// renderDeploymentError keeps key form errors on the deployment page, where
// the key controls live.
func (s *Server) renderDeploymentError(w http.ResponseWriter, r *http.Request, msg string) {
	project, ok := s.cfg.Store.Get(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.render(w, "deployment", s.deploymentPageData(w, r, project, "", msg))
}

func (s *Server) handleCreatedConfirm(w http.ResponseWriter, r *http.Request) {
	base := s.newBase(w, r, "Reveal keys", "This link can be used once.", "deployments")
	base.BackURL = "/deployments"
	s.render(w, "reveal", revealData{
		baseData:  base,
		Heading:   "Reveal deployment keys",
		Message:   "The report and control keys are shown once. Opening the link again will not reveal them.",
		ActionURL: "/deployments/created/" + r.PathValue("token") + "/reveal",
	})
}

func (s *Server) handleCreated(w http.ResponseWriter, r *http.Request) {
	item, ok := s.oneTime.take(r.PathValue("token"), s.actorID(r))
	if !ok || !s.tokenProjectVisible(r, item.ProjectID) {
		s.render(w, "deployments", s.deploymentsData(w, r, s.cfg.Store.Snapshot(),
			"This key link expired or was already used. Issue a new key."))
		return
	}
	projects := s.cfg.Store.Snapshot()
	s.buildDevices(projects)
	base := s.newBase(w, r, item.Action, item.ProjectName, "deployments")
	base.BackURL = "/deployments"
	base.DevicesCount = s.visibleDeploymentCount(r)
	tokenExpires := ""
	if !item.TokenExpires.IsZero() {
		tokenExpires = item.TokenExpires.Format("2006-01-02 15:04 MST")
	}
	s.render(w, "created", createdData{
		baseData:     base,
		Action:       item.Action,
		ProjectName:  item.ProjectName,
		Kind:         item.Kind,
		Endpoint:     item.Endpoint,
		APIKey:       item.APIKey,
		ControlKey:   item.ControlKey,
		Mode:         item.Mode,
		Command:      item.Command,
		GuideURL:     item.GuideURL,
		Console:      item.Console,
		InstanceName: item.InstanceName,
		TokenExpires: tokenExpires,
	})
}

func (s *Server) finishKey(w http.ResponseWriter, r *http.Request, item oneTimeItem) {
	if item.Actor == "" {
		item.Actor = s.actorID(r)
	}
	token, err := s.oneTime.stash(item)
	if err != nil {
		http.Error(w, "could not prepare the key page", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/deployments/created/"+token, http.StatusSeeOther)
}

func (s *Server) render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := s.tmpl.ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}

func formError(err error) string {
	switch {
	case errors.Is(err, store.ErrInvalid):
		return "Check the name and type: " + err.Error()
	case errors.Is(err, store.ErrTooManyKeys):
		return "This deployment already has the maximum number of active keys."
	case errors.Is(err, store.ErrNotFound):
		return "Deployment or key not found."
	default:
		return "The operation failed. Check the daemon log."
	}
}

// tokenProjectVisible keeps a one-time result or key bound to a project the
// actor can still see. An empty ProjectID is an older/global item.
func (s *Server) tokenProjectVisible(r *http.Request, projectID string) bool {
	if projectID == "" {
		return true
	}
	project, ok := s.cfg.Store.Get(projectID)
	if !ok || s.integrationDisabled(projectKind(project)) {
		return false
	}
	return s.canAccessProject(r, project, store.AccessView)
}
