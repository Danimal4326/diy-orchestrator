package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hutchx86/diy-orchestrator/integrations/builtin"
	"github.com/hutchx86/diy-orchestrator/internal/apikey"
	"github.com/hutchx86/diy-orchestrator/internal/info"
	"github.com/hutchx86/diy-orchestrator/internal/store"
)

func deployHost(t *testing.T, st *store.Store, now time.Time) store.ProjectView {
	t.Helper()
	host, _, err := st.CreateProject("host-a", "diy-host", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordReport(host.ID, host.Keys[0].ID, info.DeviceInfo{
		Schema: info.SchemaV1, CollectedAt: now, Kind: "diy-host",
		Instance:     info.Instance{ID: "host-a", Name: "host-a", Health: "ok"},
		Capabilities: []string{"host.deploy", "host.undeploy", "host.update"},
	}, now); err != nil {
		t.Fatal(err)
	}
	host, _ = st.Get(host.ID)
	return host
}

func postHostDeploy(t *testing.T, srv *Server, hostID string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	csrf, cookie := csrfPair(t, srv.Handler())
	form.Set("csrf", csrf)
	form.Set("confirm", "yes")
	req := httptest.NewRequest(http.MethodPost, "/hosts/"+hostID+"/deploy", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	return serve(srv.Handler(), req)
}

func TestHostDeploySDWANNeedsNoConsoleAndOnlyOnce(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	host := deployHost(t, st, now)

	rr := postHostDeploy(t, srv, host.ID, url.Values{"kind": {"diy-sdwan"}, "name": {"hub-1"}, "instance_name": {"main"}})
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("sdwan deploy without console = %d: %s", rr.Code, rr.Body.String())
	}
	rr = postHostDeploy(t, srv, host.ID, url.Values{"kind": {"diy-key"}, "name": {"key-1"}, "instance_name": {"main"}})
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("diy-key deploy without console = %d: %s", rr.Code, rr.Body.String())
	}
	rr = postHostDeploy(t, srv, host.ID, url.Values{"kind": {"diy-port"}, "name": {"port-1"}, "instance_name": {"main"}})
	if rr.Code == http.StatusSeeOther || !strings.Contains(rr.Body.String(), "console host is required") {
		t.Fatalf("diy-port deploy without console = %d", rr.Code)
	}
	rr = postHostDeploy(t, srv, host.ID, url.Values{"kind": {"diy-sdwan"}, "name": {"hub-2"}, "instance_name": {"other"}})
	if rr.Code == http.StatusSeeOther || !strings.Contains(rr.Body.String(), "already runs the diy-sdwan hub") {
		t.Fatalf("second sdwan hub = %d: %s", rr.Code, rr.Body.String())
	}
}

func TestHostRetryKeepsKeysWhenQueueFails(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	host := deployHost(t, st, now)
	dep, _, err := st.CreateProject("port-1", "diy-port", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.AddKey(dep.ID, "control", []string{apikey.ScopeControl}, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.SetHost(dep.ID, host.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.SetHostInstall(dep.ID, &store.HostInstall{Kind: "diy-port", Console: "192.0.2.10", Instance: "main", Accel: "auto"}); err != nil {
		t.Fatal(err)
	}
	before, _ := st.Get(dep.ID)
	// Fill the host's queue so the retry cannot be queued.
	for {
		if _, err := srv.cfg.Control.Submit(host.ID, "diy-host", "host.update", nil, true, "test"); err != nil {
			break
		}
	}
	csrf, cookie := csrfPair(t, srv.Handler())
	form := url.Values{"csrf": {csrf}, "confirm": {"yes"}}
	req := httptest.NewRequest(http.MethodPost, "/hosts/"+host.ID+"/deployments/"+dep.ID+"/retry", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	if rr := serve(srv.Handler(), req); rr.Code == http.StatusSeeOther {
		t.Fatal("retry reported success with a full queue")
	}
	after, _ := st.Get(dep.ID)
	activeIDs := func(p store.ProjectView) map[string]bool {
		out := map[string]bool{}
		for _, k := range p.Keys {
			if k.RevokedAt == nil {
				out[k.ID] = true
			}
		}
		return out
	}
	b, a := activeIDs(before), activeIDs(after)
	if len(a) != len(b) {
		t.Fatalf("active keys before=%v after=%v", b, a)
	}
	for id := range b {
		if !a[id] {
			t.Fatalf("a failed retry revoked the running key %s", id)
		}
	}
}

func TestRetryKeysRevokedOnlyAfterSuccess(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	dep, _, err := st.CreateProject("port-1", "diy-port", 0)
	if err != nil {
		t.Fatal(err)
	}
	oldKey := dep.Keys[0].ID
	srv.rememberRetryKeys("cmd-fail", dep.ID, []string{oldKey}, nil, "test")
	srv.finishRetryKeys("cmd-fail", false)
	still, _ := st.Get(dep.ID)
	if still.Keys[0].RevokedAt != nil {
		t.Fatal("failed retry revoked the running key")
	}

	srv.rememberRetryKeys("cmd-ok", dep.ID, []string{oldKey}, nil, "test")
	srv.finishRetryKeys("cmd-ok", true)
	revoked, _ := st.Get(dep.ID)
	if revoked.Keys[0].RevokedAt == nil {
		t.Fatal("successful retry did not revoke the replaced key")
	}
}

func TestSuccessfulUndeployClearsHostInstall(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	host, _, err := st.CreateProject("host-a", "diy-host", 0)
	if err != nil {
		t.Fatal(err)
	}
	_, controlToken, err := st.AddKey(host.ID, "control", []string{apikey.ScopeControl}, 0)
	if err != nil {
		t.Fatal(err)
	}
	dep, _, err := st.CreateProject("port-1", "diy-port", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetHost(dep.ID, host.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.SetHostInstall(dep.ID, &store.HostInstall{Kind: "diy-port", Instance: "main"}); err != nil {
		t.Fatal(err)
	}
	cmd, err := srv.cfg.Control.Submit(host.ID, "diy-host", "host.undeploy",
		map[string]any{"project_id": dep.ID}, true, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := srv.cfg.Control.Next(host.ID); !ok {
		t.Fatal("command was not delivered")
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/commands/"+cmd.ID+"/result",
		strings.NewReader(`{"status":"succeeded","result":{"undeployed":true}}`))
	req.Header.Set("Authorization", "Bearer "+controlToken)
	req.Header.Set("Content-Type", "application/json")
	rr := serve(srv.Handler(), req)
	if rr.Code != http.StatusOK {
		t.Fatalf("result = %d: %s", rr.Code, rr.Body.String())
	}
	got, _ := st.Get(dep.ID)
	if got.HostInstall != nil {
		t.Fatalf("host install metadata survived undeploy: %+v", got.HostInstall)
	}
}

func TestAdminAPIHostDeployMustTargetAssignedDeployment(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	host := deployHost(t, st, now)
	other, _, err := st.CreateProject("port-x", "diy-port", 0)
	if err != nil {
		t.Fatal(err)
	}
	csrf, cookie := csrfPair(t, srv.Handler())
	for _, body := range []string{
		`{"action":"host.undeploy","confirm":true,"params":{"project_id":"../../etc/evil"}}`,
		`{"action":"host.undeploy","confirm":true,"params":{"project_id":"` + other.ID + `"}}`,
		`{"action":"host.deploy","confirm":true,"params":{"project_id":"` + other.ID + `","project_name":"x","kind":"diy-port","token":"diyoe_x","console":"192.0.2.1"}}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/projects/"+host.ID+"/commands", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		req.AddCookie(cookie)
		rr := serve(srv.Handler(), req)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "assigned to this host") {
			t.Fatalf("%s = %d: %s", body, rr.Code, rr.Body.String())
		}
	}
}

func TestInstallCommandsOptIntoPlaintextOnlyWhenAllowed(t *testing.T) {
	for _, tc := range []struct {
		base  string
		allow bool
		want  bool
	}{
		{"http://10.0.0.5:8099", true, false},  // leak-allow: test address
		{"http://10.0.0.5:8099", false, false}, // leak-allow: test address
		{"http://8.8.8.8:8099", true, true},
		{"https://orch.example", true, false},
		{"http://127.0.0.1:8097", true, false},
	} {
		portInstall, _ := builtin.MustNew().Install("diy-port")
		host := strings.Contains(hostInstallCommand(tc.base, "diyoe_x", tc.allow), "--allow-plaintext")
		port := strings.Contains(quickInstallCommand(portInstall, tc.base, "diyoe_x", "192.0.2.1", "main", "", "auto", tc.allow), "--allow-plaintext")
		if host != tc.want || port != tc.want {
			t.Errorf("%s allow=%v: host=%v port=%v, want %v", tc.base, tc.allow, host, port, tc.want)
		}
	}
}

func TestInstallerScriptFixes(t *testing.T) {
	reg := builtin.MustNew()
	scripts := map[string]string{}
	for _, kind := range []string{"diy-port", "diy-key", "diy-sdwan", "diy-host"} {
		install, ok := reg.Install(kind)
		if !ok {
			t.Fatalf("integration %s missing", kind)
		}
		scripts[kind] = string(install.Script)
	}
	for name, body := range scripts {
		if strings.Contains(body, `--data "{`) {
			t.Errorf("%s puts the enrollment token in curl's argv", name)
		}
		if !strings.Contains(body, "--data-binary @-") || !strings.Contains(body, "--allow-plaintext") {
			t.Errorf("%s lacks stdin token or the plaintext opt-in", name)
		}
		if name != "diy-host" && !strings.Contains(body, `INTERVAL="$(jsonnum interval_seconds)"`) {
			t.Errorf("%s still reads the numeric interval as a string", name)
		}
	}
	if !strings.Contains(scripts["diy-key"], `systemctl restart "$UNIT_NAME"`) {
		t.Error("diy-key restarts the unit by path, which systemd reads as a mount unit")
	}
	if !strings.Contains(scripts["diy-key"], `grep -v -e '^DIY_ORCHESTRATOR_' -e '^DIYKEY_ORCHESTRATOR_'`) {
		t.Error("diy-key does not replace both old and new orchestrator keys")
	}
	if !strings.Contains(scripts["diy-key"], `pip install --disable-pip-version-check -e "$DIR"`) {
		t.Error("diy-key does not install the package from pyproject.toml")
	}
	if strings.Contains(scripts["diy-key"], "diykey/requirements.txt") {
		t.Error("diy-key still names the removed requirements.txt")
	}
	if !strings.Contains(scripts["diy-key"], "DIYKEY_ORCHESTRATOR_ENDPOINT=") {
		t.Error("diy-key writes the pre-v2 orchestrator env names")
	}
	if !strings.Contains(scripts["diy-key"], "/var/lib/diy-key/") {
		t.Error("diy-key does not fall back to the v2 instance state folder")
	}
	if !strings.Contains(scripts["diy-sdwan"], "DIYSDWAN_ORCHESTRATOR_ENDPOINT=") ||
		!strings.Contains(scripts["diy-sdwan"], "DIYSDWAN_ORCHESTRATOR_CONTROL_KEY=") {
		t.Error("diy-sdwan does not write the project-prefixed orchestrator keys")
	}
	if strings.Contains(scripts["diy-sdwan"], "DIY_ORCHESTRATOR_ENDPOINT=") ||
		strings.Contains(scripts["diy-sdwan"], "DIY_ORCHESTRATOR_CONTROL_KEY=") {
		t.Error("diy-sdwan still writes the legacy orchestrator keys")
	}
}
