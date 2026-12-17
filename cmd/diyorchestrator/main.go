// Command diyorchestrator issues report keys, accepts monitoring reports over
// the push API, and serves the Fleet view.
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/hutchx86/diy-orchestrator/integrations"
	"github.com/hutchx86/diy-orchestrator/integrations/spec"
	alertstore "github.com/hutchx86/diy-orchestrator/internal/alerts"
	"github.com/hutchx86/diy-orchestrator/internal/apikey"
	"github.com/hutchx86/diy-orchestrator/internal/authn"
	"github.com/hutchx86/diy-orchestrator/internal/buildinfo"
	"github.com/hutchx86/diy-orchestrator/internal/control"
	"github.com/hutchx86/diy-orchestrator/internal/demo"
	"github.com/hutchx86/diy-orchestrator/internal/integrationprefs"
	"github.com/hutchx86/diy-orchestrator/internal/netpolicy"
	"github.com/hutchx86/diy-orchestrator/internal/notify"
	"github.com/hutchx86/diy-orchestrator/internal/oidcauth"
	"github.com/hutchx86/diy-orchestrator/internal/store"
	"github.com/hutchx86/diy-orchestrator/internal/web"
)

func main() {
	if len(os.Args) > 1 {
		log.Fatal("diyorchestrator takes no flags; set DIY_ORCH_CONFIG or edit the .env file")
	}
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	behindTLSProxy := cfg.Protocol == "proxy"
	tlsEnabled := cfg.Protocol == "https"

	stateDir := cfg.StateDir
	if cfg.Mock && !cfg.StateDirSet {
		dir, err := os.MkdirTemp("", "diy-orchestrator-mock-*")
		if err != nil {
			return fmt.Errorf("mock state dir: %w", err)
		}
		stateDir = dir
	}

	pepper, err := loadPepper(stateDir, cfg.Pepper)
	if err != nil {
		return err
	}
	st, err := store.Open(stateDir, pepper, store.Options{
		KeyTTL:          cfg.KeyTTL,
		KeyRenewWindow:  cfg.KeyRenewWindow,
		SampleRetention: cfg.SampleRetention,
		AuditMaxBytes:   cfg.AuditMaxBytes,
	})
	if err != nil {
		return err
	}
	defer st.Close()
	alertsStore, err := alertstore.Open(filepath.Join(stateDir, "alerts.json"))
	if err != nil {
		return err
	}
	alertsStore.SetLogger(st.Audit)
	if cfg.AlertWebhook != "" {
		hook, err := notify.NewWebhook(cfg.AlertWebhook, nil, log.Default())
		if err != nil {
			return err
		}
		defer hook.Close()
		alertsStore.SetNotifier(hook.Notify)
	}

	if cfg.Mock {
		if err := demo.Seed(st); err != nil {
			return err
		}
		log.Printf("diy-orchestrator: mock mode, seeded state in %s", stateDir)
	}

	cookieSecure := tlsEnabled || behindTLSProxy
	sessionKey, err := loadOrCreateSecret(filepath.Join(stateDir, "session.key"), cfg.SessionKey, "DIY_ORCHESTRATOR_SESSION_KEY")
	if err != nil {
		return err
	}
	authPath := filepath.Join(stateDir, "auth.json")
	var auth *authn.Manager
	if cfg.ResetLocalPassword {
		auth, err = authn.NewForRecovery(authPath, sessionKey, cookieSecure)
	} else {
		auth, err = authn.New(authPath, sessionKey, cookieSecure)
	}
	if err != nil {
		return err
	}
	auth.SetLogger(st.Audit)
	if cfg.ResetLocalPassword {
		if err := auth.ClearLocalPassword(); err != nil {
			return fmt.Errorf("reset local password: %w", err)
		}
		st.Audit("local_password_reset", map[string]any{"actor": "startup"})
		log.Printf("diy-orchestrator: local admin password cleared")
	}
	if auth.NeedsSetup() {
		log.Printf("diy-orchestrator: no local administrator yet; complete setup at /auth/setup with setup code %s", auth.SetupCode())
	}

	// Explicit environment values win over the auth file, so automated
	// provisioning stays authoritative. Otherwise use the saved settings.
	fileOIDC := auth.OIDCConfig()
	if cfg.OIDCIssuer == "" && cfg.OIDCClientID == "" && cfg.OIDCRedirectURL == "" && cfg.OIDCClientSecret == "" && fileOIDC != nil {
		cfg.OIDCIssuer = fileOIDC.IssuerURL
		cfg.OIDCClientID = fileOIDC.ClientID
		cfg.OIDCRedirectURL = fileOIDC.RedirectURL
		cfg.OIDCClientSecret = fileOIDC.ClientSecret
	} else if cfg.OIDCIssuer != "" || cfg.OIDCClientID != "" || cfg.OIDCRedirectURL != "" || cfg.OIDCClientSecret != "" {
		auth.SetOIDCManaged(true)
	}

	var provider *oidcauth.Authenticator
	if cfg.OIDCIssuer != "" {
		if cfg.OIDCClientSecret == "" {
			return errors.New("OIDC client secret is missing; set DIY_ORCHESTRATOR_OIDC_CLIENT_SECRET in the config file")
		}
		if cfg.OIDCClientID == "" || cfg.OIDCRedirectURL == "" {
			return errors.New("OIDC requires DIY_ORCHESTRATOR_OIDC_CLIENT_ID and DIY_ORCHESTRATOR_OIDC_REDIRECT_URL")
		}
		discovery, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		provider, err = oidcauth.New(discovery, oidcauth.Config{
			IssuerURL:      cfg.OIDCIssuer,
			ClientID:       cfg.OIDCClientID,
			ClientSecret:   cfg.OIDCClientSecret,
			RedirectURL:    cfg.OIDCRedirectURL,
			SessionKey:     sessionKey,
			CookieSecure:   cookieSecure,
			AllowedEmails:  splitList(cfg.OIDCAllowedEmails),
			AllowedDomains: splitList(cfg.OIDCAllowedDomains),
			// The local manager mints OIDC sessions too, so logout,
			// password reset and local-login changes revoke them.
			Sessions:             auth,
			AllowUnverifiedEmail: cfg.OIDCAllowUnverified,
		})
		cancel()
		if err != nil {
			return err
		}
	}

	items := []integrations.Integration{}
	if cfg.IntegrationDir != "" {
		discovered, errs := spec.LoadDir(cfg.IntegrationDir)
		for _, err := range errs {
			log.Printf("diy-orchestrator: integration manifest rejected: %v", err)
		}
		if len(discovered) > 0 {
			log.Printf("diy-orchestrator: loaded %d integration manifest(s) from %s", len(discovered), cfg.IntegrationDir)
		}
		items = append(items, discovered...)
	}
	if len(items) == 0 {
		log.Printf("diy-orchestrator: no integrations loaded; set DIY_ORCH_INTEGRATION_DIR in the config file")
	}
	integrationRegistry, err := integrations.New(items...)
	if err != nil {
		return fmt.Errorf("integrations: %w", err)
	}
	for _, item := range items {
		meta := item.Metadata()
		reason := integrations.DependencyProblem(item, buildinfo.Version)
		if reason == "" {
			continue
		}
		if err := integrationRegistry.SetBlocked(meta.Kind, reason); err != nil {
			return err
		}
		// A blocked integration stays off until the process restarts with the
		// dependency in place.
		if err := integrationRegistry.SetEnabled(meta.Kind, false); err != nil {
			return err
		}
		log.Printf("diy-orchestrator: integration %s is blocked: %s", meta.Kind, reason)
	}
	prefsPath := filepath.Join(stateDir, "integrations.json")
	disabled, havePrefs, err := integrationprefs.Load(prefsPath)
	if err != nil {
		return err
	}
	if havePrefs {
		if strings.TrimSpace(cfg.DisableIntegrations) != "" {
			log.Printf("diy-orchestrator: DIY_ORCH_DISABLE_INTEGRATIONS ignored; %s controls integration state", prefsPath)
		}
		for _, kind := range disabled {
			if !integrationRegistry.Registered(kind) {
				log.Printf("diy-orchestrator: %s names unknown integration %q; keeping the setting", prefsPath, kind)
				continue
			}
			if err := integrationRegistry.SetEnabled(kind, false); err != nil {
				return err
			}
		}
	} else {
		disabled, err = applyDisabledIntegrations(integrationRegistry, cfg.DisableIntegrations)
		if err != nil {
			return err
		}
		if err := integrationprefs.Save(prefsPath, disabled); err != nil {
			return err
		}
	}
	if len(disabled) > 0 {
		log.Printf("diy-orchestrator: disabled integrations: %s", strings.Join(disabled, ", "))
	}

	srv, err := web.New(web.Config{
		Store:                st,
		AuditPath:            filepath.Join(stateDir, "audit.jsonl"),
		HostBinDir:           cfg.HostBinDir,
		Control:              control.New(st.Audit),
		Integrations:         integrationRegistry,
		IntegrationDir:       cfg.IntegrationDir,
		IntegrationPrefsPath: prefsPath,
		PublicURL:            cfg.PublicURL,
		StaleAfter:           cfg.StaleAfter,
		ReportsPerMinute:     cfg.ReportRate,
		Auth:                 auth,
		Alerts:               alertsStore,
		OIDC:                 provider,
		CookieSecure:         cookieSecure,
		BehindTLSProxy:       behindTLSProxy,
		TrustedProxies:       cfg.TrustedProxies,
		AllowPlaintext:       cfg.AllowPlaintext,
	})
	if err != nil {
		return err
	}
	defer srv.Close()

	// Start process-backed integrations only now that the enabled set is final.
	for _, status := range integrationRegistry.Status() {
		kind := status.Metadata.Kind
		if !status.Enabled {
			continue
		}
		managed, ok := integrationRegistry.Managed(kind)
		if !ok {
			continue
		}
		if err := managed.Start(); err != nil {
			log.Printf("diy-orchestrator: integration %s plugin failed: %v", kind, err)
			_ = integrationRegistry.SetBlocked(kind,
				"plugin failed to start: "+err.Error()+"; fix it and restart.")
			_ = integrationRegistry.SetEnabled(kind, false)
		}
	}

	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           plaintextGuard(srv.Handler(), tlsEnabled || behindTLSProxy || cfg.AllowPlaintext),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := st.PruneSamples(time.Now()); err != nil {
					log.Printf("diy-orchestrator: prune samples: %v", err)
				}
			}
		}
	}()
	shutdownDone := make(chan struct{})
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdown)
		close(shutdownDone)
	}()

	authMode := "local"
	if provider != nil {
		authMode = "local+oidc"
	}
	if auth.NeedsSetup() {
		authMode = "setup-required"
	}
	log.Printf("diy-orchestrator: state=%s listen=%s auth=%s rate=%d/min", stateDir, cfg.Listen, authMode, cfg.ReportRate)
	switch {
	case cfg.AllowPlaintext:
		log.Printf("warning: plaintext HTTP is explicitly allowed for every client (listen %s, public URL %s)", cfg.Listen, cfg.PublicURL)
	case !tlsEnabled:
		log.Printf("diy-orchestrator: plaintext HTTP limited to loopback, private, link-local and CGNAT clients")
	}
	for _, cidr := range cfg.TrustedProxies {
		if _, network, err := net.ParseCIDR(cidr); err == nil && network.Contains(net.IPv4(127, 0, 0, 1)) {
			log.Printf("warning: DIY_ORCH_TRUSTED_PROXIES %s includes loopback; only a local reverse proxy may forward to this listener, "+
				"and it must overwrite X-Forwarded-For rather than append a client-supplied value", cidr)
		}
	}

	var serveErr error
	if tlsEnabled {
		serveErr = httpSrv.ListenAndServeTLS(cfg.TLSCert, cfg.TLSKey)
	} else {
		serveErr = httpSrv.ListenAndServe()
	}
	if ctx.Err() != nil {
		<-shutdownDone
	}
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	return nil
}

// plaintextGuard refuses plaintext requests whose TCP peer is outside the
// local ranges. It checks RemoteAddr, never X-Forwarded-For, so a client
// cannot talk its way in. TLS, a TLS proxy or an explicit opt-in turns it off.
func plaintextGuard(next http.Handler, off bool) http.Handler {
	if off {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !netpolicy.PlaintextRemoteAllowed(r.RemoteAddr) {
			log.Printf("diy-orchestrator: denied plaintext client %s", r.RemoteAddr)
			w.Header().Set("Connection", "close")
			http.Error(w, "Plaintext HTTP is only allowed from local or private addresses.", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func splitList(value string) []string {
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// applyDisabledIntegrations hides the named kinds, or every kind when the spec
// is "all". It returns the kinds it disabled so startup can log them.
func applyDisabledIntegrations(registry *integrations.Registry, spec string) ([]string, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	kinds := splitList(spec)
	if strings.EqualFold(spec, "all") {
		kinds = registry.Kinds()
	}
	for _, kind := range kinds {
		if err := registry.SetEnabled(kind, false); err != nil {
			return nil, err
		}
	}
	return kinds, nil
}

// loadPepper refuses to generate a replacement pepper when the state already
// contains projects. A new pepper would silently invalidate every issued key;
// the operator must restore the original or reset the keys deliberately.
func loadPepper(stateDir, override string) ([]byte, error) {
	path := filepath.Join(stateDir, "pepper")
	if strings.TrimSpace(override) != "" {
		return apikey.DecodePepper(override)
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat(filepath.Join(stateDir, "projects.json")); err == nil {
			return nil, fmt.Errorf("state %s has projects but no pepper; restore the pepper file or reset all keys deliberately", stateDir)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("inspect state %s: %w", stateDir, err)
		}
	}
	return apikey.LoadOrCreatePepper(path)
}

func defaultStateDir() string {
	if v := os.Getenv("XDG_STATE_HOME"); v != "" {
		return filepath.Join(v, "diy-orchestrator")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".diy-orchestrator"
	}
	return filepath.Join(home, ".local", "state", "diy-orchestrator")
}

func loadOrCreateSecret(path, value, envName string) ([]byte, error) {
	if strings.TrimSpace(value) != "" {
		return decodeSecret(value, envName)
	}
	if raw, err := os.ReadFile(path); err == nil {
		return decodeSecret(strings.TrimSpace(string(raw)), path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		return decodeSecret(strings.TrimSpace(string(raw)), path)
	}
	if err != nil {
		return nil, err
	}
	if _, err := f.WriteString(hex.EncodeToString(b) + "\n"); err != nil {
		f.Close()
		return nil, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return b, nil
}

func decodeSecret(v, name string) ([]byte, error) {
	if b, err := hex.DecodeString(v); err == nil && len(b) >= 32 {
		return b, nil
	}
	if b, err := base64.RawStdEncoding.DecodeString(v); err == nil && len(b) >= 32 {
		return b, nil
	}
	return nil, fmt.Errorf("%s must be at least 32 bytes, hex or base64 encoded", name)
}
