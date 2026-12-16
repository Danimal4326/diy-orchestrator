// Package web serves the ingest API, the admin API and the Fleet UI.
package web

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/hutchx86/diy-orchestrator/integrations"
	alertstore "github.com/hutchx86/diy-orchestrator/internal/alerts"
	"github.com/hutchx86/diy-orchestrator/internal/authn"
	"github.com/hutchx86/diy-orchestrator/internal/control"
	"github.com/hutchx86/diy-orchestrator/internal/enroll"
	"github.com/hutchx86/diy-orchestrator/internal/modules"
	"github.com/hutchx86/diy-orchestrator/internal/netpolicy"
	"github.com/hutchx86/diy-orchestrator/internal/oidcauth"
	"github.com/hutchx86/diy-orchestrator/internal/store"
)

//go:embed templates/*.html static/*
var content embed.FS

const csrfCookie = authn.ConsoleCSRFCookie
const csrfHeader = "X-CSRF-Token"

// Config wires the server.
type Config struct {
	Store            *store.Store
	AuditPath        string
	HostBinDir       string
	Control          *control.Manager
	Enroll           *enroll.Manager
	PublicURL        string
	StaleAfter       time.Duration
	ReportsPerMinute int
	Auth             *authn.Manager
	Alerts           *alertstore.Store
	OIDC             *oidcauth.Authenticator
	// Modules is optional. Without it the server builds the core navigation.
	Modules *modules.Registry
	// Integrations is optional. Without it the built-in integrations are used.
	Integrations *integrations.Registry
	// IntegrationDir is rescanned by the Settings refresh button. Empty means
	// drop-in manifests cannot be refreshed at runtime.
	IntegrationDir string
	// IntegrationPrefs persists the enabled/disabled state. Empty keeps the
	// change in memory only, which tests use.
	IntegrationPrefsPath string
	DevNoAuth            bool
	CookieSecure         bool
	BehindTLSProxy       bool
	TrustedProxies       []string
	// AllowPlaintext adds --allow-plaintext to generated install commands
	// when the public URL is http:// on a non-loopback host.
	AllowPlaintext bool
	Now            func() time.Time
	// MaintenanceInterval is how often alerts, retries and plugin processes
	// are checked. Zero means 10 seconds; tests shorten it.
	MaintenanceInterval time.Duration
	// ProtectCameraNames fetches MAC -> name from a console. Tests replace it.
	ProtectCameraNames func(host, apiKey string, insecure bool) (map[string]string, error)
}

// Server owns the HTTP surface.
type Server struct {
	cfg          Config
	tmpl         *template.Template
	modules      *modules.Registry
	integrations *integrations.Registry
	static       http.Handler
	limiter      *limiter
	authFailures *limiter
	oneTime      *oneTime
	now          func() time.Time

	protectMu    sync.Mutex
	protectCache map[string]protectCacheEntry
	protectBusy  map[string]bool
	// hostDeployMu serialises the duplicate check and project creation for
	// host deployments, so two submissions cannot both pass the check.
	hostDeployMu   sync.Mutex
	trustedProxies []*net.IPNet

	// integrationMu serialises toggles and rescans with the preferences file.
	integrationMu sync.Mutex

	retryMu          sync.Mutex
	retryRevocations map[string]retryRevocation

	pluginStop     chan struct{}
	pluginStopOnce sync.Once
	pluginWG       sync.WaitGroup
}

type retryRevocation struct {
	ProjectID string
	CommandID string
	KeyIDs    []string // replaced keys, revoked on success
	NewKeyIDs []string // retry keys, revoked on failure or expiry
	Actor     string
}

// New parses the embedded assets.
func New(cfg Config) (*Server, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("web: store is required")
	}
	if cfg.Control == nil {
		cfg.Control = control.New(nil)
	}
	if cfg.Enroll == nil {
		cfg.Enroll = enroll.New(0, nil)
	}
	if cfg.StaleAfter <= 0 {
		cfg.StaleAfter = 5 * time.Minute
	}
	if cfg.ReportsPerMinute <= 0 {
		cfg.ReportsPerMinute = 60
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MaintenanceInterval <= 0 {
		cfg.MaintenanceInterval = 10 * time.Second
	}
	if cfg.ProtectCameraNames == nil {
		cfg.ProtectCameraNames = defaultProtectCameraNames
	}
	if cfg.Modules == nil {
		registry, err := modules.New(coreNodes(), nil)
		if err != nil {
			return nil, fmt.Errorf("web: navigation: %w", err)
		}
		cfg.Modules = registry
	}
	if cfg.Integrations == nil {
		registry, err := integrations.New()
		if err != nil {
			return nil, fmt.Errorf("web: integrations: %w", err)
		}
		cfg.Integrations = registry
	}
	cfg.Control.SetCatalog(cfg.Integrations)
	for _, node := range cfg.Modules.AllNodes() {
		if node.Kind == modules.SectionHost && reservedRoute(node.Route) {
			return nil, fmt.Errorf("web: module route %q is reserved", node.Route)
		}
	}
	tmpl, err := template.ParseFS(content, "templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("web: parse templates: %w", err)
	}
	if err := addModuleTemplates(tmpl, cfg.Modules.Modules()); err != nil {
		return nil, fmt.Errorf("web: %w", err)
	}
	for _, mod := range cfg.Modules.Modules() {
		for _, section := range mod.Sections {
			if tmpl.Lookup(section.Template) == nil {
				return nil, fmt.Errorf("web: module %s section %s uses unknown template %q", mod.ID, section.Key, section.Template)
			}
		}
	}
	staticFS, err := fs.Sub(content, "static")
	if err != nil {
		return nil, fmt.Errorf("web: static fs: %w", err)
	}
	srv := &Server{
		cfg:              cfg,
		tmpl:             tmpl,
		modules:          cfg.Modules,
		integrations:     cfg.Integrations,
		static:           http.FileServer(http.FS(staticFS)),
		limiter:          newLimiter(cfg.ReportsPerMinute, cfg.Now),
		authFailures:     newLimiter(30, cfg.Now),
		oneTime:          newOneTime(),
		now:              cfg.Now,
		protectCache:     make(map[string]protectCacheEntry),
		protectBusy:      make(map[string]bool),
		retryRevocations: make(map[string]retryRevocation),
		pluginStop:       make(chan struct{}),
	}
	srv.pluginWG.Add(1)
	go srv.watchPlugins()

	for _, raw := range cfg.TrustedProxies {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		_, network, err := net.ParseCIDR(raw)
		if err != nil {
			return nil, fmt.Errorf("web: trusted proxy %q: %w", raw, err)
		}
		srv.trustedProxies = append(srv.trustedProxies, network)
	}
	if cfg.Auth != nil {
		cfg.Auth.SetOIDCActive(cfg.OIDC != nil)
	}
	srv.warmProtect()
	return srv, nil
}

// Close stops process-backed integrations. The HTTP server must be drained
// first, so no request can start a new call while a process is going away.
func (s *Server) Close() {
	s.pluginStopOnce.Do(func() { close(s.pluginStop) })
	s.pluginWG.Wait()
	if s.integrations == nil {
		return
	}
	for _, managed := range s.integrations.ManagedAll() {
		_ = managed.Stop()
	}
}

// watchPlugins runs the periodic checks. Alerts are evaluated here so that a
// webhook fires when nobody has a page open. It also disables a process-backed
// integration when its sidecar has exited unexpectedly: an enabled integration
// with no process would otherwise serve empty panels and accept reports and
// commands it cannot render.
func (s *Server) watchPlugins() {
	defer s.pluginWG.Done()
	ticker := time.NewTicker(s.cfg.MaintenanceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.pluginStop:
			return
		case <-ticker.C:
		}
		s.sweepRetries()
		if s.integrations == nil {
			continue
		}
		s.syncAlerts(nil)
		for _, status := range s.integrations.Status() {
			if !status.Enabled {
				continue
			}
			kind := status.Metadata.Kind
			managed, ok := s.integrations.Managed(kind)
			if !ok || managed.Running() {
				continue
			}
			reason := "plugin exited unexpectedly; fix the sidecar, then enable it again"
			if err := s.integrations.SetBlocked(kind, reason); err != nil {
				log.Printf("web: block crashed plugin %s: %v", kind, err)
				continue
			}
			if err := s.integrations.SetEnabled(kind, false); err != nil {
				log.Printf("web: disable crashed plugin %s: %v", kind, err)
			}
			log.Printf("web: integration %s blocked: %s", kind, reason)
		}
	}
}

// Handler returns the route table.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("POST /api/v1/report", s.handleReport)
	mux.HandleFunc("POST /api/v1/enroll", s.handleEnroll)
	// A rescan can add an installer after startup, so the script is looked up
	// per request instead of being bound to a route when the server starts.
	mux.HandleFunc("GET /install/{script}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("script")
		for _, install := range s.integrations.Installs() {
			if install.ScriptName != name {
				continue
			}
			w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Disposition", `inline; filename="`+install.ScriptName+`"`)
			_, _ = w.Write(install.Script)
			return
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("GET /install/diy-host/{asset}", s.handleHostAsset)
	mux.HandleFunc("GET /api/v1/commands", s.handleCommandNext)
	mux.HandleFunc("POST /api/v1/commands/{id}/result", s.handleCommandResult)

	if s.cfg.Auth != nil {
		s.cfg.Auth.Register(mux)
	}
	if s.cfg.OIDC != nil {
		mux.HandleFunc("GET /auth/oidc", s.cfg.OIDC.LoginHandler)
		mux.HandleFunc("GET /auth/callback", s.cfg.OIDC.CallbackHandler)
		if s.cfg.Auth == nil {
			mux.HandleFunc("GET /auth/login", s.cfg.OIDC.LoginHandler)
			mux.HandleFunc("GET /auth/logout", s.cfg.OIDC.LogoutHandler)
		}
	}

	mux.Handle("GET /static/", http.StripPrefix("/static/", s.static))

	mux.Handle("GET /{$}", s.admin(http.HandlerFunc(s.handleFleet)))

	hosts := func(handler http.HandlerFunc) http.Handler {
		return s.requireAdmin(s.requireIntegration("diy-host", handler))
	}
	mux.Handle("GET /hosts", s.admin(hosts(s.handleHosts)))
	mux.Handle("GET /hosts/new", s.admin(hosts(s.handleNewHostForm)))
	mux.Handle("POST /hosts/new", s.admin(s.csrfHTML(hosts(s.handleCreateHost))))
	mux.Handle("GET /hosts/{id}", s.admin(hosts(s.handleHost)))
	mux.Handle("POST /hosts/{id}/update", s.admin(s.csrfHTML(hosts(s.handleUpdateHost))))
	mux.Handle("POST /hosts/{id}/retry", s.admin(s.csrfHTML(hosts(s.handleRetryHost))))
	mux.Handle("GET /hosts/{id}/rename", s.admin(hosts(s.handleHostRenameForm)))
	mux.Handle("POST /hosts/{id}/rename", s.admin(s.csrfHTML(hosts(s.handleRenameHost))))
	mux.Handle("POST /hosts/{id}/delete", s.admin(s.csrfHTML(hosts(s.handleDeleteHost))))
	mux.Handle("GET /hosts/{id}/deploy", s.admin(hosts(s.handleHostDeployForm)))
	mux.Handle("POST /hosts/{id}/deploy", s.admin(s.csrfHTML(hosts(s.handleHostDeploy))))
	mux.Handle("POST /hosts/{id}/deployments/{projectID}/uninstall", s.admin(s.csrfHTML(hosts(s.handleUndeployHost))))
	mux.Handle("POST /hosts/{id}/deployments/{projectID}/retry", s.admin(s.csrfHTML(hosts(s.handleRetryHostDeploy))))

	mux.Handle("GET /activity", s.admin(http.HandlerFunc(s.handleActivity)))
	mux.Handle("GET /alerts", s.admin(http.HandlerFunc(s.handleAlerts)))
	mux.Handle("POST /alerts/{id}/dismiss", s.admin(s.csrfHTML(http.HandlerFunc(s.handleDismissAlert))))

	mux.Handle("GET /deployments", s.admin(http.HandlerFunc(s.handleDeployments)))
	mux.Handle("GET /deployments/new", s.admin(s.requireAdmin(http.HandlerFunc(s.handleDeploymentTypes))))
	mux.Handle("GET /setup/{kind}", s.admin(s.requireAdmin(http.HandlerFunc(s.handleDeploymentType))))
	mux.Handle("POST /setup/{kind}", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleCreateDeployment)))))
	view := s.requireProject(store.AccessView, false)
	edit := s.requireProject(store.AccessEdit, false)
	decommission := s.requireProject(store.AccessDecommission, false)
	deploy := s.requireProject(store.AccessEdit, true)
	mux.Handle("GET /deployments/{id}", s.admin(view(s.handleDeployment)))
	mux.Handle("GET /deployments/{id}/sites/{siteID}", s.admin(view(s.handleSite)))
	mux.Handle("GET /deployments/{id}/sites/{siteID}/routes", s.admin(view(s.handleSiteRoutes)))
	mux.Handle("POST /deployments/{id}/sites/{siteID}/exposure", s.admin(s.csrfHTML(edit(s.handleExposureForm))))
	mux.Handle("GET /deployments/{id}/actions/{action}", s.admin(view(s.handleActionPage)))
	mux.Handle("POST /deployments/{id}/host", s.admin(s.csrfHTML(deploy(s.handleAssignDeploymentHost))))
	mux.Handle("POST /deployments/{id}/delete", s.admin(s.csrfHTML(decommission(s.handleDeleteDeployment))))
	mux.Handle("POST /deployments/{id}/protect", s.admin(s.csrfHTML(edit(s.handleProtectSettings))))
	mux.Handle("POST /deployments/{id}/protect-hint", s.admin(s.csrfHTML(edit(s.handleProtectHint))))
	mux.Handle("POST /deployments/{id}/keys", s.admin(s.csrfHTML(edit(s.handleAddKeyForm))))
	mux.Handle("POST /deployments/{id}/keys/{keyID}/revoke", s.admin(s.csrfHTML(edit(s.handleRevokeKeyForm))))
	mux.Handle("POST /deployments/{id}/keys/{keyID}/delete", s.admin(s.csrfHTML(edit(s.handleDeleteKeyForm))))
	mux.Handle("POST /deployments/{id}/commands", s.admin(s.csrfHTML(edit(s.handleCreateCommandForm))))
	mux.Handle("POST /deployments/{id}/commands/{cmdID}/cancel", s.admin(s.csrfHTML(edit(s.handleCancelCommandForm))))
	mux.Handle("POST /deployments/{id}/commands/{cmdID}/reveal", s.admin(s.csrfHTML(edit(s.handleRevealResult))))
	mux.Handle("POST /deployments/{id}/access", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleProjectAccess)))))
	mux.Handle("POST /deployments/{id}/access/remove", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleProjectAccessRemove)))))
	mux.Handle("GET /deployments/created/{token}", s.admin(http.HandlerFunc(s.handleCreatedConfirm)))
	mux.Handle("POST /deployments/created/{token}/reveal", s.admin(s.csrfHTML(http.HandlerFunc(s.handleCreated))))
	mux.Handle("GET /deployments/results/{token}", s.admin(http.HandlerFunc(s.handleResultConfirm)))
	mux.Handle("POST /deployments/results/{token}/reveal", s.admin(s.csrfHTML(http.HandlerFunc(s.handleResultPage))))

	mux.HandleFunc("GET /projects", redirectToDeployments)
	mux.HandleFunc("GET /projects/{rest...}", redirectToDeployments)

	mux.Handle("GET /settings", s.admin(s.requireAdmin(http.HandlerFunc(s.handleSettings))))
	mux.Handle("GET /users", s.admin(s.requireAdmin(http.HandlerFunc(s.handleUsers))))
	mux.Handle("POST /users", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleCreateUser)))))
	mux.Handle("POST /users/{id}/update", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleUpdateUser)))))
	mux.Handle("POST /users/{id}/password", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleResetUserPassword)))))
	mux.Handle("POST /users/{id}/groups", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleUserGroups)))))
	mux.Handle("POST /users/{id}/delete", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleDeleteUser)))))
	mux.Handle("GET /groups", s.admin(s.requireAdmin(http.HandlerFunc(s.handleGroups))))
	mux.Handle("POST /groups", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleCreateGroup)))))
	mux.Handle("POST /groups/{id}/update", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleUpdateGroup)))))
	mux.Handle("POST /groups/{id}/members", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleGroupMembers)))))
	mux.Handle("POST /groups/{id}/delete", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleDeleteGroup)))))
	mux.Handle("GET /device-settings/{id}", s.admin(view(s.handleDeviceSettings)))
	mux.Handle("POST /device-settings/{id}", s.admin(s.csrfHTML(edit(s.handleDeviceSettingsForm))))
	mux.Handle("POST /deployments/{id}/models", s.admin(s.csrfHTML(edit(http.HandlerFunc(s.handleDeploymentModelsForm)))))
	mux.Handle("GET /models", s.admin(http.HandlerFunc(redirectModels)))
	mux.Handle("POST /models", s.admin(s.csrfHTML(http.HandlerFunc(redirectModels))))
	mux.Handle("POST /settings/security/password", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleSecurityPassword)))))
	mux.Handle("POST /settings/security/oidc", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleSecurityOIDC)))))
	mux.Handle("POST /settings/security/local", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleSecurityLocalLogin)))))
	mux.Handle("POST /settings/database/retention", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleDatabaseRetention)))))
	mux.Handle("POST /settings/database/vacuum", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleDatabaseVacuum)))))
	mux.Handle("POST /settings/integrations/refresh", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(s.handleIntegrationsRefresh)))))
	mux.Handle("POST /settings/integrations/{kind}/enable", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handleIntegrationToggle(w, r, true)
	})))))
	mux.Handle("POST /settings/integrations/{kind}/disable", s.admin(s.csrfHTML(s.requireAdmin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handleIntegrationToggle(w, r, false)
	})))))

	if s.modules != nil {
		for _, node := range s.modules.AllNodes() {
			if node.Kind == modules.SectionHost {
				mux.Handle("GET "+node.Route, s.admin(http.HandlerFunc(s.handleSectionHost)))
			}
		}
	}

	mux.Handle("GET /csrf", s.admin(http.HandlerFunc(s.handleCSRF)))

	apiProject := func(next http.Handler) http.Handler {
		return s.requireLoadedProjectAPI(next)
	}
	mux.Handle("GET /api/v1/fleet", s.adminAPI(http.HandlerFunc(s.handleFleetJSON)))
	mux.Handle("GET /api/v1/admin/projects", s.adminAPI(http.HandlerFunc(s.handleListProjects)))
	mux.Handle("POST /api/v1/admin/projects", s.adminAPI(s.csrfJSON(http.HandlerFunc(s.handleCreateProject))))
	// Deleting the project stays available for cleanup even when its module is
	// unloaded. Every other management call is gated.
	mux.Handle("DELETE /api/v1/admin/projects/{id}", s.adminAPI(s.csrfJSON(http.HandlerFunc(s.handleDeleteProject))))
	mux.Handle("POST /api/v1/admin/projects/{id}/keys", s.adminAPI(s.csrfJSON(apiProject(http.HandlerFunc(s.handleAddKey)))))
	mux.Handle("POST /api/v1/admin/projects/{id}/keys/{keyID}/revoke", s.adminAPI(s.csrfJSON(apiProject(http.HandlerFunc(s.handleRevokeKey)))))
	mux.Handle("DELETE /api/v1/admin/projects/{id}/keys/{keyID}", s.adminAPI(s.csrfJSON(apiProject(http.HandlerFunc(s.handleDeleteKey)))))
	mux.Handle("POST /api/v1/admin/projects/{id}/keys/{keyID}/rotate", s.adminAPI(s.csrfJSON(apiProject(http.HandlerFunc(s.handleRotateKey)))))
	mux.Handle("GET /api/v1/admin/projects/{id}/commands", s.adminAPI(apiProject(http.HandlerFunc(s.handleListCommands))))
	mux.Handle("POST /api/v1/admin/projects/{id}/commands", s.adminAPI(s.csrfJSON(apiProject(http.HandlerFunc(s.handleCreateCommand)))))
	mux.Handle("POST /api/v1/admin/projects/{id}/commands/{cmdID}/cancel", s.adminAPI(s.csrfJSON(apiProject(http.HandlerFunc(s.handleCancelCommand)))))

	return s.securityHeaders(s.proxyHeaders(mux))
}

// proxyHeaders replaces RemoteAddr with the client address from a forwarding
// header only when the direct peer is a configured trusted proxy. Without that
// check any client could spoof its address in the audit log and rate limiter.
func (s *Server) proxyHeaders(next http.Handler) http.Handler {
	if len(s.trustedProxies) == 0 {
		return next
	}
	trusted := func(ip net.IP) bool { return netpolicy.TrustedProxy(ip, s.trustedProxies) }
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		client, ok := netpolicy.ClientIP(r.RemoteAddr, r.Header.Values("X-Forwarded-For"), r.Header.Get("X-Real-IP"), trusted)
		if ok && client != nil {
			r.RemoteAddr = net.JoinHostPort(client.String(), "0")
		}
		next.ServeHTTP(w, r)
	})
}

// requireIntegration closes a module's routes while the module is disabled,
// matching the nav gate.
func (s *Server) requireIntegration(kind string, next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.integrations == nil || !s.integrations.Enabled(kind) {
			http.NotFound(w, r)
			return
		}
		next(w, r)
	})
}

func (s *Server) admin(h http.Handler) http.Handler {
	if s.cfg.Auth != nil {
		return s.cfg.Auth.Middleware(h)
	}
	if s.cfg.OIDC != nil {
		return s.cfg.OIDC.Middleware(h)
	}
	if s.cfg.DevNoAuth {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "admin authentication is not configured", http.StatusServiceUnavailable)
	})
}

func (s *Server) adminAPI(h http.Handler) http.Handler {
	if s.cfg.Auth != nil {
		return s.cfg.Auth.APIMiddleware(s.requireAdminAPI(h))
	}
	if s.cfg.OIDC != nil {
		return s.cfg.OIDC.APIMiddleware(s.requireAdminAPI(h))
	}
	if s.cfg.DevNoAuth {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSONError(w, http.StatusServiceUnavailable, "auth_not_configured", "admin authentication is not configured")
	})
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Permissions-Policy", "geolocation=(), microphone=(), camera=()")
		h.Set("Content-Security-Policy",
			"default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; "+
				"connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		if s.cfg.CookieSecure {
			h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (s *Server) csrfHTML(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.checkCSRF(r, true) {
			http.Error(w, "invalid CSRF token", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) csrfJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.checkCSRF(r, false) {
			writeJSONError(w, http.StatusForbidden, "csrf_failed", "missing or invalid CSRF token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) checkCSRF(r *http.Request, allowForm bool) bool {
	c, err := r.Cookie(csrfCookie)
	if err != nil || len(c.Value) < 32 {
		return false
	}
	got := r.Header.Get(csrfHeader)
	if got == "" && allowForm {
		got = r.PostFormValue("csrf")
	}
	return subtle.ConstantTimeCompare([]byte(c.Value), []byte(got)) == 1
}

func (s *Server) csrfToken(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie(csrfCookie); err == nil && len(c.Value) >= 32 {
		return c.Value
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.CookieSecure,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   12 * 3600,
	})
	return token
}

func (s *Server) handleCSRF(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"token": s.csrfToken(w, r)})
}

func (s *Server) reportEndpoint(r *http.Request) string {
	return s.baseURL(r) + "/api/v1/report"
}

func (s *Server) baseURL(r *http.Request) string {
	base := s.cfg.PublicURL
	if base == "" {
		scheme := "http"
		if r.TLS != nil || s.cfg.BehindTLSProxy {
			scheme = "https"
		}
		base = scheme + "://" + r.Host
	}
	return strings.TrimRight(base, "/")
}

func (s *Server) newBase(w http.ResponseWriter, r *http.Request, title, subtitle, active string) baseData {
	b := baseData{
		Title:    title,
		Subtitle: subtitle,
		Active:   active,
		CSRF:     s.csrfToken(w, r),
		Now:      s.now(),
		DevMode:  s.cfg.DevNoAuth && s.cfg.Auth == nil && s.cfg.OIDC == nil,
	}
	if p, ok := s.principal(r); ok {
		b.Admin = p.Admin
		b.CurrentUser = p.User.Username
		b.SessionEmail = p.User.Email
		if b.SessionEmail == "" {
			b.SessionEmail = p.User.Username
		}
	}
	b.Nav = s.navItems(active, b.Admin)
	b.DevicesCount = s.visibleDeploymentCount(r)
	if s.cfg.Alerts != nil {
		s.syncAlerts(s.cfg.Store.Snapshot())
		if b.Admin {
			b.AlertCount = s.cfg.Alerts.CountActive()
		} else {
			for _, a := range s.cfg.Alerts.List() {
				if a.ResolvedAt != nil || a.DismissedAt != nil || a.ProjectID == "" {
					continue
				}
				if s.canViewProjectID(r, a.ProjectID) {
					b.AlertCount++
				}
			}
		}
	}
	return b
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{"code": code, "message": message},
	})
}

// baseData is shared by every page.
type baseData struct {
	Title        string
	Subtitle     string
	BackURL      string
	Active       string
	Nav          []navItem
	CSRF         string
	DevicesCount int
	AlertCount   int
	SessionEmail string
	Admin        bool
	CurrentUser  string
	DevMode      bool
	Now          time.Time
}

type oneTime struct {
	mu    sync.Mutex
	items map[string]oneTimeItem
}

type oneTimeItem struct {
	Action       string
	ProjectID    string
	Actor        string
	ProjectName  string
	Kind         string
	Endpoint     string
	APIKey       string
	ControlKey   string
	Mode         string
	Command      string
	GuideURL     string
	Console      string
	InstanceName string
	ResultJSON   string
	TokenExpires time.Time
	Expires      time.Time
}

func newOneTime() *oneTime {
	return &oneTime{items: make(map[string]oneTimeItem)}
}

func (o *oneTime) sweepLocked() {
	now := time.Now()
	for token, item := range o.items {
		if now.After(item.Expires) {
			delete(o.items, token)
		}
	}
	const maxItems = 128
	if len(o.items) <= maxItems {
		return
	}
	for token := range o.items {
		delete(o.items, token)
		if len(o.items) <= maxItems {
			break
		}
	}
}

func (o *oneTime) stash(item oneTimeItem) (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	item.Expires = time.Now().Add(5 * time.Minute)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sweepLocked()
	o.items[token] = item
	return token, nil
}

func (o *oneTime) take(token, actor string) (oneTimeItem, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sweepLocked()
	item, ok := o.items[token]
	if !ok {
		return oneTimeItem{}, false
	}
	if time.Now().After(item.Expires) {
		delete(o.items, token)
		return oneTimeItem{}, false
	}
	if item.Actor != "" && item.Actor != actor {
		return oneTimeItem{}, false
	}
	delete(o.items, token)
	return item, true
}
