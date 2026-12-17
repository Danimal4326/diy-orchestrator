// Package authn owns the local administrator credential, the optional OIDC
// configuration and the admin session gate. OIDC discovery itself stays in
// oidcauth; this package only decides whether a request has a session and
// serves the local onboarding/login pages.
package authn

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/hutchx86/diy-orchestrator/internal/oidcauth"
	"github.com/hutchx86/diy-orchestrator/internal/websession"
)

const (
	sessionCookie = "diyo_session"
	csrfCookie    = "diyo_auth_csrf"
	// ConsoleCSRFCookie is the CSRF cookie of the signed-in console. Sign out
	// is posted from there as well as from the password page.
	ConsoleCSRFCookie = "diyo_csrf"
	roleAdmin         = "admin"
	minPassword       = 12
	pbkdf2Iter        = 600_000
	pbkdf2KeyLen      = 32

	// Failed password attempts per client before it must wait, and the
	// window they are counted in.
	maxLoginFailures = 5
	loginWindow      = 15 * time.Minute
	// maxConcurrentHashes caps simultaneous PBKDF2 runs, so a flood of
	// login posts cannot pin every CPU.
	maxConcurrentHashes = 2
	sessionTTL          = 24 * time.Hour
)

// OIDCConfig is the persisted provider configuration. Secrets never leave the
// auth file except to construct the provider.
type OIDCConfig struct {
	IssuerURL    string `json:"issuer_url"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RedirectURL  string `json:"redirect_url"`
}

// User is one account. PasswordHash is empty for OIDC-only accounts. Groups
// holds orchestrator group IDs, not Authentik names.
type User struct {
	ID                 string    `json:"id"`
	Username           string    `json:"username"`
	Name               string    `json:"name,omitempty"`
	Email              string    `json:"email,omitempty"`
	PasswordHash       string    `json:"password_hash,omitempty"`
	MustChangePassword bool      `json:"must_change_password,omitempty"`
	Admin              bool      `json:"admin,omitempty"`
	Disabled           bool      `json:"disabled,omitempty"`
	Source             string    `json:"source,omitempty"` // local | oidc
	OIDCSubject        string    `json:"oidc_subject,omitempty"`
	SessionEpoch       uint64    `json:"session_epoch,omitempty"`
	Groups             []string  `json:"groups,omitempty"`
	CreatedAt          time.Time `json:"created_at,omitempty"`
}

// UserView is the safe shape for pages. It never carries the password hash or
// the provider subject.
type UserView struct {
	ID                 string
	Username           string
	Name               string
	Email              string
	HasPassword        bool
	MustChangePassword bool
	Admin              bool
	Disabled           bool
	Source             string
	Groups             []string
	CreatedAt          time.Time
}

func (u User) view() UserView {
	return UserView{
		ID: u.ID, Username: u.Username, Name: u.Name, Email: u.Email,
		HasPassword:        u.PasswordHash != "",
		MustChangePassword: u.MustChangePassword, Admin: u.Admin,
		Disabled: u.Disabled, Source: u.Source,
		Groups: append([]string(nil), u.Groups...), CreatedAt: u.CreatedAt,
	}
}

// Group is an orchestrator group. OIDC groups are created and their membership
// synced from the provider; local groups are managed only in the console.
type Group struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Source string `json:"source,omitempty"` // local | oidc
	// Admin makes every member an orchestrator administrator. The initial
	// local admin is flagged on the user instead.
	Admin bool `json:"admin,omitempty"`
}

// Principal is the authenticated user with resolved group membership.
type Principal struct {
	User   UserView
	Groups []Group
	Admin  bool
}

type principalKey struct{}

// WithPrincipal stores p on the request context.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFromContext returns the authenticated principal.
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

type file struct {
	Username           string      `json:"username,omitempty"`
	PasswordHash       string      `json:"password_hash,omitempty"`
	LocalLoginDisabled bool        `json:"local_login_disabled,omitempty"`
	OIDC               *OIDCConfig `json:"oidc,omitempty"`
	Users              []User      `json:"users,omitempty"`
	Groups             []Group     `json:"groups,omitempty"`
	// SessionGeneration invalidates every issued session when it changes:
	// password set or changed, local login toggled, credential reset.
	SessionGeneration uint64 `json:"session_generation,omitempty"`
	// RevokedSessions holds logged-out session IDs until their expiry.
	RevokedSessions map[string]time.Time `json:"revoked_sessions,omitempty"`
}

// Status is the safe settings-page view.
type Status struct {
	NeedsSetup     bool
	Username       string
	LocalDisabled  bool
	OIDCConfigured bool
	OIDCActive     bool
	OIDCManaged    bool
	OIDCIssuer     string
	OIDCClientID   string
	OIDCRedirect   string
	OIDCSecretSet  bool
}

// Manager owns the auth file and session checks.
type Logger func(event string, fields map[string]any)

type Manager struct {
	path       string
	sessionKey []byte
	secure     bool
	now        func() time.Time
	logger     Logger

	mu          sync.RWMutex
	cfg         file
	oidcActive  bool
	oidcManaged bool
	dummyHash   string

	loginPage    *template.Template
	setupPage    *template.Template
	passwordPage *template.Template

	// setupCode must accompany the first-run setup form. It is printed to
	// the log only, so reaching /auth/setup over the network is not enough.
	setupCode string

	failMu   sync.Mutex
	failures map[string]*failureWindow
	hashSem  chan struct{}
}

type failureWindow struct {
	count          int
	start          time.Time
	throttleLogged bool
}

func New(path string, sessionKey []byte, secure bool) (*Manager, error) {
	return newManager(path, sessionKey, secure, false)
}

// NewForRecovery tolerates an auth file with users but no active administrator.
// The caller must immediately run the configured recovery action.
func NewForRecovery(path string, sessionKey []byte, secure bool) (*Manager, error) {
	return newManager(path, sessionKey, secure, true)
}

func newManager(path string, sessionKey []byte, secure, allowHeadless bool) (*Manager, error) {
	if path == "" {
		return nil, errors.New("authn: auth file path is required")
	}
	if len(sessionKey) < 32 {
		return nil, errors.New("authn: session key must be at least 32 bytes")
	}
	m := &Manager{
		path:         path,
		sessionKey:   sessionKey,
		secure:       secure,
		now:          time.Now,
		loginPage:    template.Must(template.New("login").Parse(loginTemplate)),
		setupPage:    template.Must(template.New("setup").Parse(setupTemplate)),
		passwordPage: template.Must(template.New("password").Parse(passwordTemplate)),
		failures:     make(map[string]*failureWindow),
		hashSem:      make(chan struct{}, maxConcurrentHashes),
	}
	if err := m.load(allowHeadless); err != nil {
		return nil, err
	}
	// A valid dummy hash keeps username probing out of the timing signal.
	dummyPass := make([]byte, 16)
	if _, err := rand.Read(dummyPass); err != nil {
		return nil, err
	}
	dummyHash, err := m.hash(base64.RawURLEncoding.EncodeToString(dummyPass))
	if err != nil {
		return nil, err
	}
	m.dummyHash = dummyHash
	if m.NeedsSetup() {
		if err := m.newSetupCode(); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// SetupCode returns the one-time code the first-run form requires, or "" once
// an administrator exists. The caller prints it to the operator's log.
func (m *Manager) SetupCode() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.setupCode
}

func (m *Manager) newSetupCode() error {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	code := fmt.Sprintf("%x-%x-%x-%x", b[0:2], b[2:4], b[4:6], b[6:8])
	m.mu.Lock()
	m.setupCode = code
	m.mu.Unlock()
	return nil
}

func (m *Manager) SetLogger(logger Logger) { m.logger = logger }

func auditUsername(raw string) string {
	text := strings.TrimSpace(strings.ToValidUTF8(raw, ""))
	const limit = 128
	if len(text) <= limit {
		return text
	}
	var out strings.Builder
	for _, r := range text {
		n := utf8.RuneLen(r)
		if n < 0 {
			n = 1
		}
		if out.Len()+n > limit {
			break
		}
		out.WriteRune(r)
	}
	return out.String()
}

func (m *Manager) log(event, username string) {
	if m.logger == nil {
		return
	}
	m.logger(event, map[string]any{"actor": auditUsername(username)})
}

func (m *Manager) load(allowHeadless bool) error {
	data, err := os.ReadFile(m.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("authn: read auth file: %w", err)
	}
	var cfg file
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("authn: parse auth file: %w", err)
	}
	// Migrate the original single administrator into the users list.
	changed := false
	if len(cfg.Users) == 0 && cfg.Username != "" && cfg.PasswordHash != "" {
		cfg.Users = []User{{
			ID: "u_admin", Username: cfg.Username, PasswordHash: cfg.PasswordHash,
			Admin: true, Source: "local", CreatedAt: m.now(),
		}}
		changed = true
	}
	// Every account needs a stable, unique database ID. Backfill files written
	// before IDs existed, and repair any duplicate by minting a fresh one.
	seen := make(map[string]bool, len(cfg.Users))
	for i := range cfg.Users {
		id := strings.TrimSpace(cfg.Users[i].ID)
		if id == "" || seen[id] {
			for {
				id = newID("u_")
				if !seen[id] {
					break
				}
			}
			cfg.Users[i].ID = id
			changed = true
		}
		seen[id] = true
	}
	// Never leave the instance without an administrator.
	hasAdmin := false
	for _, u := range cfg.Users {
		if u.Admin && !u.Disabled {
			hasAdmin = true
			break
		}
	}
	if !hasAdmin {
		adminGroups := make(map[string]bool)
		for _, g := range cfg.Groups {
			if g.Admin {
				adminGroups[g.ID] = true
			}
		}
		for _, u := range cfg.Users {
			if u.Disabled {
				continue
			}
			for _, gid := range u.Groups {
				if adminGroups[gid] {
					hasAdmin = true
					break
				}
			}
			if hasAdmin {
				break
			}
		}
	}
	if !hasAdmin && len(cfg.Users) > 0 && !allowHeadless {
		return errors.New("authn: no active administrator; restore one in auth.json or start with DIY_ORCH_RESET_LOCAL_PASSWORD=1")
	}
	m.cfg = cfg
	if changed {
		if err := m.saveLocked(); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) saveLocked() error {
	data, err := json.MarshalIndent(m.cfg, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(m.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".auth-*.json.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, m.path)
}

func (m *Manager) Status() Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s := Status{
		NeedsSetup:     !m.hasLocalAdminCredentialLocked(),
		Username:       m.primaryUsernameLocked(),
		LocalDisabled:  m.cfg.LocalLoginDisabled,
		OIDCConfigured: m.cfg.OIDC != nil,
		OIDCActive:     m.oidcActive,
		OIDCManaged:    m.oidcManaged,
	}
	if m.cfg.OIDC != nil {
		s.OIDCIssuer = m.cfg.OIDC.IssuerURL
		s.OIDCClientID = m.cfg.OIDC.ClientID
		s.OIDCRedirect = m.cfg.OIDC.RedirectURL
		s.OIDCSecretSet = m.cfg.OIDC.ClientSecret != ""
	}
	return s
}

func (m *Manager) primaryUsernameLocked() string {
	for _, u := range m.cfg.Users {
		if u.Admin {
			return u.Username
		}
	}
	if len(m.cfg.Users) > 0 {
		return m.cfg.Users[0].Username
	}
	return ""
}

func (m *Manager) OIDCConfig() *OIDCConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.cfg.OIDC == nil {
		return nil
	}
	cp := *m.cfg.OIDC
	return &cp
}

func (m *Manager) SetOIDCActive(active bool) {
	m.mu.Lock()
	m.oidcActive = active
	m.mu.Unlock()
}

func (m *Manager) SetOIDCManaged(managed bool) {
	m.mu.Lock()
	m.oidcManaged = managed
	m.mu.Unlock()
}

// Users returns every account without password material.
func (m *Manager) Users() []UserView {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]UserView, 0, len(m.cfg.Users))
	for _, u := range m.cfg.Users {
		out = append(out, u.view())
	}
	return out
}

// User returns one account without password material.
func (m *Manager) User(id string) (UserView, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, u := range m.cfg.Users {
		if u.ID == id {
			return u.view(), true
		}
	}
	return UserView{}, false
}

// Groups returns every group in stable name order.
func (m *Manager) Groups() []Group {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := append([]Group(nil), m.cfg.Groups...)
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

// Group returns one group.
func (m *Manager) Group(id string) (Group, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, g := range m.cfg.Groups {
		if g.ID == id {
			return g, true
		}
	}
	return Group{}, false
}

// CreateUser adds a local account. A temporary password forces a change on
// first sign-in.
func (m *Manager) CreateUser(username, name, email, password string, admin, temporary bool) (UserView, error) {
	username, err := validUsername(username)
	if err != nil {
		return UserView{}, err
	}
	if len(password) < minPassword {
		return UserView{}, fmt.Errorf("password must be at least %d characters", minPassword)
	}
	hash, err := m.hash(password)
	if err != nil {
		return UserView{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.usernameTakenLocked(username, "") {
		return UserView{}, fmt.Errorf("username %q already exists", username)
	}
	u := User{
		ID: m.newUserIDLocked(), Username: username, Name: strings.TrimSpace(name),
		Email: normalizeEmail(email), PasswordHash: hash,
		MustChangePassword: temporary, Admin: admin, Source: "local",
		CreatedAt: m.now(),
	}
	m.cfg.Users = append(m.cfg.Users, u)
	if err := m.saveLocked(); err != nil {
		m.cfg.Users = m.cfg.Users[:len(m.cfg.Users)-1]
		return UserView{}, err
	}
	return u.view(), nil
}

// UpdateUser changes the profile and the admin/disabled flags. It refuses to
// remove the last active administrator.
func (m *Manager) UpdateUser(id, name, email string, admin, disabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := m.userIndexLocked(id)
	if idx < 0 {
		return errors.New("user not found")
	}
	old := m.cfg.Users[idx]
	m.cfg.Users[idx].Name = strings.TrimSpace(name)
	m.cfg.Users[idx].Email = normalizeEmail(email)
	m.cfg.Users[idx].Admin = admin
	m.cfg.Users[idx].Disabled = disabled
	if !m.effectiveAdminExistsLocked() {
		m.cfg.Users[idx] = old
		return errors.New("at least one administrator is required")
	}
	if err := m.saveLocked(); err != nil {
		m.cfg.Users[idx] = old
		return err
	}
	return nil
}

// DeleteUser removes an account and its group memberships.
func (m *Manager) DeleteUser(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := m.userIndexLocked(id)
	if idx < 0 {
		return errors.New("user not found")
	}
	old := append([]User(nil), m.cfg.Users...)
	m.cfg.Users = append(m.cfg.Users[:idx], m.cfg.Users[idx+1:]...)
	if !m.effectiveAdminExistsLocked() {
		m.cfg.Users = old
		return errors.New("at least one administrator is required")
	}
	if err := m.saveLocked(); err != nil {
		m.cfg.Users = old
		return err
	}
	return nil
}

// ResetUserPassword sets a new password, optionally forcing another change.
func (m *Manager) ResetUserPassword(id, password string, temporary bool) error {
	if len(password) < minPassword {
		return fmt.Errorf("password must be at least %d characters", minPassword)
	}
	hash, err := m.hash(password)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := m.userIndexLocked(id)
	if idx < 0 {
		return errors.New("user not found")
	}
	m.cfg.Users[idx].PasswordHash = hash
	m.cfg.Users[idx].MustChangePassword = temporary
	// A reset invalidates this user's sessions. The source conversion is an
	// explicit administrative choice; keep it, but do not end other users.
	m.cfg.Users[idx].SessionEpoch++
	if m.cfg.Users[idx].Source == "oidc" && m.cfg.Users[idx].PasswordHash != "" {
		m.cfg.Users[idx].Source = "local"
	}
	return m.saveLocked()
}

// SetUserGroups replaces the user's group list.
func (m *Manager) SetUserGroups(id string, groupIDs []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := m.userIndexLocked(id)
	if idx < 0 {
		return errors.New("user not found")
	}
	seen := make(map[string]bool, len(groupIDs))
	clean := make([]string, 0, len(groupIDs))
	for _, gid := range groupIDs {
		if seen[gid] {
			continue
		}
		if m.groupIndexLocked(gid) < 0 {
			return fmt.Errorf("group %q not found", gid)
		}
		seen[gid] = true
		clean = append(clean, gid)
	}
	old := append([]string(nil), m.cfg.Users[idx].Groups...)
	m.cfg.Users[idx].Groups = clean
	if !m.effectiveAdminExistsLocked() {
		m.cfg.Users[idx].Groups = old
		return errors.New("at least one administrator is required")
	}
	return m.saveLocked()
}

// CreateGroup adds a local group.
func (m *Manager) CreateGroup(name string, admin bool) (Group, error) {
	name = strings.TrimSpace(name)
	if len(name) < 2 || len(name) > 64 {
		return Group{}, errors.New("group name must be 2 to 64 characters")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.groupNameTakenLocked(name, "") {
		return Group{}, fmt.Errorf("group %q already exists", name)
	}
	g := Group{ID: newID("g_"), Name: name, Source: "local", Admin: admin}
	m.cfg.Groups = append(m.cfg.Groups, g)
	if err := m.saveLocked(); err != nil {
		m.cfg.Groups = m.cfg.Groups[:len(m.cfg.Groups)-1]
		return Group{}, err
	}
	return g, nil
}

// UpdateGroup renames a group and sets the admin flag.
func (m *Manager) UpdateGroup(id, name string, admin bool) error {
	name = strings.TrimSpace(name)
	if len(name) < 2 || len(name) > 64 {
		return errors.New("group name must be 2 to 64 characters")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := m.groupIndexLocked(id)
	if idx < 0 {
		return errors.New("group not found")
	}
	if m.groupNameTakenLocked(name, id) {
		return fmt.Errorf("group %q already exists", name)
	}
	old := m.cfg.Groups[idx]
	m.cfg.Groups[idx].Name = name
	m.cfg.Groups[idx].Admin = admin
	if !m.effectiveAdminExistsLocked() {
		m.cfg.Groups[idx] = old
		return errors.New("at least one administrator is required")
	}
	return m.saveLocked()
}

// DeleteGroup removes a group and every membership reference.
func (m *Manager) DeleteGroup(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := m.groupIndexLocked(id)
	if idx < 0 {
		return errors.New("group not found")
	}
	oldGroups := append([]Group(nil), m.cfg.Groups...)
	members := make([]string, 0)
	for _, u := range m.cfg.Users {
		if containsString(u.Groups, id) {
			members = append(members, u.ID)
		}
	}
	m.cfg.Groups = append(m.cfg.Groups[:idx], m.cfg.Groups[idx+1:]...)
	for i := range m.cfg.Users {
		m.cfg.Users[i].Groups = withoutString(m.cfg.Users[i].Groups, id)
	}
	if !m.effectiveAdminExistsLocked() {
		m.cfg.Groups = oldGroups
		for i := range m.cfg.Users {
			if containsString(members, m.cfg.Users[i].ID) {
				m.cfg.Users[i].Groups = append(m.cfg.Users[i].Groups, id)
			}
		}
		return errors.New("at least one administrator is required")
	}
	return m.saveLocked()
}

// SetGroupMembers replaces a group's membership. It is the reverse direction
// of SetUserGroups and keeps the same invariant.
func (m *Manager) SetGroupMembers(id string, userIDs []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.groupIndexLocked(id) < 0 {
		return errors.New("group not found")
	}
	want := make(map[string]bool, len(userIDs))
	for _, uid := range userIDs {
		if m.userIndexLocked(uid) < 0 {
			return fmt.Errorf("user %q not found", uid)
		}
		want[uid] = true
	}
	before := make(map[string]bool, len(m.cfg.Users))
	for _, u := range m.cfg.Users {
		before[u.ID] = containsString(u.Groups, id)
	}
	for i := range m.cfg.Users {
		has := containsString(m.cfg.Users[i].Groups, id)
		if want[m.cfg.Users[i].ID] && !has {
			m.cfg.Users[i].Groups = append(m.cfg.Users[i].Groups, id)
		}
		if !want[m.cfg.Users[i].ID] && has {
			m.cfg.Users[i].Groups = withoutString(m.cfg.Users[i].Groups, id)
		}
	}
	if !m.effectiveAdminExistsLocked() {
		for i := range m.cfg.Users {
			has := containsString(m.cfg.Users[i].Groups, id)
			if before[m.cfg.Users[i].ID] && !has {
				m.cfg.Users[i].Groups = append(m.cfg.Users[i].Groups, id)
			}
			if !before[m.cfg.Users[i].ID] && has {
				m.cfg.Users[i].Groups = withoutString(m.cfg.Users[i].Groups, id)
			}
		}
		return errors.New("at least one administrator is required")
	}
	return m.saveLocked()
}

// Principal resolves a user and their effective admin flag. A disabled or
// missing account has no principal, so an existing cookie stops working.
func (m *Manager) Principal(userID string) (Principal, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	idx := m.userIndexLocked(userID)
	if idx < 0 || m.cfg.Users[idx].Disabled {
		return Principal{}, false
	}
	u := m.cfg.Users[idx]
	p := Principal{User: u.view(), Admin: u.Admin}
	for _, gid := range u.Groups {
		for _, g := range m.cfg.Groups {
			if g.ID == gid {
				p.Groups = append(p.Groups, g)
				if g.Admin {
					p.Admin = true
				}
			}
		}
	}
	return p, true
}

// PrincipalForSubject resolves either a user ID or a username, which keeps
// pre-upgrade cookies working.
func (m *Manager) PrincipalForSubject(subject string) (Principal, bool) {
	if p, ok := m.Principal(subject); ok {
		return p, true
	}
	m.mu.RLock()
	id := ""
	for _, u := range m.cfg.Users {
		if strings.EqualFold(u.Username, subject) {
			id = u.ID
			break
		}
	}
	m.mu.RUnlock()
	if id == "" {
		return Principal{}, false
	}
	return m.Principal(id)
}

// ProvisionOIDC creates or updates the account for an Authentik identity and
// syncs OIDC-sourced memberships. Local group assignments are left alone.
func (m *Manager) ProvisionOIDC(subject, email, name string, oidcGroups []string, emailVerified bool) (string, error) {
	if strings.TrimSpace(subject) == "" {
		return "", errors.New("OIDC subject is empty")
	}
	email = normalizeEmail(email)
	m.mu.Lock()
	defer m.mu.Unlock()

	idx := -1
	for i, u := range m.cfg.Users {
		if u.OIDCSubject == subject {
			idx = i
			break
		}
	}
	// Match the provider subject first. A verified email may link an existing
	// local account, but an unverified email never does, and an account that
	// is already linked to another subject is never re-linked. Roles stay on
	// the local user ID and its groups; the email is only the linking key.
	if idx < 0 && emailVerified && email != "" {
		for i, u := range m.cfg.Users {
			if u.OIDCSubject == "" && normalizeEmail(u.Email) == email {
				idx = i
				break
			}
		}
	}
	if idx < 0 {
		username := usernameFromEmail(email)
		if username == "" {
			username = "user"
		}
		base := username
		for n := 2; m.usernameTakenLocked(username, ""); n++ {
			username = fmt.Sprintf("%s%d", base, n)
		}
		m.cfg.Users = append(m.cfg.Users, User{
			ID: m.newUserIDLocked(), Username: username, Name: strings.TrimSpace(name),
			Email: email, Source: "oidc", OIDCSubject: subject, CreatedAt: m.now(),
		})
		idx = len(m.cfg.Users) - 1
	} else {
		m.cfg.Users[idx].OIDCSubject = subject
		if m.cfg.Users[idx].Email == "" {
			m.cfg.Users[idx].Email = email
		}
		if strings.TrimSpace(m.cfg.Users[idx].Name) == "" {
			m.cfg.Users[idx].Name = strings.TrimSpace(name)
		}
	}
	u := &m.cfg.Users[idx]
	if u.Disabled {
		return "", errors.New("this account is disabled")
	}

	desired := make(map[string]bool)
	for _, raw := range oidcGroups {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		gidx := m.oidcGroupNameIndexLocked(name)
		if gidx < 0 {
			if local := m.groupNameIndexLocked(name); local >= 0 && m.cfg.Groups[local].Source != "oidc" {
				m.log("oidc_group_collision", u.Username)
				continue
			}
			m.cfg.Groups = append(m.cfg.Groups, Group{ID: newID("g_"), Name: name, Source: "oidc"})
			gidx = len(m.cfg.Groups) - 1
		}
		desired[m.cfg.Groups[gidx].ID] = true
	}
	for _, gid := range append([]string(nil), u.Groups...) {
		gidx := m.groupIndexLocked(gid)
		if gidx >= 0 && m.cfg.Groups[gidx].Source == "oidc" && !desired[gid] {
			u.Groups = withoutString(u.Groups, gid)
		}
	}
	for gid := range desired {
		if !containsString(u.Groups, gid) {
			u.Groups = append(u.Groups, gid)
		}
	}
	if err := m.saveLocked(); err != nil {
		return "", err
	}
	return u.ID, nil
}

func (m *Manager) userIndexLocked(id string) int {
	for i, u := range m.cfg.Users {
		if u.ID == id {
			return i
		}
	}
	return -1
}

func (m *Manager) groupIndexLocked(id string) int {
	for i, g := range m.cfg.Groups {
		if g.ID == id {
			return i
		}
	}
	return -1
}

func (m *Manager) groupNameIndexLocked(name string) int {
	for i, g := range m.cfg.Groups {
		if strings.EqualFold(g.Name, name) {
			return i
		}
	}
	return -1
}

func (m *Manager) oidcGroupNameIndexLocked(name string) int {
	for i, g := range m.cfg.Groups {
		if g.Source == "oidc" && strings.EqualFold(g.Name, name) {
			return i
		}
	}
	return -1
}

func (m *Manager) usernameTakenLocked(username, exceptID string) bool {
	for _, u := range m.cfg.Users {
		if u.ID != exceptID && strings.EqualFold(u.Username, username) {
			return true
		}
	}
	return false
}

func (m *Manager) groupNameTakenLocked(name, exceptID string) bool {
	for _, g := range m.cfg.Groups {
		if g.ID != exceptID && strings.EqualFold(g.Name, name) {
			return true
		}
	}
	return false
}

func (m *Manager) activeUserAdminsLocked() int {
	n := 0
	for _, u := range m.cfg.Users {
		if u.Admin && !u.Disabled {
			n++
		}
	}
	return n
}

// effectiveAdminExistsLocked counts user admins and members of admin groups.
func (m *Manager) effectiveAdminExistsLocked() bool {
	if m.activeUserAdminsLocked() > 0 {
		return true
	}
	for _, g := range m.cfg.Groups {
		if !g.Admin {
			continue
		}
		for _, u := range m.cfg.Users {
			if u.Disabled {
				continue
			}
			for _, gid := range u.Groups {
				if gid == g.ID {
					return true
				}
			}
		}
	}
	return false
}

func validUsername(username string) (string, error) {
	username = strings.TrimSpace(username)
	if len(username) < 3 || len(username) > 64 {
		return "", errors.New("username must be 3 to 64 characters")
	}
	for _, r := range username {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-' {
			continue
		}
		return "", errors.New("username may only use letters, digits, dot, underscore and dash")
	}
	return username, nil
}

func usernameFromEmail(email string) string {
	local, _, _ := strings.Cut(email, "@")
	local = strings.ToLower(strings.TrimSpace(local))
	var b strings.Builder
	for _, r := range local {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) < 3 {
		return ""
	}
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func withoutString(list []string, drop string) []string {
	out := list[:0]
	for _, v := range list {
		if v != drop {
			out = append(out, v)
		}
	}
	return out
}

func newID(prefix string) string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic("authn: crypto/rand failed: " + err.Error())
	}
	return prefix + hex.EncodeToString(b)
}

// newUserIDLocked mints a user ID that is not already present. Callers hold
// m.mu, so two creates cannot race onto the same value.
func (m *Manager) newUserIDLocked() string {
	for {
		id := newID("u_")
		found := false
		for _, u := range m.cfg.Users {
			if u.ID == id {
				found = true
				break
			}
		}
		if !found {
			return id
		}
	}
}

func (m *Manager) NeedsSetup() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return !m.hasLocalAdminCredentialLocked()
}

func (m *Manager) hasLocalAdminCredentialLocked() bool {
	for _, u := range m.cfg.Users {
		if u.Admin && !u.Disabled && u.PasswordHash != "" {
			return true
		}
	}
	return false
}

// ClearLocalPassword removes every local password and reopens onboarding. OIDC
// accounts and group membership stay intact. This is the emergency recovery
// path, not routine user management.
func (m *Manager) ClearLocalPassword() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.cfg.Users {
		m.cfg.Users[i].PasswordHash = ""
		m.cfg.Users[i].MustChangePassword = false
	}
	m.cfg.Username = ""
	m.cfg.PasswordHash = ""
	m.cfg.LocalLoginDisabled = false
	m.cfg.SessionGeneration++
	if err := m.saveLocked(); err != nil {
		return err
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	m.setupCode = fmt.Sprintf("%x-%x-%x-%x", b[0:2], b[2:4], b[4:6], b[6:8])
	return nil
}

// SetPassword sets the primary administrator credential. It is used by the
// first-run setup and recovery flows; routine accounts use CreateUser.
func (m *Manager) SetPassword(username, password string) error {
	return m.setPassword(username, password, false)
}

func (m *Manager) setPassword(username, password string, initial bool) error {
	username, err := validUsername(username)
	if err != nil {
		return err
	}
	if len(password) < minPassword {
		return fmt.Errorf("password must be at least %d characters", minPassword)
	}
	hash, err := m.hash(password)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if initial && m.hasLocalAdminCredentialLocked() {
		return errSetupDone
	}
	idx := -1
	for i, u := range m.cfg.Users {
		if strings.EqualFold(u.Username, username) {
			idx = i
			break
		}
	}
	if idx < 0 {
		m.cfg.Users = append(m.cfg.Users, User{
			ID: m.newUserIDLocked(), Username: username, PasswordHash: hash,
			Admin: true, Source: "local", CreatedAt: m.now(),
		})
	} else {
		m.cfg.Users[idx].PasswordHash = hash
		m.cfg.Users[idx].Admin = true
		m.cfg.Users[idx].Disabled = false
		if m.cfg.Users[idx].Source == "" {
			m.cfg.Users[idx].Source = "local"
		}
	}
	m.cfg.Username = username
	m.cfg.PasswordHash = hash
	m.cfg.SessionGeneration++
	if err := m.saveLocked(); err != nil {
		return err
	}
	m.setupCode = ""
	return nil
}

var errSetupDone = errors.New("an administrator already exists")

// hash and verify run PBKDF2 under the concurrency cap.
func (m *Manager) hash(password string) (string, error) {
	m.hashSem <- struct{}{}
	defer func() { <-m.hashSem }()
	return hashPassword(password)
}

func (m *Manager) verify(encoded, password string) bool {
	m.hashSem <- struct{}{}
	defer func() { <-m.hashSem }()
	return verifyPassword(encoded, password)
}

// throttled reports whether client has used up its failed attempts.
func (m *Manager) throttled(client string) bool {
	m.failMu.Lock()
	defer m.failMu.Unlock()
	f := m.failures[client]
	if f == nil {
		return false
	}
	if m.now().Sub(f.start) > loginWindow {
		delete(m.failures, client)
		return false
	}
	return f.count >= maxLoginFailures
}

func (m *Manager) recordFailure(client string) {
	m.failMu.Lock()
	defer m.failMu.Unlock()
	m.failureWindowLocked(client).count++
}

// reserveAttempt counts a sign-in attempt before the password is hashed, so
// parallel requests cannot all pass the limit while the first is still being
// checked. A successful sign-in clears the count.
func (m *Manager) reserveAttempt(client string) (bool, bool) {
	m.failMu.Lock()
	defer m.failMu.Unlock()
	f := m.failureWindowLocked(client)
	if f.count >= maxLoginFailures {
		first := !f.throttleLogged
		f.throttleLogged = true
		return false, first
	}
	f.count++
	return true, false
}

func (m *Manager) failureWindowLocked(client string) *failureWindow {
	now := m.now()
	if len(m.failures) > 10000 {
		for k, f := range m.failures {
			if now.Sub(f.start) > loginWindow {
				delete(m.failures, k)
			}
		}
	}
	f := m.failures[client]
	if f == nil || now.Sub(f.start) > loginWindow {
		f = &failureWindow{start: now}
		m.failures[client] = f
	}
	return f
}

func (m *Manager) clearFailures(client string) {
	m.failMu.Lock()
	delete(m.failures, client)
	m.failMu.Unlock()
}

func clientHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ChangePassword changes the primary administrator password. Routine accounts
// use ChangeUserPassword with the signed-in user ID.
func (m *Manager) ChangePassword(current, password string) error {
	m.mu.RLock()
	id := ""
	for _, u := range m.cfg.Users {
		if u.Admin && !u.Disabled {
			id = u.ID
			break
		}
	}
	m.mu.RUnlock()
	if id == "" {
		return errors.New("no local administrator")
	}
	return m.ChangeUserPassword(id, current, password)
}

// ChangeUserPassword verifies the current password and replaces it. It also
// clears the first-login flag.
func (m *Manager) ChangeUserPassword(userID, current, password string) error {
	if len(password) < minPassword {
		return fmt.Errorf("password must be at least %d characters", minPassword)
	}
	m.mu.RLock()
	idx := m.userIndexLocked(userID)
	if idx < 0 {
		m.mu.RUnlock()
		return errors.New("user not found")
	}
	hash := m.cfg.Users[idx].PasswordHash
	m.mu.RUnlock()
	if hash == "" || !m.verify(hash, current) {
		return errors.New("current password is incorrect")
	}
	newHash, err := m.hash(password)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	idx = m.userIndexLocked(userID)
	if idx < 0 {
		return errors.New("user not found")
	}
	m.cfg.Users[idx].PasswordHash = newHash
	m.cfg.Users[idx].MustChangePassword = false
	// A credential change ends this user's sessions. The caller mints a fresh
	// session for the actor; other users stay signed in.
	m.cfg.Users[idx].SessionEpoch++
	return m.saveLocked()
}

// authenticate checks a local username and password. A valid dummy hash is
// verified for unknown or OIDC-only accounts so timing does not reveal them.
func (m *Manager) authenticate(username, password string) (User, bool) {
	m.mu.RLock()
	var found User
	okFound := false
	for i := range m.cfg.Users {
		if strings.EqualFold(m.cfg.Users[i].Username, username) {
			found = m.cfg.Users[i]
			okFound = true
			break
		}
	}
	hash := m.dummyHash
	if okFound && found.PasswordHash != "" {
		hash = found.PasswordHash
	}
	m.mu.RUnlock()
	ok := m.verify(hash, password)
	if !ok || !okFound || found.PasswordHash == "" || found.Disabled {
		return User{}, false
	}
	return found, true
}

func (m *Manager) SetLocalDisabled(disabled bool, oidcActive bool) error {
	if disabled && !oidcActive {
		return errors.New("enable and activate OIDC before disabling local login")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cfg.LocalLoginDisabled != disabled {
		m.cfg.SessionGeneration++
	}
	m.cfg.LocalLoginDisabled = disabled
	return m.saveLocked()
}

func (m *Manager) SaveOIDC(cfg OIDCConfig) error {
	if !validURL(cfg.IssuerURL) || !validURL(cfg.RedirectURL) {
		return errors.New("OIDC issuer and redirect URL must be HTTPS or loopback HTTP")
	}
	if strings.TrimSpace(cfg.ClientID) == "" {
		return errors.New("OIDC client ID is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if cfg.ClientSecret == "" && m.cfg.OIDC != nil {
		cfg.ClientSecret = m.cfg.OIDC.ClientSecret
	}
	if cfg.ClientSecret == "" {
		return errors.New("OIDC client secret is required")
	}
	m.cfg.OIDC = &cfg
	return m.saveLocked()
}

func validURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func hashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iter, pbkdf2KeyLen)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdf2Iter,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

func verifyPassword(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	var iter int
	if _, err := fmt.Sscanf(parts[1], "%d", &iter); err != nil || iter < 1 || iter > 2_000_000 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iter, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

// Register installs the local setup, login and logout routes on a mux.
func (m *Manager) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/login", m.LoginPageHandler)
	mux.HandleFunc("POST /auth/login", m.loginPostHandler)
	mux.HandleFunc("GET /auth/setup", m.setupPageHandler)
	mux.HandleFunc("POST /auth/setup", m.setupPostHandler)
	mux.HandleFunc("GET /auth/password", m.passwordPageHandler)
	mux.HandleFunc("POST /auth/password", m.passwordPostHandler)
	mux.HandleFunc("POST /auth/logout", m.logoutHandler)
}

// Handler serves the same routes as a standalone handler (used by tests).
func (m *Manager) Handler() http.Handler {
	mux := http.NewServeMux()
	m.Register(mux)
	return mux
}

func (m *Manager) loginPageHandler(w http.ResponseWriter, r *http.Request) {
	m.renderPage(w, r, m.loginPage, pageData{
		Title: "Sign in", OIDC: m.Status().OIDCActive,
		LocalDisabled: m.Status().LocalDisabled,
	})
}

func (m *Manager) loginPostHandler(w http.ResponseWriter, r *http.Request) {
	if !m.checkCSRF(r) {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return
	}
	status := m.Status()
	if status.LocalDisabled {
		http.Error(w, "local login is disabled", http.StatusForbidden)
		return
	}
	client := clientHost(r)
	if ok, first := m.reserveAttempt(client); !ok {
		if first {
			m.log("admin_login_throttled", r.FormValue("username"))
		}
		w.Header().Set("Retry-After", fmt.Sprint(int(loginWindow.Seconds())))
		http.Error(w, "too many failed sign-in attempts; try again later", http.StatusTooManyRequests)
		return
	}
	formUser := strings.TrimSpace(r.FormValue("username"))
	formPass := r.FormValue("password")
	user, ok := m.authenticate(formUser, formPass)
	if !ok {
		m.log("admin_login_failed", formUser)
		m.renderPage(w, r, m.loginPage, pageData{
			Title: "Sign in", Username: formUser, Error: "Invalid username or password.",
			OIDC: m.Status().OIDCActive, LocalDisabled: status.LocalDisabled,
		})
		return
	}
	m.clearFailures(client)
	m.log("admin_login", user.Username)
	m.setSession(w, user.ID, user.Email)
	if user.MustChangePassword {
		http.Redirect(w, r, "/auth/password", http.StatusFound)
		return
	}
	http.Redirect(w, r, "/", http.StatusFound)
}

func (m *Manager) setupPageHandler(w http.ResponseWriter, r *http.Request) {
	if !m.NeedsSetup() {
		http.Redirect(w, r, "/auth/login", http.StatusFound)
		return
	}
	m.renderPage(w, r, m.setupPage, pageData{Title: "Create administrator"})
}

func (m *Manager) setupPostHandler(w http.ResponseWriter, r *http.Request) {
	if !m.NeedsSetup() {
		http.Redirect(w, r, "/auth/login", http.StatusFound)
		return
	}
	if !m.checkCSRF(r) {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return
	}
	client := clientHost(r)
	if m.throttled(client) {
		http.Error(w, "too many failed setup attempts; try again later", http.StatusTooManyRequests)
		return
	}
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	confirm := r.FormValue("confirm")
	code := strings.TrimSpace(r.FormValue("setup_code"))
	want := m.SetupCode()
	if want == "" || subtle.ConstantTimeCompare([]byte(code), []byte(want)) != 1 {
		m.recordFailure(client)
		m.log("admin_setup_denied", username)
		m.renderPage(w, r, m.setupPage, pageData{Title: "Create administrator", Username: username,
			Error: "The setup code does not match. It is printed in the orchestrator log at startup."})
		return
	}
	if password != confirm {
		m.renderPage(w, r, m.setupPage, pageData{Title: "Create administrator", Username: username, Error: "Passwords do not match."})
		return
	}
	if err := m.setPassword(username, password, true); err != nil {
		if errors.Is(err, errSetupDone) {
			http.Redirect(w, r, "/auth/login", http.StatusFound)
			return
		}
		m.renderPage(w, r, m.setupPage, pageData{Title: "Create administrator", Username: username, Error: err.Error()})
		return
	}
	m.clearFailures(client)
	m.log("admin_setup", username)
	user, ok := m.authenticate(username, password)
	if !ok {
		http.Error(w, "account setup completed but sign-in failed", http.StatusInternalServerError)
		return
	}
	m.setSession(w, user.ID, user.Email)
	http.Redirect(w, r, "/", http.StatusFound)
}

func (m *Manager) passwordPageHandler(w http.ResponseWriter, r *http.Request) {
	s, ok := m.session(r)
	if !ok {
		http.Redirect(w, r, "/auth/login", http.StatusFound)
		return
	}
	p, ok := m.PrincipalForSubject(s.Subject)
	if !ok {
		http.Redirect(w, r, "/auth/login", http.StatusFound)
		return
	}
	m.renderPage(w, r, m.passwordPage, pageData{Title: "Change password", Username: p.User.Username})
}

func (m *Manager) passwordPostHandler(w http.ResponseWriter, r *http.Request) {
	if !m.checkCSRF(r) {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return
	}
	s, ok := m.session(r)
	if !ok {
		http.Redirect(w, r, "/auth/login", http.StatusFound)
		return
	}
	p, ok := m.PrincipalForSubject(s.Subject)
	if !ok {
		http.Redirect(w, r, "/auth/login", http.StatusFound)
		return
	}
	if r.PostFormValue("password") != r.PostFormValue("confirm") {
		m.renderPage(w, r, m.passwordPage, pageData{Title: "Change password", Username: p.User.Username, Error: "New passwords do not match."})
		return
	}
	if err := m.ChangeUserPassword(s.Subject, r.PostFormValue("current"), r.PostFormValue("password")); err != nil {
		m.renderPage(w, r, m.passwordPage, pageData{Title: "Change password", Username: p.User.Username, Error: err.Error()})
		return
	}
	if err := m.IssueSession(w, p.User.ID, p.User.Email); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	m.log("password_changed", p.User.Username)
	http.Redirect(w, r, "/", http.StatusFound)
}

func (m *Manager) logoutHandler(w http.ResponseWriter, r *http.Request) {
	if !m.checkCSRF(r) && !matchCSRF(r, ConsoleCSRFCookie) {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return
	}
	if s, ok := m.session(r); ok {
		if err := m.revoke(s); err != nil {
			http.Error(w, "could not end the session", http.StatusInternalServerError)
			return
		}
		m.log("admin_logout", s.Subject)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, Secure: m.secure, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/auth/login", http.StatusFound)
}

// LoginPageHandler lets the web server redirect to the setup page when needed.
func (m *Manager) LoginPageHandler(w http.ResponseWriter, r *http.Request) {
	if m.NeedsSetup() {
		http.Redirect(w, r, "/auth/setup", http.StatusFound)
		return
	}
	m.loginPageHandler(w, r)
}

// NewSessionValue signs a session for subject with a fresh ID and the current
// generation. OIDC sign-in uses it too, so every session can be revoked.
func (m *Manager) NewSessionValue(subject, email string) (string, error) {
	id, err := randomToken()
	if err != nil {
		return "", err
	}
	m.mu.RLock()
	gen := m.cfg.SessionGeneration
	// Accept a username as well as a user ID so pre-upgrade cookies and
	// tests that sign a username keep resolving to the account.
	uid, uemail := subject, email
	var epoch uint64
	for _, u := range m.cfg.Users {
		if u.ID == subject || strings.EqualFold(u.Username, subject) {
			uid = u.ID
			epoch = u.SessionEpoch
			if uemail == "" {
				uemail = u.Email
			}
			break
		}
	}
	m.mu.RUnlock()
	return websession.Sign(m.sessionKey, websession.Session{
		ID: id, Generation: gen, UserEpoch: epoch, Subject: uid, Email: uemail,
		Expiry: m.now().Add(sessionTTL),
	})
}

// IssueSession sets the session cookie for an authenticated subject.
func (m *Manager) IssueSession(w http.ResponseWriter, subject, email string) error {
	value, err := m.NewSessionValue(subject, email)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: value, Path: "/", HttpOnly: true,
		Secure: m.secure, SameSite: http.SameSiteLaxMode,
		MaxAge: int(sessionTTL.Seconds()),
	})
	return nil
}

func (m *Manager) setSession(w http.ResponseWriter, username, email string) {
	if err := m.IssueSession(w, username, email); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func (m *Manager) session(r *http.Request) (websession.Session, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return websession.Session{}, false
	}
	s, err := websession.Parse(m.sessionKey, c.Value)
	if err != nil || s.ID == "" {
		return websession.Session{}, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if s.Generation != m.cfg.SessionGeneration {
		return websession.Session{}, false
	}
	if _, revoked := m.cfg.RevokedSessions[s.ID]; revoked {
		return websession.Session{}, false
	}
	idx := m.userIndexLocked(s.Subject)
	if idx < 0 || m.cfg.Users[idx].Disabled || m.cfg.Users[idx].SessionEpoch != s.UserEpoch {
		return websession.Session{}, false
	}
	return s, true
}

// revoke records a logged-out session until it would have expired anyway.
func (m *Manager) revoke(s websession.Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if m.cfg.RevokedSessions == nil {
		m.cfg.RevokedSessions = make(map[string]time.Time)
	}
	for id, exp := range m.cfg.RevokedSessions {
		if now.After(exp) {
			delete(m.cfg.RevokedSessions, id)
		}
	}
	m.cfg.RevokedSessions[s.ID] = s.Expiry
	return m.saveLocked()
}

func (m *Manager) Middleware(next http.Handler) http.Handler {
	return m.require(next, false)
}

func (m *Manager) APIMiddleware(next http.Handler) http.Handler {
	return m.require(next, true)
}

func (m *Manager) require(next http.Handler, api bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m.NeedsSetup() {
			if api {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":"setup_required","message":"administrator setup required"}}`))
				return
			}
			http.Redirect(w, r, "/auth/setup", http.StatusFound)
			return
		}
		if s, ok := m.session(r); ok {
			p, ok := m.PrincipalForSubject(s.Subject)
			if !ok {
				http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, Secure: m.secure, SameSite: http.SameSiteLaxMode})
				if api {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"account is disabled or missing"}}`))
					return
				}
				http.Redirect(w, r, "/auth/login", http.StatusFound)
				return
			}
			if p.User.MustChangePassword && r.URL.Path != "/auth/password" {
				if api {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"error":{"code":"password_change_required","message":"change the temporary password first"}}`))
					return
				}
				http.Redirect(w, r, "/auth/password", http.StatusFound)
				return
			}
			ctx := oidcauth.WithSession(r.Context(), s)
			ctx = WithPrincipal(ctx, p)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		if api {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("WWW-Authenticate", `Bearer realm="diy-orchestrator"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"authentication required"}}`))
			return
		}
		http.Redirect(w, r, "/auth/login", http.StatusFound)
	})
}

type pageData struct {
	Title         string
	Username      string
	Error         string
	CSRF          string
	OIDC          bool
	LocalDisabled bool
}

func (m *Manager) renderPage(w http.ResponseWriter, r *http.Request, tmpl *template.Template, data pageData) {
	token, err := m.csrfToken(w, r)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	data.CSRF = token
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := tmpl.Execute(w, data); err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}

func (m *Manager) csrfToken(w http.ResponseWriter, r *http.Request) (string, error) {
	if c, err := r.Cookie(csrfCookie); err == nil && len(c.Value) >= 32 {
		return c.Value, nil
	}
	token, err := randomToken()
	if err != nil {
		return "", err
	}
	http.SetCookie(w, &http.Cookie{
		Name: csrfCookie, Value: token, Path: "/auth", HttpOnly: true,
		Secure: m.secure, SameSite: http.SameSiteStrictMode, MaxAge: 600,
	})
	return token, nil
}

func (m *Manager) checkCSRF(r *http.Request) bool {
	return matchCSRF(r, csrfCookie)
}

// matchCSRF compares the posted token with the named double-submit cookie.
func matchCSRF(r *http.Request, cookie string) bool {
	if err := r.ParseForm(); err != nil {
		return false
	}
	c, err := r.Cookie(cookie)
	if err != nil || c.Value == "" {
		return false
	}
	got := r.PostFormValue("csrf")
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(c.Value)) == 1
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

const loginTemplate = `<!doctype html>
<html lang="en" data-theme="dark">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Sign in - diy suite</title>
<link rel="stylesheet" href="/static/app.css">
<script src="/static/theme-init.js"></script>
</head>
<body class="auth-body">
<main class="auth-shell">
<section class="panel auth-card">
<div class="brand auth-brand"><div class="mark">di</div><div><b>diy suite</b><span>orchestrator</span></div></div>
<h1>Sign in</h1>
{{if .Error}}<div class="alert bad">{{.Error}}</div>{{end}}
{{if not .LocalDisabled}}
<form method="post" action="/auth/login">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<label>Username<input name="username" value="{{.Username}}" autocomplete="username" required autofocus></label>
<label>Password<input name="password" type="password" autocomplete="current-password" required></label>
<button class="btn primary" type="submit">Sign in</button>
</form>
{{else}}
<p class="hint">Local login is disabled. Use the OIDC provider.</p>
{{end}}
{{if .OIDC}}<p class="auth-separator">or</p><a class="btn" href="/auth/oidc">Sign in with OIDC</a>{{end}}
</section>
</main>
</body>
</html>`

const passwordTemplate = `<!doctype html>
<html lang="en" data-theme="dark">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Change password - diy suite</title>
<link rel="stylesheet" href="/static/app.css">
<script src="/static/theme-init.js"></script>
</head>
<body class="auth-body">
<main class="auth-shell">
<section class="panel auth-card">
<div class="brand auth-brand"><div class="mark">di</div><div><b>diy suite</b><span>orchestrator</span></div></div>
<h1>Change password</h1>
<p class="hint">Signed in as {{.Username}}. Set a new password to continue.</p>
{{if .Error}}<div class="alert bad">{{.Error}}</div>{{end}}
<form method="post" action="/auth/password">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<label>Current password<input name="current" type="password" autocomplete="current-password" required autofocus></label>
<label>New password<input name="password" type="password" autocomplete="new-password" minlength="12" required></label>
<label>Confirm new password<input name="confirm" type="password" autocomplete="new-password" minlength="12" required></label>
<button class="btn primary" type="submit">Update password</button>
</form>
<form method="post" action="/auth/logout"><input type="hidden" name="csrf" value="{{.CSRF}}"><button class="btn ghost" type="submit">Sign out</button></form>
</section>
</main>
</body>
</html>`

const setupTemplate = `<!doctype html>
<html lang="en" data-theme="dark">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Set up administrator - diy suite</title>
<link rel="stylesheet" href="/static/app.css">
<script src="/static/theme-init.js"></script>
</head>
<body class="auth-body">
<main class="auth-shell">
<section class="panel auth-card">
<div class="brand auth-brand"><div class="mark">di</div><div><b>diy suite</b><span>orchestrator</span></div></div>
<h1>Create administrator</h1>
<p class="hint">This is the first local account for the orchestrator. It is stored as a salted password hash in the state directory.</p>
{{if .Error}}<div class="alert bad">{{.Error}}</div>{{end}}
<form method="post" action="/auth/setup">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<label>Setup code<input name="setup_code" autocomplete="off" required autofocus placeholder="xxxx-xxxx-xxxx-xxxx"></label>
<p class="hint">The orchestrator prints this one-time code to its log at startup.</p>
<label>Username<input name="username" value="{{.Username}}" autocomplete="username" required></label>
<label>Password<input name="password" type="password" autocomplete="new-password" minlength="12" required></label>
<label>Confirm password<input name="confirm" type="password" autocomplete="new-password" minlength="12" required></label>
<button class="btn primary" type="submit">Create administrator</button>
</form>
</section>
</main>
</body>
</html>`
