package authn

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAuthTemplatesLoadThemeInit(t *testing.T) {
	for name, tmpl := range map[string]string{
		"login": loginTemplate, "password": passwordTemplate, "setup": setupTemplate,
	} {
		if !strings.Contains(tmpl, `<script src="/static/theme-init.js"></script>`) {
			t.Errorf("%s template does not load theme-init.js", name)
		}
	}
}

func testManager(t *testing.T) *Manager {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	m, err := New(filepath.Join(t.TempDir(), "auth.json"), key, false)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func getCSRFCookie(t *testing.T, h http.Handler, path string) *http.Cookie {
	t.Helper()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("%s = %d: %s", path, rr.Code, rr.Body.String())
	}
	for _, c := range rr.Result().Cookies() {
		if c.Name == csrfCookie {
			return c
		}
	}
	t.Fatal("auth CSRF cookie missing")
	return nil
}

func postForm(h http.Handler, path string, values url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestSetupThenLogin(t *testing.T) {
	m := testManager(t)
	h := m.Handler()
	cookie := getCSRFCookie(t, h, "/auth/setup")
	// Without the logged setup code the form is refused.
	rr := postForm(h, "/auth/setup", url.Values{
		"csrf": {cookie.Value}, "username": {"admin"}, "setup_code": {"wrong"},
		"password": {"a-long-test-password"}, "confirm": {"a-long-test-password"},
	}, cookie)
	if rr.Code != http.StatusOK || !m.NeedsSetup() {
		t.Fatalf("setup without code = %d, needsSetup=%v", rr.Code, m.NeedsSetup())
	}
	code := m.SetupCode()
	if code == "" {
		t.Fatal("no setup code before setup")
	}
	rr = postForm(h, "/auth/setup", url.Values{
		"csrf": {cookie.Value}, "username": {"admin"}, "setup_code": {code},
		"password": {"a-long-test-password"}, "confirm": {"a-long-test-password"},
	}, cookie)
	if rr.Code != http.StatusFound {
		t.Fatalf("setup = %d: %s", rr.Code, rr.Body.String())
	}
	if m.NeedsSetup() || m.SetupCode() != "" {
		t.Fatal("setup did not clear NeedsSetup and the setup code")
	}
	if len(rr.Result().Cookies()) == 0 || rr.Result().Cookies()[0].Name != sessionCookie {
		t.Fatal("setup did not create a session")
	}

	// The setup page is no longer available once a credential exists.
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/auth/setup", nil))
	if rr.Code != http.StatusFound {
		t.Fatalf("setup after creation = %d, want redirect", rr.Code)
	}
}

func TestLoginAndMiddleware(t *testing.T) {
	m := testManager(t)
	if err := m.SetPassword("admin", "a-long-test-password"); err != nil {
		t.Fatal(err)
	}
	h := m.Handler()
	cookie := getCSRFCookie(t, h, "/auth/login")
	rr := postForm(h, "/auth/login", url.Values{
		"csrf": {cookie.Value}, "username": {"admin"}, "password": {"a-long-test-password"},
	}, cookie)
	if rr.Code != http.StatusFound {
		t.Fatalf("login = %d: %s", rr.Code, rr.Body.String())
	}
	var session *http.Cookie
	for _, c := range rr.Result().Cookies() {
		if c.Name == sessionCookie {
			session = c
		}
	}
	if session == nil {
		t.Fatal("login did not create a session cookie")
	}

	protected := m.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	rr = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(session)
	protected.ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("protected with session = %d", rr.Code)
	}

	rr = httptest.NewRecorder()
	protected.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	if rr.Code != http.StatusFound {
		t.Fatalf("protected without session = %d, want redirect", rr.Code)
	}
}

func TestResetPreservesOIDC(t *testing.T) {
	m := testManager(t)
	if err := m.SetPassword("admin", "a-long-test-password"); err != nil {
		t.Fatal(err)
	}
	if err := m.SaveOIDC(OIDCConfig{
		IssuerURL: "https://issuer.example/", ClientID: "client",
		ClientSecret: "secret", RedirectURL: "https://orch.example/auth/callback",
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.ClearLocalPassword(); err != nil {
		t.Fatal(err)
	}
	st := m.Status()
	if !st.NeedsSetup || !st.OIDCConfigured || !st.OIDCSecretSet {
		t.Fatalf("status after reset = %+v", st)
	}
}

func TestLocalLoginDisableRequiresActiveOIDC(t *testing.T) {
	m := testManager(t)
	if err := m.SetPassword("admin", "a-long-test-password"); err != nil {
		t.Fatal(err)
	}
	if err := m.SetLocalDisabled(true, false); err == nil {
		t.Fatal("disabled local login without active OIDC")
	}
	m.SetOIDCActive(true)
	if err := m.SetLocalDisabled(true, true); err != nil {
		t.Fatal(err)
	}
	if !m.Status().LocalDisabled {
		t.Fatal("local login was not disabled")
	}
}

func TestPasswordHashRoundTrip(t *testing.T) {
	hash, err := hashPassword("a-long-test-password")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(hash, "a-long-test-password") || !strings.HasPrefix(hash, "pbkdf2-sha256$") {
		t.Fatalf("hash = %q", hash)
	}
	if !verifyPassword(hash, "a-long-test-password") {
		t.Fatal("correct password failed")
	}
	if verifyPassword(hash, "wrong-password") {
		t.Fatal("wrong password accepted")
	}
	if verifyPassword("broken", "a-long-test-password") {
		t.Fatal("broken hash accepted")
	}
}

func loginCookie(t *testing.T, m *Manager, h http.Handler) *http.Cookie {
	t.Helper()
	cookie := getCSRFCookie(t, h, "/auth/login")
	rr := postForm(h, "/auth/login", url.Values{
		"csrf": {cookie.Value}, "username": {"admin"}, "password": {"a-long-test-password"},
	}, cookie)
	if rr.Code != http.StatusFound {
		t.Fatalf("login = %d: %s", rr.Code, rr.Body.String())
	}
	for _, c := range rr.Result().Cookies() {
		if c.Name == sessionCookie {
			return c
		}
	}
	t.Fatal("login did not set a session")
	return nil
}

func sessionValid(m *Manager, c *http.Cookie) bool {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(c)
	_, ok := m.session(req)
	return ok
}

func TestLogoutRevokesSession(t *testing.T) {
	m := testManager(t)
	if err := m.SetPassword("admin", "a-long-test-password"); err != nil {
		t.Fatal(err)
	}
	h := m.Handler()
	first := loginCookie(t, m, h)
	second := loginCookie(t, m, h)

	csrf := getCSRFCookie(t, h, "/auth/login")
	req := httptest.NewRequest(http.MethodPost, "/auth/logout", strings.NewReader(url.Values{"csrf": {csrf.Value}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(first)
	req.AddCookie(csrf)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if sessionValid(m, first) {
		t.Fatal("logged-out session cookie is still accepted")
	}
	if !sessionValid(m, second) {
		t.Fatal("logout ended an unrelated session")
	}

	// Reloading the auth file keeps the revocation.
	again, err := New(m.path, m.sessionKey, false)
	if err != nil {
		t.Fatal(err)
	}
	if sessionValid(again, first) {
		t.Fatal("revocation did not survive a restart")
	}
}

func TestPasswordChangeEndsSessions(t *testing.T) {
	m := testManager(t)
	if err := m.SetPassword("admin", "a-long-test-password"); err != nil {
		t.Fatal(err)
	}
	h := m.Handler()
	c := loginCookie(t, m, h)
	if err := m.ChangePassword("a-long-test-password", "another-long-password"); err != nil {
		t.Fatal(err)
	}
	if sessionValid(m, c) {
		t.Fatal("session survived a password change")
	}
}

func TestLocalDisableAndResetEndSessions(t *testing.T) {
	m := testManager(t)
	if err := m.SetPassword("admin", "a-long-test-password"); err != nil {
		t.Fatal(err)
	}
	h := m.Handler()
	c := loginCookie(t, m, h)
	m.SetOIDCActive(true)
	if err := m.SetLocalDisabled(true, true); err != nil {
		t.Fatal(err)
	}
	if sessionValid(m, c) {
		t.Fatal("session survived disabling local login")
	}
	if err := m.SetLocalDisabled(false, true); err != nil {
		t.Fatal(err)
	}
	c = loginCookie(t, m, h)
	if err := m.ClearLocalPassword(); err != nil {
		t.Fatal(err)
	}
	if sessionValid(m, c) {
		t.Fatal("session survived a credential reset")
	}
	if m.SetupCode() == "" {
		t.Fatal("reset did not issue a new setup code")
	}
}

func TestLoginThrottle(t *testing.T) {
	m := testManager(t)
	if err := m.SetPassword("admin", "a-long-test-password"); err != nil {
		t.Fatal(err)
	}
	h := m.Handler()
	cookie := getCSRFCookie(t, h, "/auth/login")
	for i := 0; i < maxLoginFailures; i++ {
		rr := postForm(h, "/auth/login", url.Values{
			"csrf": {cookie.Value}, "username": {"admin"}, "password": {"wrong-password-x"},
		}, cookie)
		if rr.Code != http.StatusOK {
			t.Fatalf("failure %d = %d", i, rr.Code)
		}
	}
	rr := postForm(h, "/auth/login", url.Values{
		"csrf": {cookie.Value}, "username": {"admin"}, "password": {"a-long-test-password"},
	}, cookie)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("login after %d failures = %d, want 429", maxLoginFailures, rr.Code)
	}
	// The window expires.
	later := time.Now().Add(loginWindow + time.Minute)
	m.now = func() time.Time { return later }
	if m.throttled(clientHost(httptest.NewRequest(http.MethodPost, "/auth/login", nil))) {
		t.Fatal("throttle did not expire")
	}
}

func TestThrottledLoginAuditIsBoundedAndLoggedOnce(t *testing.T) {
	m := testManager(t)
	if err := m.SetPassword("admin", "a-long-test-password"); err != nil {
		t.Fatal(err)
	}
	var events []string
	var actors []string
	m.logger = func(event string, fields map[string]any) {
		events = append(events, event)
		actors = append(actors, fields["actor"].(string))
	}
	h := m.Handler()
	cookie := getCSRFCookie(t, h, "/auth/login")
	huge := strings.Repeat("x", 1<<20)
	postForm(h, "/auth/login", url.Values{
		"csrf": {cookie.Value}, "username": {huge}, "password": {"wrong-password-x"},
	}, cookie)
	for i := 1; i < maxLoginFailures; i++ {
		postForm(h, "/auth/login", url.Values{
			"csrf": {cookie.Value}, "username": {"admin"}, "password": {"wrong-password-x"},
		}, cookie)
	}
	for i := 0; i < 5; i++ {
		rr := postForm(h, "/auth/login", url.Values{
			"csrf": {cookie.Value}, "username": {huge}, "password": {"wrong-password-x"},
		}, cookie)
		if rr.Code != http.StatusTooManyRequests {
			t.Fatalf("throttled login = %d, want 429", rr.Code)
		}
	}
	for _, candidate := range []string{strings.Repeat("é", 100), strings.Repeat("😀", 33)} {
		if got := auditUsername(candidate); len(got) > 128 {
			t.Fatalf("auditUsername length for unicode = %d, want <= 128", len(got))
		}
	}
	throttled := 0
	for i, event := range events {
		if len(actors[i]) > 128 {
			t.Fatalf("audit actor length = %d, want <= 128", len(actors[i]))
		}
		if event == "admin_login_throttled" {
			throttled++
		}
	}
	if throttled != 1 {
		t.Fatalf("admin_login_throttled events = %d, want 1", throttled)
	}
}

func TestLoginThrottleParallel(t *testing.T) {
	m := testManager(t)
	if err := m.SetPassword("admin", "a-long-test-password"); err != nil {
		t.Fatal(err)
	}
	h := m.Handler()
	cookie := getCSRFCookie(t, h, "/auth/login")
	const attempts = 4 * maxLoginFailures
	codes := make(chan int, attempts)
	for i := 0; i < attempts; i++ {
		go func() {
			codes <- postForm(h, "/auth/login", url.Values{
				"csrf": {cookie.Value}, "username": {"admin"}, "password": {"wrong-password-x"},
			}, cookie).Code
		}()
	}
	checked := 0
	for i := 0; i < attempts; i++ {
		if <-codes != http.StatusTooManyRequests {
			checked++
		}
	}
	if checked != maxLoginFailures {
		t.Fatalf("%d parallel attempts had their password checked, want %d", checked, maxLoginFailures)
	}
}

func TestOIDCEmailDoesNotRelinkAccount(t *testing.T) {
	m := testManager(t)
	if err := m.SetPassword("admin", "a-long-test-password"); err != nil {
		t.Fatal(err)
	}
	admin := m.Users()[0]
	if err := m.UpdateUser(admin.ID, "", "a@example.com", true, false); err != nil {
		t.Fatal(err)
	}
	first, err := m.ProvisionOIDC("subject-a", "a@example.com", "", nil, true)
	if err != nil || first != admin.ID {
		t.Fatalf("first link = %q, %v; want %q", first, err, admin.ID)
	}
	second, err := m.ProvisionOIDC("subject-b", "a@example.com", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if second == admin.ID {
		t.Fatal("a second subject took over a linked account")
	}
	if p, ok := m.Principal(second); !ok || p.Admin {
		t.Fatalf("new account = %+v, %v; want a non-admin", p, ok)
	}
	if again, err := m.ProvisionOIDC("subject-a", "a@example.com", "", nil, true); err != nil || again != admin.ID {
		t.Fatalf("original subject = %q, %v", again, err)
	}
}

func TestInitialSetupCannotOverwrite(t *testing.T) {
	m := testManager(t)
	if err := m.setPassword("admin", "a-long-test-password", true); err != nil {
		t.Fatal(err)
	}
	if err := m.setPassword("attacker", "another-long-password", true); err == nil {
		t.Fatal("a second initial setup overwrote the administrator")
	}
}

func TestProvisionOIDCDoesNotJoinLocalAdminGroup(t *testing.T) {
	m := testManager(t)
	if err := m.SetPassword("admin", "a-long-test-password"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CreateGroup("admins", true); err != nil {
		t.Fatal(err)
	}
	uid, err := m.ProvisionOIDC("sub-collision", "collision@example.test", "Collision", []string{"admins"}, true)
	if err != nil {
		t.Fatal(err)
	}
	p, ok := m.Principal(uid)
	if !ok {
		t.Fatal("OIDC user has no principal")
	}
	if p.Admin {
		t.Fatal("OIDC group name collision granted local admin")
	}
	for _, gid := range p.User.Groups {
		if g, ok := m.Group(gid); ok && g.Name == "admins" {
			t.Fatal("OIDC user was added to the local admins group")
		}
	}
}

func TestPasswordChangeOnlyEndsThatUsersSessions(t *testing.T) {
	m := testManager(t)
	if err := m.SetPassword("admin", "a-long-test-password"); err != nil {
		t.Fatal(err)
	}
	alice, err := m.CreateUser("alice", "Alice", "alice@example.test", "alice-password-123", false, false)
	if err != nil {
		t.Fatal(err)
	}
	value, err := m.NewSessionValue(alice.ID, alice.Email)
	if err != nil {
		t.Fatal(err)
	}
	aliceCookie := &http.Cookie{Name: sessionCookie, Value: value}
	if !sessionValid(m, aliceCookie) {
		t.Fatal("alice session is not valid before the admin password change")
	}
	admin, ok := m.PrincipalForSubject("admin")
	if !ok {
		t.Fatal("admin principal missing")
	}
	if err := m.ChangeUserPassword(admin.User.ID, "a-long-test-password", "another-long-password"); err != nil {
		t.Fatal(err)
	}
	if !sessionValid(m, aliceCookie) {
		t.Fatal("admin password change ended alice's session")
	}
	if err := m.ResetUserPassword(alice.ID, "new-alice-password-123", true); err != nil {
		t.Fatal(err)
	}
	if sessionValid(m, aliceCookie) {
		t.Fatal("alice session survived her own password reset")
	}
}

func TestHeadlessAuthFileFailsUnlessRecovery(t *testing.T) {
	path := t.TempDir() + "/auth.json"
	body := `{"users":[{"id":"u_1","username":"alice","source":"local"}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(path, []byte(strings.Repeat("k", 32)), false); err == nil {
		t.Fatal("headless auth file was accepted without recovery")
	}
	if _, err := NewForRecovery(path, []byte(strings.Repeat("k", 32)), false); err != nil {
		t.Fatalf("recovery open: %v", err)
	}
}
