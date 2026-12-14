package web

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/hutchx86/diy-orchestrator/integrations"
	"github.com/hutchx86/diy-orchestrator/integrations/spec"
	"github.com/hutchx86/diy-orchestrator/internal/authn"
	"github.com/hutchx86/diy-orchestrator/internal/buildinfo"
	"github.com/hutchx86/diy-orchestrator/internal/integrationprefs"
	"github.com/hutchx86/diy-orchestrator/internal/store"
)

type settingsData struct {
	baseData
	Auth           authn.Status
	AuthConfigured bool
	Notice         string
	Error          string
	Version        string
	IntegrationDir string
	Integrations   []integrationSettingView
	BlockedCount   int
	RetentionHours int
	DatabaseBytes  int64
	DatabaseSize   string
	SampleCount    int64
	DatabaseError  string
}

type integrationSettingView struct {
	Kind          string
	Name          string
	Mark          string
	Class         string
	Summary       string
	Requirements  string
	Type          string
	Category      string
	CategoryLabel string
	Enabled       bool
	Blocked       string
}

func integrationCategoryLabel(category string) string {
	category = strings.ToLower(strings.TrimSpace(category))
	switch category {
	case "ai":
		return "AI"
	case "network":
		return "Network"
	case "communication":
		return "Communication"
	case "management":
		return "Management"
	case "example":
		return "Example"
	case "", "other":
		return "Other"
	default:
		return strings.ToUpper(category[:1]) + category[1:]
	}
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	base := s.newBase(w, r, "Settings", "Integrations, administrator access, OIDC and local login.", "settings")
	data := settingsData{
		baseData:       base,
		Notice:         r.URL.Query().Get("notice"),
		Error:          r.URL.Query().Get("error"),
		Version:        buildinfo.Version,
		IntegrationDir: s.cfg.IntegrationDir,
	}
	if s.cfg.Auth != nil {
		data.Auth = s.cfg.Auth.Status()
		data.AuthConfigured = true
	}
	data.RetentionHours = int((s.cfg.Store.SampleRetention() + time.Hour - 1) / time.Hour)
	bytes, rows, err := s.cfg.Store.DatabaseStats()
	data.DatabaseBytes = bytes
	switch {
	case errors.Is(err, store.ErrMaintenance):
		data.DatabaseError = "Database maintenance is running; the sample count is unavailable."
	case err != nil:
		data.DatabaseError = err.Error()
	default:
		data.DatabaseSize = humanBytes(bytes)
		data.SampleCount = rows
	}
	for _, status := range s.integrations.Status() {
		kind := status.Metadata.Kind
		label := "deployment"
		if status.Metadata.Hidden {
			label = "module"
		}
		view := integrationSettingView{
			Kind:          kind,
			Name:          status.Metadata.Name,
			Mark:          status.Metadata.Mark,
			Class:         status.Metadata.Class,
			Summary:       status.Metadata.Summary,
			Requirements:  status.Metadata.Requirements,
			Type:          label,
			Category:      status.Metadata.Category,
			CategoryLabel: integrationCategoryLabel(status.Metadata.Category),
			Enabled:       status.Enabled,
			Blocked:       status.Blocked,
		}
		if status.Blocked != "" {
			data.BlockedCount++
		}
		data.Integrations = append(data.Integrations, view)
	}
	s.render(w, "settings", data)
}

func (s *Server) handleIntegrationToggle(w http.ResponseWriter, r *http.Request, enabled bool) {
	kind := r.PathValue("kind")
	s.integrationMu.Lock()
	defer s.integrationMu.Unlock()
	if !s.integrations.Registered(kind) {
		settingsError(w, r, "Unknown integration.")
		return
	}
	if enabled {
		if reason := s.integrations.Blocked(kind); reason != "" {
			settingsError(w, r, "Cannot enable "+kind+" yet: "+reason)
			return
		}
		if managed, ok := s.integrations.Managed(kind); ok {
			if err := managed.Start(); err != nil {
				settingsError(w, r, "Could not start "+kind+": "+err.Error())
				return
			}
		}
	}
	if err := s.integrations.SetEnabled(kind, enabled); err != nil {
		if enabled {
			s.stopIntegration(kind)
		}
		settingsError(w, r, err.Error())
		return
	}
	if err := s.saveIntegrationPrefsLocked(); err != nil {
		_ = s.integrations.SetEnabled(kind, !enabled)
		if enabled {
			s.stopIntegration(kind)
		}
		settingsError(w, r, "Could not save the integration state: "+err.Error())
		return
	}
	if !enabled {
		s.stopIntegration(kind)
	}
	event, notice := "integration_disabled", kind+" disabled."
	if enabled {
		event, notice = "integration_enabled", kind+" enabled."
	}
	s.cfg.Store.Audit(event, map[string]any{"actor": requestActor(r), "kind": kind})
	settingsNotice(w, r, notice)
}

// stopIntegration terminates a process-backed integration. A failure is logged:
// the integration is already disabled in the registry, but a lingering process
// would still be running code that should be off.
func (s *Server) stopIntegration(kind string) {
	managed, ok := s.integrations.Managed(kind)
	if !ok {
		return
	}
	if err := managed.Stop(); err != nil {
		log.Printf("web: stop integration %s: %v", kind, err)
	}
}

func (s *Server) handleIntegrationsRefresh(w http.ResponseWriter, r *http.Request) {
	if s.cfg.IntegrationDir == "" {
		settingsError(w, r, "No integration directory is configured; drop-in manifests cannot be rescanned.")
		return
	}
	s.integrationMu.Lock()
	defer s.integrationMu.Unlock()

	discovered, errs := spec.LoadDir(s.cfg.IntegrationDir)
	added, err := s.integrations.Add(discovered...)
	if err != nil {
		settingsError(w, r, "Could not load the new integrations: "+err.Error())
		return
	}

	disabled, havePrefs, err := integrationprefs.Load(s.cfg.IntegrationPrefsPath)
	if s.cfg.IntegrationPrefsPath == "" {
		disabled, havePrefs, err = nil, false, nil
	}
	if err != nil {
		settingsError(w, r, err.Error())
		return
	}
	var blocked []string
	for _, item := range discovered {
		kind := item.Metadata().Kind
		if !slices.Contains(added, kind) {
			continue
		}
		if reason := integrations.DependencyProblem(item, buildinfo.Version); reason != "" {
			_ = s.integrations.SetBlocked(kind, reason)
			_ = s.integrations.SetEnabled(kind, false)
			blocked = append(blocked, kind)
			continue
		}
		if havePrefs && slices.Contains(disabled, kind) {
			_ = s.integrations.SetEnabled(kind, false)
		}
	}
	// A refreshed plugin starts only if it ended up enabled.
	var failed []string
	for _, kind := range added {
		if !s.integrations.Enabled(kind) || s.integrations.Blocked(kind) != "" {
			continue
		}
		managed, ok := s.integrations.Managed(kind)
		if !ok {
			continue
		}
		if err := managed.Start(); err != nil {
			reason := "plugin failed to start: " + err.Error() + "; fix it and restart."
			_ = s.integrations.SetBlocked(kind, reason)
			_ = s.integrations.SetEnabled(kind, false)
			failed = append(failed, kind)
		}
	}

	// A dependency may have been installed since the last refresh. The block
	// stays until restart, but the message can now say the restart is the only
	// step left.
	var ready []string
	for _, status := range s.integrations.Status() {
		if status.Blocked == "" || strings.HasPrefix(status.Blocked, "plugin failed to start:") {
			continue
		}
		item, ok := s.integrations.Integration(status.Metadata.Kind)
		if !ok {
			continue
		}
		if integrations.DependencyProblem(item, buildinfo.Version) == "" {
			if err := s.integrations.SetBlocked(status.Metadata.Kind,
				"dependencies are now satisfied; restart diyorchestrator to load this integration."); err == nil {
				ready = append(ready, status.Metadata.Kind)
			}
		}
	}

	msg := fmt.Sprintf("Rescanned %s: %d new integration(s).", s.cfg.IntegrationDir, len(added))
	if len(blocked) > 0 {
		msg += " Blocked pending dependencies: " + strings.Join(blocked, ", ") + "."
	}
	if len(failed) > 0 {
		msg += " Plugin start failed: " + strings.Join(failed, ", ") + "."
	}
	if len(ready) > 0 {
		msg += " Dependencies now satisfied for " + strings.Join(ready, ", ") + "; restart to load."
	}
	s.cfg.Store.Audit("integrations_rescanned", map[string]any{
		"actor": requestActor(r), "dir": s.cfg.IntegrationDir, "added": added,
	})
	if len(errs) > 0 {
		parts := make([]string, 0, len(errs))
		for _, err := range errs {
			parts = append(parts, err.Error())
		}
		settingsError(w, r, msg+" Rejected: "+strings.Join(parts, "; "))
		return
	}
	settingsNotice(w, r, msg)
}

func (s *Server) saveIntegrationPrefsLocked() error {
	if s.cfg.IntegrationPrefsPath == "" {
		return nil
	}
	return integrationprefs.Save(s.cfg.IntegrationPrefsPath, s.integrations.DisabledKinds())
}

func (s *Server) handleSecurityPassword(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Auth == nil {
		http.Error(w, "authentication is not configured", http.StatusServiceUnavailable)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if r.PostFormValue("password") != r.PostFormValue("confirm") {
		settingsError(w, r, "New passwords do not match.")
		return
	}
	p, ok := s.principal(r)
	if !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	if err := s.cfg.Auth.ChangeUserPassword(p.User.ID, r.PostFormValue("current"), r.PostFormValue("password")); err != nil {
		settingsError(w, r, err.Error())
		return
	}
	if err := s.cfg.Auth.IssueSession(w, p.User.ID, p.User.Email); err != nil {
		http.Error(w, "could not renew the session", http.StatusInternalServerError)
		return
	}
	s.cfg.Store.Audit("local_password_changed", map[string]any{"actor": requestActor(r)})
	settingsNotice(w, r, "Local password updated.")
}

func (s *Server) handleSecurityOIDC(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Auth == nil {
		http.Error(w, "authentication is not configured", http.StatusServiceUnavailable)
		return
	}
	if s.cfg.Auth.Status().OIDCManaged {
		settingsError(w, r, "OIDC is managed by flags or environment variables.")
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	cfg := authn.OIDCConfig{
		IssuerURL:    r.PostFormValue("issuer"),
		ClientID:     r.PostFormValue("client_id"),
		ClientSecret: r.PostFormValue("client_secret"),
		RedirectURL:  r.PostFormValue("redirect_url"),
	}
	if err := s.cfg.Auth.SaveOIDC(cfg); err != nil {
		settingsError(w, r, err.Error())
		return
	}
	s.cfg.Store.Audit("oidc_settings_saved", map[string]any{"actor": requestActor(r)})
	settingsNotice(w, r, "OIDC settings saved. Restart diyorchestrator to activate them.")
}

func (s *Server) handleSecurityLocalLogin(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Auth == nil {
		http.Error(w, "authentication is not configured", http.StatusServiceUnavailable)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	disabled := r.PostFormValue("disable_local") != ""
	if err := s.cfg.Auth.SetLocalDisabled(disabled, s.cfg.Auth.Status().OIDCActive); err != nil {
		settingsError(w, r, err.Error())
		return
	}
	event := "local_login_enabled"
	if disabled {
		event = "local_login_disabled"
	}
	s.cfg.Store.Audit(event, map[string]any{"actor": requestActor(r)})
	if disabled {
		settingsNotice(w, r, "Local login disabled. OIDC is now required for new sessions.")
	} else {
		settingsNotice(w, r, "Local login enabled.")
	}
}

func settingsNotice(w http.ResponseWriter, r *http.Request, msg string) {
	q := url.Values{"notice": {msg}}
	http.Redirect(w, r, "/settings?"+q.Encode(), http.StatusSeeOther)
}

func settingsError(w http.ResponseWriter, r *http.Request, msg string) {
	q := url.Values{"error": {msg}}
	http.Redirect(w, r, "/settings?"+q.Encode(), http.StatusSeeOther)
}
