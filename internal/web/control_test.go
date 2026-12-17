package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hutchx86/diy-orchestrator/internal/apikey"
	"github.com/hutchx86/diy-orchestrator/internal/info"
	"github.com/hutchx86/diy-orchestrator/internal/store"
)

func controlKey(t *testing.T, st *store.Store, projectID string) string {
	t.Helper()
	_, token, err := st.AddKey(projectID, "control", []string{apikey.ScopeControl}, 0)
	if err != nil {
		t.Fatalf("AddKey control: %v", err)
	}
	return token
}

func csrfPair(t *testing.T, h http.Handler) (string, *http.Cookie) {
	t.Helper()
	rr := serve(h, httptest.NewRequest(http.MethodGet, "/csrf", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("csrf status = %d", rr.Code)
	}
	var resp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("csrf decode: %v", err)
	}
	cookies := rr.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("csrf cookie missing")
	}
	return resp.Token, cookies[0]
}

func createCommand(t *testing.T, h http.Handler, csrf string, cookie *http.Cookie, projectID, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/projects/"+projectID+"/commands", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	req.AddCookie(cookie)
	return serve(h, req)
}

func agentNext(t *testing.T, h http.Handler, key string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/commands", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	return serve(h, req)
}

func recordCaps(t *testing.T, st *store.Store, project store.ProjectView, kind string, now time.Time, caps ...string) {
	t.Helper()
	d := infoFrom(reportBody(kind, now))
	d.Capabilities = caps
	if err := st.RecordReport(project.ID, project.Keys[0].ID, d, now); err != nil {
		t.Fatalf("RecordReport: %v", err)
	}
}

func TestControlScopeRequired(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, reportToken := project(t, st, "key-1", "diy-key")

	if rr := agentNext(t, srv.Handler(), reportToken); rr.Code != http.StatusUnauthorized {
		t.Fatalf("report key status = %d, want 401", rr.Code)
	}
	key := controlKey(t, st, p.ID)
	if rr := agentNext(t, srv.Handler(), key); rr.Code != http.StatusNoContent {
		t.Fatalf("control key status = %d, want 204", rr.Code)
	}
}

func TestCommandLifecycle(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, p, "diy-key", now, "host.reboot")
	key := controlKey(t, st, p.ID)
	h := srv.Handler()

	csrf, cookie := csrfPair(t, h)
	rr := createCommand(t, h, csrf, cookie, p.ID, `{"action":"host.reboot","confirm":true}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", rr.Code, rr.Body.String())
	}

	next := agentNext(t, h, key)
	if next.Code != http.StatusOK {
		t.Fatalf("next status = %d", next.Code)
	}
	var got struct {
		Command struct {
			ID     string `json:"id"`
			Action string `json:"action"`
		} `json:"command"`
	}
	if err := json.Unmarshal(next.Body.Bytes(), &got); err != nil {
		t.Fatalf("next decode: %v", err)
	}
	if got.Command.Action != "host.reboot" || got.Command.ID == "" {
		t.Fatalf("command = %+v", got.Command)
	}

	resultReq := httptest.NewRequest(http.MethodPost, "/api/v1/commands/"+got.Command.ID+"/result",
		strings.NewReader(`{"status":"succeeded","result":{"rebooted":true}}`))
	resultReq.Header.Set("Authorization", "Bearer "+key)
	resultReq.Header.Set("Content-Type", "application/json")
	if rr := serve(h, resultReq); rr.Code != http.StatusOK {
		t.Fatalf("result status = %d, body = %s", rr.Code, rr.Body.String())
	}

	list := serve(h, httptest.NewRequest(http.MethodGet, "/api/v1/admin/projects/"+p.ID+"/commands", nil))
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), "succeeded") {
		t.Fatalf("list status = %d body = %s", list.Code, list.Body.String())
	}
}

func TestCommandRequiresConfirmation(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, p, "diy-key", now, "host.reboot")
	h := srv.Handler()
	csrf, cookie := csrfPair(t, h)
	rr := createCommand(t, h, csrf, cookie, p.ID, `{"action":"host.reboot","confirm":false}`)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "confirmation_required") {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
}

func TestCommandUnsupportedAction(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, p, "diy-key", now) // no capabilities advertised
	h := srv.Handler()
	csrf, cookie := csrfPair(t, h)
	rr := createCommand(t, h, csrf, cookie, p.ID, `{"action":"host.reboot","confirm":true}`)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
}

func TestCommandSecretRedacted(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "hub", "diy-sdwan")
	recordCaps(t, st, p, "diy-sdwan", now, "site.create")
	h := srv.Handler()
	csrf, cookie := csrfPair(t, h)
	body := `{"action":"site.create","params":{"id":"x","name":"X","console_addr":"192.0.2.1","api_key":"super-secret","role":"spoke","lan_subnets":"192.0.2.0/24"}}`
	rr := createCommand(t, h, csrf, cookie, p.ID, body)
	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "super-secret") {
		t.Fatal("create response leaked the console API key")
	}
	if !strings.Contains(rr.Body.String(), "[redacted]") {
		t.Fatal("create response did not mark the secret as redacted")
	}
}

func TestProjectPage(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, p, "diy-key", now, "host.reboot")
	controlKey(t, st, p.ID)

	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	body := rr.Body.String()
	if strings.Contains(body, "template error") {
		t.Fatalf("template error: %s", body)
	}
	for _, want := range []string{"Reboot host", "Control keys", "Command history"} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}
}

func TestRebootIsInterruptiveNotDestructive(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, p, "diy-key", now, "host.reboot")

	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, "interruptive") || !strings.Contains(body, "Confirm this interruptive action") {
		t.Error("deployment page does not mark reboot as interruptive")
	}
	if strings.Contains(body, "destructive") {
		t.Error("deployment page still marks reboot as destructive")
	}
}

func TestActionPage(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, p, "diy-key", now, "host.reboot")

	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID+"/actions/host.reboot", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{"Reboot host", "Reboot host</button>", "I understand", "Cancel"} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}
}

func TestActionPageSecretField(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "hub", "diy-sdwan")
	recordCaps(t, st, p, "diy-sdwan", now, "site.create")

	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID+"/actions/site.create", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{"Console API key", `type="password"`, "LAN subnets"} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}
}

func TestProjectMetaByKind(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	cases := []struct {
		name     string
		kind     string
		want     string
		entities []info.Entity
	}{
		{
			"hub", "diy-sdwan", "<span>Sites <b>2</b></span>",
			[]info.Entity{
				{ID: "s1", Kind: "site", Name: "site-1", Health: "ok"},
				{ID: "s2", Kind: "site", Name: "site-2", Health: "ok"},
			},
		},
		{
			"port", "diy-port", "<span>Paired cameras <b>1</b></span>",
			[]info.Entity{{ID: "c1", Kind: "camera", Name: "camera-1", Health: "ok"}},
		},
		{
			"key", "diy-key", "<span>Work items <b>1</b></span>",
			[]info.Entity{{ID: "q1", Kind: "queue", Name: "queue-1", Health: "ok"}},
		},
	}
	for _, c := range cases {
		p, _ := project(t, st, c.name, c.kind)
		d := infoFrom(reportBody(c.kind, now))
		d.Entities = c.entities
		if err := st.RecordReport(p.ID, p.Keys[0].ID, d, now); err != nil {
			t.Fatalf("%s: RecordReport: %v", c.kind, err)
		}
		rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: status = %d", c.kind, rr.Code)
		}
		body := rr.Body.String()
		if !strings.Contains(body, c.want) {
			t.Errorf("%s: page is missing %q", c.kind, c.want)
		}
		if c.kind == "diy-sdwan" && strings.Contains(body, "Paired cameras") {
			t.Error("diy-sdwan page shows a paired camera count")
		}
		if c.kind == "diy-port" && !strings.Contains(body, "no Protect API key is set") {
			t.Error("diy-port page does not explain the missing Protect key")
		}
	}
}

func TestSiteDeleteAction(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "hub", "diy-sdwan")
	d := infoFrom(reportBody("diy-sdwan", now))
	d.Capabilities = []string{"site.delete"}
	d.Entities = []info.Entity{{ID: "site-a", Kind: "site", Name: "Site A", Health: "ok"}}
	if err := st.RecordReport(p.ID, p.Keys[0].ID, d, now); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	page := serve(h, httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID+"/actions/site.delete", nil))
	if page.Code != http.StatusOK {
		t.Fatalf("page status = %d", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{
		`<option value="site-a" data-name="Site A">Site A</option>`,
		`data-confirm-source="param_site_id"`,
		"Delete site",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}

	csrf, cookie := csrfPair(t, h)
	post := func(confirm string) *httptest.ResponseRecorder {
		form := url.Values{
			"action":             {"site.delete"},
			"param_site_id":      {"site-a"},
			"param_confirm_name": {confirm},
			"confirm":            {"yes"},
			"csrf":               {csrf},
		}
		req := httptest.NewRequest(http.MethodPost, "/deployments/"+p.ID+"/commands", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(cookie)
		return serve(h, req)
	}

	wrong := post("gilzem")
	if wrong.Code != http.StatusOK || !strings.Contains(wrong.Body.String(), "the confirmation must match the selected site name") {
		t.Fatalf("wrong confirmation: status = %d body = %s", wrong.Code, wrong.Body.String())
	}
	if got := srv.cfg.Control.List(p.ID, 10); len(got) != 0 {
		t.Fatal("wrong confirmation queued a command")
	}

	right := post("Site A")
	if right.Code != http.StatusSeeOther {
		t.Fatalf("right confirmation: status = %d body = %s", right.Code, right.Body.String())
	}
	if got := srv.cfg.Control.List(p.ID, 10); len(got) != 1 || got[0].Action != "site.delete" {
		t.Fatalf("queued = %+v", got)
	}
}

func TestProjectActionCards(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "hub", "diy-sdwan")
	d := infoFrom(reportBody("diy-sdwan", now))
	d.Capabilities = []string{"site.create"}
	if err := st.RecordReport(p.ID, p.Keys[0].ID, d, now); err != nil {
		t.Fatal(err)
	}
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, "Add site") {
		t.Error("page is missing the Add site action")
	}
	if strings.Contains(body, "Set topology") {
		t.Error("page still offers the removed Set topology action")
	}
}

func TestSiteFirst(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "hub", "diy-sdwan")
	d := infoFrom(reportBody("diy-sdwan", now))
	d.Capabilities = []string{"site.create", "site.update", "site.sync", "site.delete", "site.config", "routes.set_enabled", "endpoint.set", "cert.pin"}
	d.Entities = []info.Entity{{
		ID: "site-a", Kind: "site", Name: "Site A", Health: "ok",
		Metrics: []info.Metric{
			{Key: "peers_up", Label: "Peers", Unit: "count", Value: 3.0},
			{Key: "rx.bytes_per_second", Label: "RX", Unit: "bytes_per_second", Value: 4.2e5},
			{Key: "last_handshake", Label: "Handshake", Unit: "seconds", Value: 12.0},
		},
		States: []info.State{
			{Key: "role", Label: "Role", Value: "spoke", Severity: "info"},
			{Key: "lan_subnets", Label: "LAN subnets", Value: "192.0.2.0/24", Severity: "info"},
			{Key: "exposure", Label: "Exposure", Value: "restricted", Severity: "info"},
			{Key: "console_cert_url", Label: "Console certificate URL", Value: "https://console.example/cert.pem", Severity: "info"},
			{Key: "endpoint", Label: "Endpoint", Value: "site-a.example:51820", Severity: "info"},
		},
	}}
	if err := st.RecordReport(p.ID, p.Keys[0].ID, d, now); err != nil {
		t.Fatal(err)
	}
	base := "/deployments/" + p.ID

	page := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, base, nil))
	if page.Code != http.StatusOK {
		t.Fatalf("project status = %d", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{"Sites", "Site A", base + "/sites/site-a", "Add site",
		"FRITZ!Box sites are not yet implemented"} {
		if !strings.Contains(body, want) {
			t.Errorf("project page is missing %q", want)
		}
	}
	if strings.Contains(body, "Sync now") {
		t.Error("site-scoped actions should not be on the project page")
	}

	site := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, base+"/sites/site-a", nil))
	if site.Code != http.StatusOK {
		t.Fatalf("site status = %d", site.Code)
	}
	sbody := site.Body.String()
	for _, want := range []string{"Manage this site", "site-stats", "Throughput", "RX", "TX", "Handshake", "Sync now", "Delete", "Route overrides", "No routes allowed", `href="` + base + `" data-nav`,
		"Exposure", "restricted", "Subnets", "192.0.2.0/24", "Endpoint", "site-a.example:51820", "Cert URL", "console.example/cert.pem"} {
		if !strings.Contains(sbody, want) {
			t.Errorf("site page is missing %q", want)
		}
	}
	if strings.Contains(sbody, "Enable or disable routes") {
		t.Error("routes should be inline on the site page, not an action card")
	}
	if !strings.Contains(sbody, `name="action" value="site.sync"`) {
		t.Error("Sync now should post site.sync from the site header")
	}
	if strings.Contains(sbody, `/actions/site.sync`) {
		t.Error("sync should not be a site action card")
	}
	if strings.Index(sbody, "Delete site") < strings.Index(sbody, "Pin console certificate") {
		t.Error("Delete site should be the last site action")
	}

	action := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, base+"/actions/site.delete?site_id=site-a", nil))
	if action.Code != http.StatusOK {
		t.Fatalf("action status = %d", action.Code)
	}
	abody := action.Body.String()
	for _, want := range []string{`name="param_site_id" value="site-a"`, `data-confirm-name="Site A"`, "Site A", `href="` + base + `/sites/site-a" data-nav`} {
		if !strings.Contains(abody, want) {
			t.Errorf("action page is missing %q", want)
		}
	}
	if strings.Contains(abody, "<select") {
		t.Error("action page should not show a site selector when the site is preselected")
	}
}

func TestUsageGraph(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")
	for i := 0; i < 2; i++ {
		at := now.Add(time.Duration(i) * 30 * time.Second)
		d := infoFrom(reportBody("diy-key", at))
		d.Metrics = append(d.Metrics,
			info.Metric{Key: "mem.used_bytes", Label: "Memory used", Unit: "bytes", Value: 2e9},
			info.Metric{Key: "mem.total_bytes", Label: "Memory total", Unit: "bytes", Value: 4e9},
			info.Metric{Key: "storage.used_bytes", Label: "Storage used", Unit: "bytes", Value: 1e10},
			info.Metric{Key: "storage.total_bytes", Label: "Storage total", Unit: "bytes", Value: 3.2e10},
		)
		if err := st.RecordReport(p.ID, p.Keys[0].ID, d, at); err != nil {
			t.Fatal(err)
		}
	}
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{"usage-grid", "usage-spark", ">CPU<", ">RAM<", ">DISK<", "50%", "31%"} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}
}

func TestSiteExposureEditor(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "hub", "diy-sdwan")
	d := infoFrom(reportBody("diy-sdwan", now))
	d.Capabilities = []string{"site.update", "site.sync"}
	d.Entities = []info.Entity{
		{
			ID: "hub", Kind: "site", Name: "Hub", Health: "ok",
			States: []info.State{{Key: "role", Label: "Role", Value: "hub", Severity: "info"}},
		},
		{
			ID: "site-a", Kind: "site", Name: "Site A", Health: "ok",
			States: []info.State{
				{Key: "role", Label: "Role", Value: "spoke", Severity: "info"},
				{Key: "lan_subnets", Label: "LAN subnets", Value: "192.0.2.0/24", Severity: "info"},
				{Key: "exposure", Label: "Exposure", Value: "restricted", Severity: "info"},
				{Key: "exposure_json", Label: "Exposure policy", Value: `{"egressAll":false,"egress":[{"siteId":"site-b","subnets":["198.51.100.0/24"]}],"ingressAll":false,"ingress":[{"siteId":"site-b","subnets":["192.0.2.0/24"]}]}`, Severity: "info"},
			},
		},
		{
			ID: "site-b", Kind: "site", Name: "Site B", Health: "ok",
			States: []info.State{
				{Key: "role", Label: "Role", Value: "spoke", Severity: "info"},
				{Key: "lan_subnets", Label: "LAN subnets", Value: "198.51.100.0/24", Severity: "info"},
				{Key: "exposure", Label: "Exposure", Value: "open", Severity: "info"},
			},
		},
		{
			ID: "site-c", Kind: "site", Name: "Site C", Health: "ok",
			States: []info.State{
				{Key: "role", Label: "Role", Value: "spoke", Severity: "info"},
				{Key: "lan_subnets", Label: "LAN subnets", Value: "203.0.113.0/24", Severity: "info"},
				{Key: "exposure", Label: "Exposure", Value: "open", Severity: "info"},
			},
		},
	}
	if err := st.RecordReport(p.ID, p.Keys[0].ID, d, now); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	base := "/deployments/" + p.ID + "/sites/site-a"

	page := serve(h, httptest.NewRequest(http.MethodGet, base, nil))
	if page.Code != http.StatusOK {
		t.Fatalf("page status = %d", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{
		"Exposure", "All spoke sites and all subnets", "Save exposure", "Site B",
		`name="ingress_site-b" value="192.0.2.0/24"`,
		`name="egress_site-b" value="198.51.100.0/24"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("site page is missing %q", want)
		}
	}
	if strings.Contains(body, `name="peer" value="hub"`) {
		t.Error("the hub must not be an exposure peer")
	}
	if strings.Contains(body, `name="param_peer_id" value="hub"`) {
		t.Error("the hub must not have a route override")
	}
	if strings.Contains(body, `name="param_peer_id" value="site-c"`) {
		t.Error("a peer blocked by exposure must not have a route override")
	}

	hub := serve(h, httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID+"/sites/hub", nil))
	if hub.Code != http.StatusSeeOther || hub.Header().Get("Location") != "/deployments/"+p.ID {
		t.Fatalf("hub page = %d %q", hub.Code, hub.Header().Get("Location"))
	}

	deployment := serve(h, httptest.NewRequest(http.MethodGet, "/deployments/"+p.ID, nil))
	depBody := deployment.Body.String()
	if !strings.Contains(depBody, "Hub resources from <b>Hub</b>") {
		t.Error("deployment page does not label the hub resources")
	}
	if strings.Contains(depBody, `/deployments/`+p.ID+`/sites/hub`) {
		t.Error("the hub must not be a navigable site card")
	}
	if !strings.Contains(depBody, "spoke sites") {
		t.Error("deployment page does not count spoke sites")
	}

	csrf, cookie := csrfPair(t, h)
	form := url.Values{
		"csrf":           {csrf},
		"peer":           {"site-b"},
		"ingress_site-b": {"192.0.2.0/24"},
		"egress_site-b":  {"198.51.100.0/24"},
	}
	req := httptest.NewRequest(http.MethodPost, base+"/exposure", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rr := serve(h, req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("exposure status = %d, body = %s", rr.Code, rr.Body.String())
	}
	commands := srv.cfg.Control.List(p.ID, 5)
	if len(commands) != 1 || commands[0].Action != "site.update" {
		t.Fatalf("commands = %+v", commands)
	}
	raw, ok := commands[0].Params["exposure_json"].(string)
	if !ok {
		t.Fatalf("exposure_json = %#v", commands[0].Params["exposure_json"])
	}
	var policy exposurePolicy
	if err := json.Unmarshal([]byte(raw), &policy); err != nil {
		t.Fatal(err)
	}
	if len(policy.Egress) != 1 || policy.Egress[0].SiteID != "site-b" ||
		len(policy.Egress[0].Subnets) != 1 || policy.Egress[0].Subnets[0] != "198.51.100.0/24" {
		t.Fatalf("policy = %+v", policy)
	}
	if len(policy.Ingress) != 1 || policy.Ingress[0].Subnets[0] != "192.0.2.0/24" {
		t.Fatalf("policy = %+v", policy)
	}
}

func TestSiteRoutes(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "hub", "diy-sdwan")
	d := infoFrom(reportBody("diy-sdwan", now))
	d.Capabilities = []string{"routes.set_enabled"}
	d.Entities = []info.Entity{
		{
			ID: "site-a", Kind: "site", Name: "Site A", Health: "ok",
			States: []info.State{
				{Key: "lan_subnets", Label: "LAN subnets", Value: "192.0.2.0/24", Severity: "info"},
				{Key: "disabled_peers", Label: "Disabled peers", Value: "peer-b", Severity: "warn"},
			},
		},
		{
			ID: "peer-b", Kind: "site", Name: "Peer B", Health: "ok",
			States: []info.State{
				{Key: "lan_subnets", Label: "LAN subnets", Value: "198.51.100.0/24", Severity: "info"},
				{Key: "disabled_peers", Label: "Disabled peers", Value: "", Severity: "info"},
			},
		},
		{
			ID: "old-trafford-udm", Kind: "site", Name: "Old Trafford UDM", Health: "ok",
			States: []info.State{
				{Key: "lan_subnets", Label: "LAN subnets", Value: "203.0.113.0/24", Severity: "info"},
				{Key: "disabled_peers", Label: "Disabled peers", Value: "", Severity: "info"},
			},
		},
	}
	if err := st.RecordReport(p.ID, p.Keys[0].ID, d, now); err != nil {
		t.Fatal(err)
	}
	base := "/deployments/" + p.ID
	page := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, base+"/sites/site-a", nil))
	if page.Code != http.StatusOK {
		t.Fatalf("status = %d", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{
		"Route overrides",
		"Peer B", "198.51.100.0/24", "disabled", "Enable",
		"Old Trafford UDM", "203.0.113.0/24", "enabled", "Disable",
		`name="param_peer_id" value="peer-b"`,
		`name="param_enabled" value="true"`,
		`name="return" value="` + base + `/sites/site-a"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("site page is missing %q", want)
		}
	}
	if strings.Contains(body, "Enable or disable routes") {
		t.Error("routes should be inline, not an action card")
	}

	redirect := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, base+"/sites/site-a/routes", nil))
	if redirect.Code != http.StatusSeeOther || redirect.Header().Get("Location") != base+"/sites/site-a" {
		t.Fatalf("old route page should redirect to the site page, got %d %q", redirect.Code, redirect.Header().Get("Location"))
	}

	csrf, cookie := csrfPair(t, srv.Handler())
	form := url.Values{
		"action":        {"routes.set_enabled"},
		"param_site_id": {"site-a"},
		"param_peer_id": {"old-trafford-udm"},
		"param_enabled": {"false"},
		"return":        {base + "/sites/site-a"},
		"csrf":          {csrf},
	}
	req := httptest.NewRequest(http.MethodPost, base+"/commands", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rr := serve(srv.Handler(), req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("post status = %d body = %s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Location"); got != base+"/sites/site-a?queued=routes.set_enabled" {
		t.Fatalf("Location = %q", got)
	}
	if got := srv.cfg.Control.List(p.ID, 10); len(got) != 1 || got[0].Action != "routes.set_enabled" {
		t.Fatalf("command not queued: %+v", got)
	} else if enabled, _ := got[0].Params["enabled"].(bool); enabled {
		t.Fatal("a false route override was queued as enabled")
	}
}

func TestCertRepin(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "hub", "diy-sdwan")
	d := infoFrom(reportBody("diy-sdwan", now))
	d.Capabilities = []string{"cert.pin"}
	d.Entities = []info.Entity{{
		ID: "site-a", Kind: "site", Name: "Site A", Health: "ok",
		States: []info.State{
			{Key: "cert_status", Label: "Certificate", Value: "changed", Severity: "error"},
		},
	}}
	if err := st.RecordReport(p.ID, p.Keys[0].ID, d, now); err != nil {
		t.Fatal(err)
	}
	base := "/deployments/" + p.ID
	page := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, base+"/sites/site-a", nil))
	if page.Code != http.StatusOK {
		t.Fatalf("status = %d", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{
		"alert bad cert-alert", "Console certificate changed", "Re-pin certificate",
		`name="action" value="cert.pin"`,
		`name="param_site_id" value="site-a"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("site page is missing %q", want)
		}
	}
	if strings.Contains(body, `name="fingerprint"`) {
		t.Error("re-pin must not ask for a fingerprint")
	}

	action := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, base+"/actions/cert.pin?site_id=site-a", nil))
	if action.Code != http.StatusOK {
		t.Fatalf("action status = %d", action.Code)
	}
	abody := action.Body.String()
	if strings.Contains(abody, `name="fingerprint"`) {
		t.Error("cert.pin must not ask for a fingerprint")
	}
	if !strings.Contains(abody, `name="param_site_id" value="site-a"`) {
		t.Error("cert.pin action lost the preselected site")
	}

	csrf, cookie := csrfPair(t, srv.Handler())
	form := url.Values{
		"action":        {"cert.pin"},
		"param_site_id": {"site-a"},
		"return":        {base + "/sites/site-a"},
		"csrf":          {csrf},
	}
	req := httptest.NewRequest(http.MethodPost, base+"/commands", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rr := serve(srv.Handler(), req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("post status = %d body = %s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Location"); got != base+"/sites/site-a?queued=cert.pin" {
		t.Fatalf("Location = %q", got)
	}
	if got := srv.cfg.Control.List(p.ID, 10); len(got) != 1 || got[0].Action != "cert.pin" {
		t.Fatalf("command not queued: %+v", got)
	}
}

func TestProjectPageUnknown(t *testing.T) {
	now := time.Now().UTC()
	srv, _ := testServer(t, 60, now)
	rr := serve(srv.Handler(), httptest.NewRequest(http.MethodGet, "/deployments/missing", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rr.Code)
	}
}

func TestCommandLongPollDeliversQueuedCommand(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")
	key := controlKey(t, st, p.ID)
	h := srv.Handler()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/commands?wait=2s", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		done <- serve(h, req)
	}()
	time.Sleep(25 * time.Millisecond)
	if _, err := srv.cfg.Control.Submit(p.ID, "diy-key", "host.reboot", nil, true, "test"); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	select {
	case rr := <-done:
		if rr.Code != http.StatusOK {
			t.Fatalf("long poll status = %d body=%s", rr.Code, rr.Body.String())
		}
		var got struct {
			Command struct {
				Action string `json:"action"`
			} `json:"command"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Command.Action != "host.reboot" {
			t.Fatalf("command = %+v", got.Command)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("long poll did not return")
	}
}

func TestCommandWaitTimesOut(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")
	key := controlKey(t, st, p.ID)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/commands?wait=20ms", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	if rr := serve(srv.Handler(), req); rr.Code != http.StatusNoContent {
		t.Fatalf("wait timeout status = %d", rr.Code)
	}
}

func TestCommandWaitRejectsInvalidValue(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")
	key := controlKey(t, st, p.ID)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/commands?wait=soon", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	if rr := serve(srv.Handler(), req); rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid wait status = %d", rr.Code)
	}
}

func TestCommandLongPollReauthenticatesAfterRevocation(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")
	recordCaps(t, st, p, "diy-key", now, "host.reboot")
	view, token, err := st.AddKey(p.ID, "control", []string{apikey.ScopeControl}, 0)
	if err != nil {
		t.Fatalf("AddKey control: %v", err)
	}
	var controlID string
	for _, k := range view.Keys {
		if k.Name == "control" {
			controlID = k.ID
		}
	}
	if controlID == "" {
		t.Fatal("control key id not found")
	}
	h := srv.Handler()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/commands?wait=2s", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		done <- serve(h, req)
	}()
	time.Sleep(30 * time.Millisecond)
	if err := st.RevokeKey(p.ID, controlID); err != nil {
		t.Fatalf("RevokeKey: %v", err)
	}
	if _, err := srv.cfg.Control.Submit(p.ID, "diy-key", "host.reboot", nil, true, "test"); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	select {
	case rr := <-done:
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("revoked long poll status = %d body=%s", rr.Code, rr.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("revoked long poll did not return")
	}
	commands := srv.cfg.Control.List(p.ID, 10)
	if len(commands) != 1 || string(commands[0].Status) != "pending" {
		t.Fatalf("revoked delivery claimed command: %+v", commands)
	}
	raw, err := os.ReadFile(testAuditPath(t, srv))
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	if !strings.Contains(string(raw), `"event":"command_unauthorized"`) {
		t.Fatalf("post-wait revocation was not audited: %s", raw)
	}
}

func testAuditPath(t *testing.T, srv *Server) string {
	t.Helper()
	return srv.cfg.AuditPath
}

func TestCommandResultAuthFailureIsAudited(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/commands/cmd_x/result",
		strings.NewReader(`{"status":"succeeded","result":{}}`))
	req.Header.Set("Authorization", "Bearer diyo_bad_token")
	req.Header.Set("Content-Type", "application/json")
	if rr := serve(srv.Handler(), req); rr.Code != http.StatusUnauthorized {
		t.Fatalf("result auth status = %d", rr.Code)
	}
	raw, err := os.ReadFile(srv.cfg.AuditPath)
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	if !strings.Contains(string(raw), `"event":"command_unauthorized"`) {
		t.Fatalf("result auth failure was not audited: %s", raw)
	}
	_ = st
}

func TestCommandLongPollLimitsWaitersPerProject(t *testing.T) {
	now := time.Now().UTC()
	srv, st := testServer(t, 60, now)
	p, _ := project(t, st, "key-1", "diy-key")
	key := controlKey(t, st, p.ID)
	h := srv.Handler()
	done := make(chan int, 4)
	for i := 0; i < 4; i++ {
		go func() {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/commands?wait=200ms", nil)
			req.Header.Set("Authorization", "Bearer "+key)
			done <- serve(h, req).Code
		}()
	}
	time.Sleep(60 * time.Millisecond)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/commands?wait=200ms", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rr := serve(h, req)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("extra waiter status = %d body=%s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
	for i := 0; i < 4; i++ {
		select {
		case code := <-done:
			if code != http.StatusNoContent {
				t.Fatalf("waiter status = %d, want 204", code)
			}
		case <-time.After(time.Second):
			t.Fatal("waiter did not finish")
		}
	}
}
