package web

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"time"

	alertstore "github.com/hutchx86/diy-orchestrator/internal/alerts"
	"github.com/hutchx86/diy-orchestrator/internal/authn"
	"github.com/hutchx86/diy-orchestrator/internal/oidcauth"
	"github.com/hutchx86/diy-orchestrator/internal/store"
)

type alertView struct {
	ID            string
	ProjectID     string
	ProjectName   string
	Kind          string
	Severity      string
	SeverityClass string
	Title         string
	Detail        string
	FirstSeen     string
	LastSeen      string
	Status        string
	StatusClass   string
	Active        bool
	Dismissed     bool
	Resolved      bool
	ProjectExists bool
}

type alertsData struct {
	baseData
	Alerts         []alertView
	ActiveCount    int
	DismissedCount int
	ResolvedCount  int
}

// syncAlerts always evaluates the whole store. The page may pass a filtered
// project list, but resolving only that subset would hide alerts for projects
// the viewer cannot see from the administrators.
func (s *Server) syncAlerts(_ []store.ProjectView) {
	if s.cfg.Alerts == nil {
		return
	}
	if err := s.cfg.Alerts.Sync(buildAlerts(s.loadedProjects(s.cfg.Store.Snapshot()), s.now(), s.cfg.StaleAfter)); err != nil {
		log.Printf("web: sync alerts: %v", err)
	}
}

// loadedProjects drops projects whose integration is not loaded. Alerts for
// them are resolved by the next Sync.
func (s *Server) loadedProjects(projects []store.ProjectView) []store.ProjectView {
	out := make([]store.ProjectView, 0, len(projects))
	for _, project := range projects {
		if s.integrationDisabled(projectKind(project)) {
			continue
		}
		out = append(out, project)
	}
	return out
}

func (s *Server) handleAlerts(w http.ResponseWriter, r *http.Request) {
	s.syncAlerts(s.cfg.Store.Snapshot())
	base := s.newBase(w, r, "Alerts", "Active issues and their acknowledgement history.", "alerts")
	data := alertsData{baseData: base}
	if s.cfg.Alerts == nil {
		s.render(w, "alerts", data)
		return
	}
	for _, a := range s.cfg.Alerts.List() {
		if a.Kind != "" && s.integrationDisabled(a.Kind) {
			continue
		}
		// A regular user sees only alerts for projects they can read. Global
		// alerts stay with administrators.
		if !s.isAdmin(r) {
			if a.ProjectID == "" || !s.canViewProjectID(r, a.ProjectID) {
				continue
			}
		}
		active := a.ResolvedAt == nil && a.DismissedAt == nil
		status := "active"
		class := "ok"
		switch {
		case a.DismissedAt != nil:
			status, class = "dismissed", "warn"
			data.DismissedCount++
		case a.ResolvedAt != nil:
			status, class = "resolved", "muted"
			data.ResolvedCount++
		default:
			class = "warn"
			data.ActiveCount++
		}
		_, projectExists := s.cfg.Store.Get(a.ProjectID)
		data.Alerts = append(data.Alerts, alertView{
			ID: a.ID, ProjectID: a.ProjectID, ProjectName: a.ProjectName, Kind: a.Kind,
			Severity: a.Severity, SeverityClass: severityClass(a.Severity),
			Title: a.Title, Detail: a.Detail,
			FirstSeen: a.FirstSeen.Local().Format("2006-01-02 15:04:05"),
			LastSeen:  a.LastSeen.Local().Format("2006-01-02 15:04:05"),
			Status:    status, StatusClass: class, Active: active,
			Dismissed: a.DismissedAt != nil, Resolved: a.ResolvedAt != nil,
			ProjectExists: projectExists,
		})
	}
	s.render(w, "alerts", data)
}

func (s *Server) handleDismissAlert(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Alerts == nil {
		http.Error(w, "alerts are not configured", http.StatusServiceUnavailable)
		return
	}
	if !s.isAdmin(r) {
		allowed := false
		for _, a := range s.cfg.Alerts.List() {
			if a.ID != r.PathValue("id") {
				continue
			}
			if a.ProjectID != "" {
				if project, ok := s.cfg.Store.Get(a.ProjectID); ok && s.canAccessProject(r, project, store.AccessEdit) {
					allowed = true
				}
			}
			break
		}
		if !allowed {
			http.NotFound(w, r)
			return
		}
	}
	if err := s.cfg.Alerts.DismissBy(r.PathValue("id"), requestActor(r)); err != nil {
		if err == alertstore.ErrNotFound {
			http.NotFound(w, r)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/alerts", http.StatusSeeOther)
}

func severityClass(sev string) string {
	switch sev {
	case "error":
		return "bad"
	case "warn":
		return "warn"
	default:
		return "ok"
	}
}

func buildAlerts(projects []store.ProjectView, now time.Time, staleAfter time.Duration) []alertstore.Input {
	out := make([]alertstore.Input, 0)
	add := func(p store.ProjectView, key, severity, title, detail string) {
		name := p.Name
		if name == "" {
			name = p.ID
		}
		out = append(out, alertstore.Input{
			ID: alertID(p.ID, key), ProjectID: p.ID, ProjectName: name, Kind: projectKind(p),
			Key: key, Severity: severity, Title: title, Detail: detail,
		})
	}
	for _, p := range projects {
		if p.LastReportAt == nil {
			add(p, "stale", "warn", "No report yet", "This deployment has not reported.")
		} else if age := now.Sub(*p.LastReportAt); age > staleAfter {
			add(p, "stale", "warn", "Report stale", fmt.Sprintf("Last report was %s ago.", shortDuration(age)))
		}
		d := p.Report
		if d == nil {
			continue
		}
		if h := d.Instance.Health; h != "" && h != "ok" {
			sev := "warn"
			if h == "error" {
				sev = "error"
			}
			add(p, "health", sev, "Instance health: "+h, "The reported instance health is "+h+".")
		}
		for _, st := range d.States {
			if st.Severity != "warn" && st.Severity != "error" {
				continue
			}
			label := st.Label
			if label == "" {
				label = st.Key
			}
			add(p, "state:"+st.Key, st.Severity, label, fmt.Sprintf("%s: %v", label, st.Value))
		}
		if o := p.LastOutage; o != nil {
			end := o.End
			if end.IsZero() {
				end = now
			}
			detail := fmt.Sprintf("Reports could not reach the orchestrator from %s to %s (%s, %d failed attempts).",
				o.Start.Local().Format("2006-01-02 15:04:05"),
				end.Local().Format("2006-01-02 15:04:05"),
				shortDuration(end.Sub(o.Start)), o.Failures)
			if o.LastError != "" {
				detail += " Last error: " + o.LastError
			}
			add(p, "outage:"+o.Start.UTC().Format(time.RFC3339Nano), "warn", "Report outage", detail)
		}
		for _, ent := range d.Entities {
			if ent.Health == "error" {
				label := ent.Name
				if label == "" {
					label = ent.ID
				}
				add(p, "entity:"+ent.ID+":health", "error", label+" health error", "Entity "+ent.ID+" reports an error.")
			}
			for _, st := range ent.States {
				if st.Severity != "warn" && st.Severity != "error" {
					continue
				}
				label := st.Label
				if label == "" {
					label = st.Key
				}
				add(p, "entity:"+ent.ID+":state:"+st.Key, st.Severity,
					label, fmt.Sprintf("%s: %v", label, st.Value))
			}
		}
	}
	return out
}

func alertID(projectID, key string) string {
	sum := sha256.Sum256([]byte(projectID + "\x00" + key))
	return projectID + "-" + hex.EncodeToString(sum[:8])
}

func requestActor(r *http.Request) string {
	if p, ok := authn.PrincipalFromContext(r.Context()); ok {
		if p.User.Email != "" {
			return p.User.Email
		}
		if p.User.Username != "" {
			return p.User.Username
		}
	}
	if sess, ok := oidcauth.SessionFromContext(r.Context()); ok {
		if sess.Email != "" {
			return sess.Email
		}
		if sess.Subject != "" {
			return sess.Subject
		}
	}
	return "unknown"
}
