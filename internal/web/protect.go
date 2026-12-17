package web

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/hutchx86/diy-orchestrator/internal/protect"
	"github.com/hutchx86/diy-orchestrator/internal/store"
)

const protectCacheTTL = 5 * time.Minute

const protectHintCookiePrefix = "diy_protect_hint_"

func protectHintCookieName(projectID string) string {
	return protectHintCookiePrefix + projectID
}

// protectHintMuted is the session-scoped "remind me next time" choice. The
// cookie has no Max-Age, so it disappears with the browser session.
func protectHintMuted(r *http.Request, projectID string) bool {
	_, err := r.Cookie(protectHintCookieName(projectID))
	return err == nil
}

// handleProtectHint hides the missing-key prompt either for this browser
// session or persistly for the deployment.
func (s *Server) handleProtectHint(w http.ResponseWriter, r *http.Request) {
	project, ok := s.cfg.Store.Get(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	name := protectHintCookieName(project.ID)
	switch r.PostFormValue("mode") {
	case "later":
		http.SetCookie(w, &http.Cookie{
			Name: name, Value: "1", Path: "/", HttpOnly: true,
			SameSite: http.SameSiteLaxMode, Secure: s.cfg.CookieSecure,
		})
	case "never":
		if err := s.cfg.Store.SetProtectHintDismissed(project.ID, true); err != nil {
			http.Error(w, "could not save the preference", http.StatusInternalServerError)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: name, Path: "/", MaxAge: -1})
	default:
		http.Error(w, "unknown reminder choice", http.StatusBadRequest)
		return
	}
	s.cfg.Store.Audit("protect_hint_dismissed", map[string]any{
		"project_id": project.ID, "mode": r.PostFormValue("mode"), "actor": requestActor(r),
	})
	http.Redirect(w, r, "/deployments/"+project.ID, http.StatusSeeOther)
}

type protectView struct {
	Configured bool
	Insecure   bool
	Console    string
	Error      string
}

type protectCacheEntry struct {
	names   map[string]string
	fetched time.Time
	errMsg  string
}

func defaultProtectCameraNames(host, apiKey string, insecure bool) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cameras, err := (protect.Client{Host: host, APIKey: apiKey, Insecure: insecure}).Cameras(ctx)
	if err != nil {
		return nil, err
	}
	names := make(map[string]string, len(cameras))
	for _, cam := range cameras {
		if cam.Name != "" && cam.MAC != "" {
			names[protect.NormalizeMAC(cam.MAC)] = cam.Name
		}
	}
	return names, nil
}

// protectNames returns the MAC -> name map and the section state. A fetch
// failure keeps the last good names and surfaces a warning.
func (s *Server) protectNames(project store.ProjectView) (map[string]string, protectView) {
	settings, ok, err := s.cfg.Store.Protect(project.ID)
	if err != nil {
		return nil, protectView{Error: "Could not read Protect settings: " + err.Error()}
	}
	if !ok {
		return nil, protectView{}
	}
	// Only the console saved with the key is used. Settings saved before
	// host pinning have no host; following the report there would let a
	// stolen report key redirect the Protect API key to any address.
	v := protectView{Configured: true, Insecure: settings.Insecure, Console: settings.Host}
	if v.Console == "" {
		v.Error = "These Protect settings predate console pinning. Save them again to pin the console host."
		return nil, v
	}

	now := s.now()
	s.protectMu.Lock()
	entry, cached := s.protectCache[project.ID]
	if cached && now.Sub(entry.fetched) < protectCacheTTL {
		s.protectMu.Unlock()
		v.Error = entry.errMsg
		return entry.names, v
	}
	s.protectMu.Unlock()

	names, errMsg := s.fetchProtect(project, settings, v.Console)
	v.Error = errMsg
	return names, v
}

// fetchProtect updates the cache. A fetch failure keeps the last good names
// and records the error for the deployment page.
func (s *Server) fetchProtect(project store.ProjectView, settings store.ProtectSettings, console string) (map[string]string, string) {
	if err := validateProtectHost(console); err != nil {
		return nil, "Protect API: " + err.Error()
	}
	names, err := s.cfg.ProtectCameraNames(console, settings.APIKey, settings.Insecure)
	entry := protectCacheEntry{names: names, fetched: s.now()}
	s.protectMu.Lock()
	defer s.protectMu.Unlock()
	if err != nil {
		entry.errMsg = "Protect API: " + err.Error()
		entry.names = nil
		if old, ok := s.protectCache[project.ID]; ok {
			entry.names = old.names
		}
	}
	if _, ok := s.cfg.Store.Get(project.ID); !ok {
		return names, entry.errMsg
	}
	s.protectCache[project.ID] = entry
	return entry.names, entry.errMsg
}

// reportCameraNames is the map appended to the report response. The daemon
// stores it for its own web UI. A stale cache refreshes in the background; a
// cold cache fetches once so the first report after a restart carries names.
func (s *Server) reportCameraNames(project store.ProjectView) map[string]string {
	settings, ok, err := s.cfg.Store.Protect(project.ID)
	if err != nil || !ok {
		return nil
	}
	console := settings.Host
	if console == "" {
		return nil // unpinned legacy settings; see protectNames
	}

	now := s.now()
	s.protectMu.Lock()
	entry, cached := s.protectCache[project.ID]
	busy := s.protectBusy[project.ID]
	fresh := cached && now.Sub(entry.fetched) < protectCacheTTL
	s.protectMu.Unlock()

	if fresh {
		return nonEmptyNames(entry.names)
	}
	if !cached && !busy {
		names, _ := s.fetchProtect(project, settings, console)
		return nonEmptyNames(names)
	}
	if !busy {
		s.refreshProtectAsync(project, settings, console)
	}
	return nonEmptyNames(entry.names)
}

func (s *Server) refreshProtectAsync(project store.ProjectView, settings store.ProtectSettings, console string) {
	s.protectMu.Lock()
	if s.protectBusy[project.ID] {
		s.protectMu.Unlock()
		return
	}
	s.protectBusy[project.ID] = true
	s.protectMu.Unlock()

	go func() {
		defer func() {
			s.protectMu.Lock()
			delete(s.protectBusy, project.ID)
			s.protectMu.Unlock()
		}()
		s.fetchProtect(project, settings, console)
	}()
}

// warmProtect refreshes every configured console in the background, so a
// restart does not blank the names shown by the daemons.
func (s *Server) warmProtect() {
	for _, project := range s.cfg.Store.Snapshot() {
		// A masked deployment must not be contacted either.
		if s.integrationDisabled(projectKind(project)) {
			continue
		}
		settings, ok, err := s.cfg.Store.Protect(project.ID)
		if err != nil || !ok {
			continue
		}
		if console := settings.Host; console != "" {
			s.refreshProtectAsync(project, settings, console)
		}
	}
}

func nonEmptyNames(names map[string]string) map[string]string {
	if len(names) == 0 {
		return nil
	}
	return names
}

func (s *Server) invalidateProtect(projectID string) {
	s.protectMu.Lock()
	defer s.protectMu.Unlock()
	delete(s.protectCache, projectID)
	delete(s.protectBusy, projectID)
}

func validateProtectHost(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return fmt.Errorf("protect console host is required")
	}
	if strings.Contains(value, "://") || strings.ContainsAny(value, "/?#@") {
		return fmt.Errorf("protect console must be a host or host:port, not a URL")
	}
	host := value
	if h, _, err := net.SplitHostPort(value); err == nil {
		host = h
	} else if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
		host = strings.TrimSuffix(strings.TrimPrefix(value, "["), "]")
	}
	host = strings.TrimSuffix(host, ".")
	if host == "" || strings.HasSuffix(host, ".") || strings.ContainsAny(host, "[]") {
		return fmt.Errorf("protect console host is invalid")
	}
	lower := strings.ToLower(host)
	if lower == "localhost" || lower == "localhost.localdomain" ||
		lower == "ip6-localhost" || lower == "ip6-loopback" ||
		strings.HasSuffix(lower, ".localhost") {
		return fmt.Errorf("protect console must not be loopback")
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsUnspecified() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			return fmt.Errorf("protect console address is not routable")
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
	defer cancel()
	if addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host); err == nil {
		for _, addr := range addrs {
			ip := addr.IP
			if ip.IsUnspecified() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
				return fmt.Errorf("protect console address is not routable")
			}
		}
	}
	return nil
}

func (s *Server) handleProtectSettings(w http.ResponseWriter, r *http.Request) {
	project, ok := s.cfg.Store.Get(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.renderDeploymentError(w, r, "Could not read the form.")
		return
	}
	if r.PostFormValue("action") == "clear" {
		if err := s.cfg.Store.ClearProtect(project.ID); err != nil {
			s.renderDeploymentError(w, r, formError(err))
			return
		}
		s.invalidateProtect(project.ID)
		http.Redirect(w, r, "/deployments/"+project.ID, http.StatusSeeOther)
		return
	}

	existing, has, err := s.cfg.Store.Protect(project.ID)
	if err != nil {
		s.renderDeploymentError(w, r, formError(err))
		return
	}
	key := strings.TrimSpace(r.PostFormValue("api_key"))
	if key == "" {
		if !has {
			s.renderDeploymentError(w, r, "Enter a Protect API key.")
			return
		}
		key = existing.APIKey
	}
	host := strings.TrimSpace(r.PostFormValue("console_host"))
	if host == "" {
		host = existing.Host
	}
	if host == "" {
		s.renderDeploymentError(w, r, "Enter the Protect console host to pin this API key.")
		return
	}
	if has && host != existing.Host && key == existing.APIKey {
		s.renderDeploymentError(w, r, "Enter the API key again after changing the Protect console host.")
		return
	}
	if err := validateProtectHost(host); err != nil {
		s.renderDeploymentError(w, r, err.Error())
		return
	}
	settings := store.ProtectSettings{
		APIKey:   key,
		Host:     host,
		Insecure: r.PostFormValue("insecure") != "",
	}
	if err := s.cfg.Store.SetProtect(project.ID, settings); err != nil {
		s.renderDeploymentError(w, r, formError(err))
		return
	}
	s.invalidateProtect(project.ID)
	http.Redirect(w, r, "/deployments/"+project.ID, http.StatusSeeOther)
}
