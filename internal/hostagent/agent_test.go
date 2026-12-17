package hostagent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hutchx86/diy-orchestrator/internal/info"
)

const (
	reportKey  = "diyo_aaaaaaaaaaaaaaaa_report-secret"
	controlKey = "diyo_bbbbbbbbbbbbbbbb_control-secret"
)

type fakeOrchestrator struct {
	mu sync.Mutex

	reports    []info.DeviceInfo
	reportRaw  [][]byte
	reportAuth []string

	commandAuth []string
	queue       []command

	resultAuth []string
	resultIDs  []string
	results    []commandResult

	reportStatus int
	resultStatus int
}

func newFakeOrchestrator(t *testing.T) (*fakeOrchestrator, *httptest.Server) {
	t.Helper()
	f := &fakeOrchestrator{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/report", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var d info.DeviceInfo
		decodeErr := json.Unmarshal(body, &d)
		f.mu.Lock()
		f.reportAuth = append(f.reportAuth, r.Header.Get("Authorization"))
		f.reportRaw = append(f.reportRaw, body)
		if decodeErr == nil {
			f.reports = append(f.reports, d)
		}
		status := f.reportStatus
		f.mu.Unlock()
		if status == 0 {
			status = http.StatusAccepted
		}
		if status != http.StatusAccepted {
			w.WriteHeader(status)
			fmt.Fprintf(w, "auth=%s report=%s", r.Header.Get("Authorization"), body)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, `{"accepted":true}`)
	})
	mux.HandleFunc("GET /api/v1/commands", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.commandAuth = append(f.commandAuth, r.Header.Get("Authorization"))
		var cmd command
		if len(f.queue) > 0 {
			cmd = f.queue[0]
			f.queue = f.queue[1:]
		}
		f.mu.Unlock()
		if cmd.ID == "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"command": cmd})
	})
	mux.HandleFunc("POST /api/v1/commands/{id}/result", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var result commandResult
		json.Unmarshal(body, &result)
		f.mu.Lock()
		f.resultAuth = append(f.resultAuth, r.Header.Get("Authorization"))
		f.resultIDs = append(f.resultIDs, r.PathValue("id"))
		f.results = append(f.results, result)
		status := f.resultStatus
		f.mu.Unlock()
		if status == 0 {
			status = http.StatusOK
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			fmt.Fprintf(w, "auth=%s result=%s", r.Header.Get("Authorization"), body)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return f, srv
}

func fixedNow() time.Time {
	return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
}

func newTestAgent(t *testing.T, srv *httptest.Server, collector *Collector, logger *log.Logger) *Agent {
	t.Helper()
	if collector == nil {
		collector = testCollector(t)
	}
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	a, err := New(Config{
		Endpoint:        srv.URL,
		ReportKey:       reportKey,
		ControlKey:      controlKey,
		Hostname:        "host-a",
		HostUUID:        "machine-1",
		Version:         "1.2.3",
		Address:         "192.0.2.10",
		Interval:        10 * time.Millisecond,
		ControlInterval: 5 * time.Millisecond,
		StateDir:        t.TempDir(),
		HTTPClient:      srv.Client(),
		Collector:       collector,
		Logger:          logger,
		Now:             fixedNow,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func metric(t *testing.T, d info.DeviceInfo, key string) info.Metric {
	t.Helper()
	for _, m := range d.Metrics {
		if m.Key == key {
			return m
		}
	}
	t.Fatalf("metric %q is missing from %v", key, d.Metrics)
	return info.Metric{}
}

func state(t *testing.T, d info.DeviceInfo, key string) info.State {
	t.Helper()
	for _, s := range d.States {
		if s.Key == key {
			return s
		}
	}
	t.Fatalf("state %q is missing from %v", key, d.States)
	return info.State{}
}

func TestReportOnceShape(t *testing.T) {
	f, srv := newFakeOrchestrator(t)
	c := testCollector(t)
	if _, err := c.Collect(); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, c.ProcStat, "cpu  200 0 200 1400 0 0 0 0 0 0\n")
	a := newTestAgent(t, srv, c, nil)

	if err := a.reportOnce(context.Background()); err != nil {
		t.Fatalf("reportOnce: %v", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reports) != 1 {
		t.Fatalf("reports = %d, want 1", len(f.reports))
	}
	if got := f.reportAuth[0]; got != "Bearer "+reportKey {
		t.Fatalf("Authorization = %q", got)
	}
	d := f.reports[0]
	if err := d.Validate(); err != nil {
		t.Fatalf("report does not validate: %v", err)
	}
	if d.Schema != info.SchemaV1 || d.Kind != "diy-host" {
		t.Fatalf("schema/kind = %q/%q", d.Schema, d.Kind)
	}
	if d.HostUUID != "machine-1" {
		t.Fatalf("host uuid = %q", d.HostUUID)
	}
	if d.Instance.ID != "host-a" || d.Instance.Name != "host-a" {
		t.Fatalf("instance = %+v", d.Instance)
	}
	if d.Instance.Model != "Host agent" || d.Instance.Version != "1.2.3" {
		t.Fatalf("model/version = %q/%q", d.Instance.Model, d.Instance.Version)
	}
	if d.Instance.Address != "192.0.2.10" {
		t.Fatalf("address = %q", d.Instance.Address)
	}
	if d.Instance.UptimeSeconds != 12345 || d.Instance.Health != "ok" {
		t.Fatalf("uptime/health = %d/%q", d.Instance.UptimeSeconds, d.Instance.Health)
	}
	if d.Outage != nil {
		t.Fatalf("outage = %+v, want nil", d.Outage)
	}
	for _, want := range []string{"host.update", "host.deploy", "host.undeploy"} {
		found := false
		for _, cap := range d.Capabilities {
			if cap == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("capabilities = %v, missing %s", d.Capabilities, want)
		}
	}

	cpu := metric(t, d, "cpu.percent")
	if v, ok := info.Number(cpu.Value); !ok || v != 25 {
		t.Fatalf("cpu = %v", cpu.Value)
	}
	memUsed := metric(t, d, "mem.used_bytes")
	if v, ok := info.Number(memUsed.Value); !ok || v != 600*1024 {
		t.Fatalf("mem used = %v", memUsed.Value)
	}
	diskTotal := metric(t, d, "disk.total_bytes")
	if v, ok := info.Number(diskTotal.Value); !ok || v != 1000*4096 {
		t.Fatalf("disk total = %v", diskTotal.Value)
	}
	temp := metric(t, d, "temp.celsius")
	if v, ok := info.Number(temp.Value); !ok || v != 45 {
		t.Fatalf("temp = %v", temp.Value)
	}
	load := metric(t, d, "load.1")
	if v, ok := info.Number(load.Value); !ok || v != 0.5 {
		t.Fatalf("load = %v", load.Value)
	}

	for key, want := range map[string]string{
		"os.distribution": "Debian GNU/Linux 13 (trixie)",
		"kernel":          "6.12.0-test",
		"agent.version":   "1.2.3",
		"hostname":        "host-a",
	} {
		s := state(t, d, key)
		if s.Value != want || s.Severity != "ok" {
			t.Fatalf("state %q = %+v", key, s)
		}
	}
	if _, ok := state(t, d, "arch").Value.(string); !ok {
		t.Fatalf("arch state is not a string: %+v", state(t, d, "arch"))
	}
}

func TestUnsupportedActionResult(t *testing.T) {
	f, srv := newFakeOrchestrator(t)
	f.queue = []command{{ID: "cmd_1", Action: "host.reboot"}}
	a := newTestAgent(t, srv, nil, nil)

	if err := a.pollOnce(context.Background()); err != nil {
		t.Fatalf("pollOnce: %v", err)
	}

	f.mu.Lock()
	if len(f.results) != 1 {
		t.Fatalf("results = %d, want 1", len(f.results))
	}
	if got := f.resultAuth[0]; got != "Bearer "+controlKey {
		t.Fatalf("result Authorization = %q", got)
	}
	if f.resultIDs[0] != "cmd_1" {
		t.Fatalf("result id = %q", f.resultIDs[0])
	}
	res := f.results[0]
	f.mu.Unlock()

	if res.Status != "failed" {
		t.Fatalf("status = %q", res.Status)
	}
	if !strings.Contains(res.Error, "host.reboot") {
		t.Fatalf("error %q does not name the action", res.Error)
	}
	if got := res.Result["action"]; got != "host.reboot" {
		t.Fatalf("result action = %v", got)
	}

	// A redelivery is answered with the remembered result, not re-executed.
	f.mu.Lock()
	f.queue = []command{{ID: "cmd_1", Action: "host.reboot"}}
	f.mu.Unlock()
	if err := a.pollOnce(context.Background()); err != nil {
		t.Fatalf("second pollOnce: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.results) != 2 {
		t.Fatalf("results after redelivery = %d, want 2", len(f.results))
	}
	if f.results[1].Status != "failed" || !strings.Contains(f.results[1].Error, "host.reboot") {
		t.Fatalf("redelivered result = %+v", f.results[1])
	}
}

func TestDeployRunsInstallerWithTokenInEnvironment(t *testing.T) {
	script := `#!/bin/sh
printf '%s\n' "$@" > "$DEPLOY_OUT"
printf '%s' "${DIY_ORCHESTRATOR_TOKEN:-}" > "$DEPLOY_TOKEN_OUT"
`
	var hits int
	mux := http.NewServeMux()
	mux.HandleFunc("GET /install/diy-port.sh", func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "text/x-shellscript")
		io.WriteString(w, script)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	a, err := New(Config{
		Endpoint:   srv.URL,
		ReportKey:  "report-key",
		ControlKey: "control-key",
		Hostname:   "host-a",
		StateDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(t.TempDir(), "args")
	tokenFile := filepath.Join(t.TempDir(), "token")
	t.Setenv("DEPLOY_OUT", argsFile)
	t.Setenv("DEPLOY_TOKEN_OUT", tokenFile)

	token := "diyoe_secret_token"
	params := withInstall(t, "diy-port", map[string]any{
		"project_id":    "proj-1",
		"project_name":  "Port One",
		"kind":          "diy-port",
		"token":         token,
		"console":       "192.0.2.10",
		"instance_name": "main",
		"parent_iface":  "eth0",
		"accel":         "rknn",
	})
	res := a.execute(context.Background(), command{Action: "host.deploy", Params: params})
	if res.Status != "succeeded" {
		t.Fatalf("deploy = %+v", res)
	}
	if got := res.Result["project_id"]; got != "proj-1" {
		t.Fatalf("project_id = %v", got)
	}
	if hits != 1 {
		t.Fatalf("installer downloads = %d, want 1", hits)
	}

	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--orchestrator", srv.URL, "--console", "192.0.2.10", "--name", "main", "--parent-iface", "eth0", "--accel", "rknn"} {
		if !strings.Contains(string(args), want) {
			t.Errorf("installer args missing %q: %s", want, args)
		}
	}
	if strings.Contains(string(args), token) {
		t.Fatal("enrollment token was passed in argv")
	}
	gotToken, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotToken) != token {
		t.Fatalf("token from environment = %q", gotToken)
	}

	marker := filepath.Join(a.stateDir, "deployments", "proj-1.json")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("deployment marker: %v", err)
	}

	res = a.execute(context.Background(), command{Action: "host.deploy", Params: params})
	if res.Status != "succeeded" || res.Result["already"] != true {
		t.Fatalf("replayed deploy = %+v", res)
	}
	if hits != 1 {
		t.Fatalf("installer re-ran on redelivery: downloads = %d", hits)
	}

	params["force"] = true
	res = a.execute(context.Background(), command{Action: "host.deploy", Params: params})
	if res.Status != "succeeded" || res.Result["already"] == true {
		t.Fatalf("forced deploy = %+v", res)
	}
	if hits != 2 {
		t.Fatalf("forced deploy downloads = %d, want 2", hits)
	}
}

func TestDeployKeyUsesKeyInstaller(t *testing.T) {
	script := `#!/bin/sh
printf '%s\n' "$@" > "$DEPLOY_OUT"
`
	var hits int
	mux := http.NewServeMux()
	mux.HandleFunc("GET /install/diy-key.sh", func(w http.ResponseWriter, r *http.Request) {
		hits++
		io.WriteString(w, script)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	a, err := New(Config{
		Endpoint:   srv.URL,
		ReportKey:  "report-key",
		ControlKey: "control-key",
		Hostname:   "host-a",
		StateDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(t.TempDir(), "args")
	t.Setenv("DEPLOY_OUT", argsFile)
	res := a.execute(context.Background(), command{Action: "host.deploy", Params: withInstall(t, "diy-key", map[string]any{
		"project_id": "proj-key", "project_name": "Key One", "kind": "diy-key",
		"token": "diyoe_key_token", "console": "192.0.2.20", "instance_name": "main",
		"parent_iface": "eth0", "accel": "auto",
	})})
	if res.Status != "succeeded" {
		t.Fatalf("deploy = %+v", res)
	}
	if hits != 1 {
		t.Fatalf("installer downloads = %d", hits)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--orchestrator", srv.URL, "--name", "main", "--console", "192.0.2.20", "--parent-iface", "eth0"} {
		if !strings.Contains(string(args), want) {
			t.Errorf("installer args missing %q: %s", want, args)
		}
	}
	if strings.Contains(string(args), "--accel") {
		t.Fatalf("diy-key installer received diy-port accel: %s", args)
	}
	marker, err := os.ReadFile(filepath.Join(a.stateDir, "deployments", "proj-key.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(marker), "diy-key-instance-main.service") || !strings.Contains(string(marker), "/opt/diy-key") {
		t.Fatalf("marker = %s", marker)
	}
}

func TestUndeployKeyUsesInstanceManager(t *testing.T) {
	root := t.TempDir()
	keyDir := filepath.Join(root, "opt", "diy-key")
	if err := os.MkdirAll(filepath.Join(keyDir, "venv", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(root, "args")
	pwdFile := filepath.Join(root, "pwd")
	python := filepath.Join(keyDir, "venv", "bin", "python")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$UNDEPLOY_ARGS\"\npwd > \"$UNDEPLOY_PWD\"\n"
	if err := os.WriteFile(python, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UNDEPLOY_ARGS", argsFile)
	t.Setenv("UNDEPLOY_PWD", pwdFile)
	envFile := filepath.Join(keyDir, "diykey", "instances", "main", "diykey.env")
	if err := os.MkdirAll(filepath.Dir(envFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envFile, []byte("DIY_ORCHESTRATOR_KEY=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	a, err := New(Config{
		Endpoint:   "https://orchestrator.example",
		ReportKey:  "report-key",
		ControlKey: "control-key",
		Hostname:   "host-a",
		StateDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.saveDeployment(deploymentMarker{
		ProjectID: "proj-key", Kind: "diy-key", Instance: "main",
		Unit: "diy-key-instance-main.service", Dir: keyDir, DeployedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	res := a.execute(context.Background(), command{Action: "host.undeploy", Params: map[string]any{
		"project_id": "proj-key",
	}})
	if res.Status != "succeeded" {
		t.Fatalf("undeploy = %+v", res)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), "core/instance_manager.py destroy main --keep-state") {
		t.Fatalf("instance manager args = %s", args)
	}
	pwd, err := os.ReadFile(pwdFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(pwd)) != filepath.Join(keyDir, "diykey") {
		t.Fatalf("instance manager cwd = %s", pwd)
	}
	if _, err := os.Stat(envFile); !os.IsNotExist(err) {
		t.Fatalf("orchestrator env still exists: %v", err)
	}
	if _, err := os.Stat(a.deploymentPath("proj-key")); !os.IsNotExist(err) {
		t.Fatalf("marker still exists: %v", err)
	}
}

func TestDeploySDWANUsesHubInstaller(t *testing.T) {
	script := `#!/bin/sh
printf '%s\n' "$@" > "$DEPLOY_OUT"
`
	mux := http.NewServeMux()
	mux.HandleFunc("GET /install/diy-sdwan.sh", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, script)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	a, err := New(Config{
		Endpoint:   srv.URL,
		ReportKey:  "report-key",
		ControlKey: "control-key",
		Hostname:   "host-a",
		StateDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(t.TempDir(), "args")
	t.Setenv("DEPLOY_OUT", argsFile)
	res := a.execute(context.Background(), command{Action: "host.deploy", Params: withInstall(t, "diy-sdwan", map[string]any{
		"project_id": "proj-sdwan", "project_name": "SD-WAN Hub", "kind": "diy-sdwan",
		"token": "diyoe_sdwan_token", "console": "ignored", "instance_name": "main",
		"parent_iface": "ignored", "accel": "auto",
	})})
	if res.Status != "succeeded" {
		t.Fatalf("deploy = %+v", res)
	}
	if res.Result["unit"] != "sdwand.service" || res.Result["hub_firewall"] != "off" {
		t.Fatalf("result = %+v", res.Result)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--orchestrator", srv.URL, "--name", "main"} {
		if !strings.Contains(string(args), want) {
			t.Errorf("installer args missing %q: %s", want, args)
		}
	}
	for _, unwanted := range []string{"--console", "--parent-iface", "--accel"} {
		if strings.Contains(string(args), unwanted) {
			t.Errorf("sdwan installer received %q: %s", unwanted, args)
		}
	}
	marker, err := os.ReadFile(filepath.Join(a.stateDir, "deployments", "proj-sdwan.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(marker), "sdwand.service") || !strings.Contains(string(marker), "/opt/sdwan") {
		t.Fatalf("marker = %s", marker)
	}
}

func TestUndeploySDWANRemovesUnitAndEnv(t *testing.T) {
	root := t.TempDir()
	a, err := New(Config{
		Endpoint:   "https://orchestrator.example",
		ReportKey:  "report-key",
		ControlKey: "control-key",
		Hostname:   "host-a",
		StateDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	a.systemRoot = root
	var calls []string
	a.runSystemctl = func(_ context.Context, args ...string) error {
		calls = append(calls, strings.Join(args, " "))
		return nil
	}
	var wgCalls []string
	a.runWGQuick = func(_ context.Context, args ...string) error {
		wgCalls = append(wgCalls, strings.Join(args, " "))
		return nil
	}
	unitPath := filepath.Join(root, "etc/systemd/system/sdwand.service")
	envPath := filepath.Join(root, "etc/sdwand/env")
	confPath := filepath.Join(root, "etc/wireguard/wg0.conf")
	forwarding := filepath.Join(root, "etc/sysctl.d/99-sdwand-forwarding.conf")
	password := filepath.Join(root, "etc/sdwand/web-password")
	for path, content := range map[string]string{
		unitPath: "[Unit]\n", envPath: "DIY_ORCHESTRATOR_KEY=x\n", confPath: "[Interface]\n",
		forwarding: "net.ipv4.ip_forward = 1\n", password: "secret\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.saveDeployment(deploymentMarker{
		ProjectID: "proj-sdwan", Kind: "diy-sdwan", Instance: "main",
		Unit: "sdwand.service", Dir: "/opt/sdwan", Iface: "wg0", DeployedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	res := a.execute(context.Background(), command{Action: "host.undeploy", Params: map[string]any{
		"project_id": "proj-sdwan",
	}})
	if res.Status != "succeeded" {
		t.Fatalf("undeploy = %+v", res)
	}
	for _, path := range []string{unitPath, envPath, confPath, forwarding, password, a.deploymentPath("proj-sdwan")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s still exists: %v", path, err)
		}
	}
	want := []string{"disable --now sdwand.service", "daemon-reload"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("systemctl calls = %v, want %v", calls, want)
	}
	if !reflect.DeepEqual(wgCalls, []string{"down wg0"}) {
		t.Fatalf("wg-quick calls = %v", wgCalls)
	}
	if res.Result["state_retained"] == "" {
		t.Fatal("result does not name retained state")
	}
}

func TestDeployFailureDoesNotLeakToken(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /install/diy-port.sh", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "#!/bin/sh\nexit 7\n")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	a, err := New(Config{
		Endpoint:   srv.URL,
		ReportKey:  "report-key",
		ControlKey: "control-key",
		Hostname:   "host-a",
		StateDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	token := "diyoe_should_not_leak"
	res := a.execute(context.Background(), command{Action: "host.deploy", Params: map[string]any{
		"project_id": "proj-1", "project_name": "Port One", "kind": "diy-port",
		"token": token, "console": "192.0.2.10", "instance_name": "main", "accel": "auto",
	}})
	if res.Status != "failed" {
		t.Fatalf("deploy = %+v", res)
	}
	if strings.Contains(res.Error, token) {
		t.Fatalf("error leaked token: %q", res.Error)
	}
	if strings.Contains(fmt.Sprint(res.Result), token) {
		t.Fatalf("result leaked token: %+v", res.Result)
	}
}

func TestDeployRejectsMissingInstallDescriptor(t *testing.T) {
	a, err := New(Config{
		Endpoint:   "https://orchestrator.example",
		ReportKey:  "report-key",
		ControlKey: "control-key",
		Hostname:   "host-a",
		StateDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	res := a.execute(context.Background(), command{Action: "host.deploy", Params: map[string]any{
		"project_id": "proj-1", "kind": "diy-switch", "token": "diyoe_x",
	}})
	if res.Status != "failed" || !strings.Contains(res.Error, "install is required") {
		t.Fatalf("deploy = %+v", res)
	}
}

func TestDeployRejectsInvalidInstallDescriptor(t *testing.T) {
	a, err := New(Config{
		Endpoint:   "https://orchestrator.example",
		ReportKey:  "report-key",
		ControlKey: "control-key",
		Hostname:   "host-a",
		StateDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]map[string]any{
		"installer path": {
			"console": "required",
			"host":    map[string]any{"installer": "https://evil.example/install/x.sh"},
		},
		"installer traversal": {
			"console": "required",
			"host":    map[string]any{"installer": "/install/../etc/passwd"},
		},
		"source dir": {
			"console": "required",
			"host":    map[string]any{"installer": "/install/x.sh", "source_dir": "../../etc"},
		},
		"console mode": {
			"console": "sometimes",
			"host":    map[string]any{"installer": "/install/x.sh"},
		},
	}
	for name, descriptor := range cases {
		params := map[string]any{
			"project_id": "proj-1", "kind": "diy-port", "token": "diyoe_x",
			"install": descriptor,
		}
		res := a.execute(context.Background(), command{Action: "host.deploy", Params: params})
		if res.Status != "failed" || !strings.Contains(res.Error, "install.") {
			t.Errorf("%s: deploy = %+v", name, res)
		}
	}
}

func TestUndeployRemovesUnitAndMarker(t *testing.T) {
	root := t.TempDir()
	a, err := New(Config{
		Endpoint:   "https://orchestrator.example",
		ReportKey:  "report-key",
		ControlKey: "control-key",
		Hostname:   "host-a",
		StateDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	a.systemRoot = root
	var calls []string
	a.runSystemctl = func(_ context.Context, args ...string) error {
		calls = append(calls, strings.Join(args, " "))
		return nil
	}

	unit := "aiport-instance-main.service"
	unitPath := filepath.Join(root, "etc/systemd/system", unit)
	dropin := filepath.Join(unitPath+".d", "10-orchestrator.conf")
	envPath := filepath.Join(root, "etc/diy-port", "orchestrator-main.env")
	for path, content := range map[string]string{
		unitPath: "[Unit]\n",
		dropin:   "[Service]\n",
		envPath:  "DIY_ORCHESTRATOR_ENDPOINT=x\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	portDir := filepath.Join(root, "opt", "diy-port")
	registryPath := filepath.Join(portDir, "diyport", "instances", "registry.json")
	if err := os.MkdirAll(filepath.Dir(registryPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(registryPath, []byte(`{"main":{"name":"main"},"other":{"name":"other"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.saveDeployment(deploymentMarker{
		ProjectID: "proj-1", ProjectName: "Port One", Kind: "diy-port",
		Instance: "main", Unit: unit, Dir: portDir, DeployedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}

	res := a.execute(context.Background(), command{Action: "host.undeploy", Params: map[string]any{
		"project_id": "proj-1",
	}})
	if res.Status != "succeeded" {
		t.Fatalf("undeploy = %+v", res)
	}
	for _, path := range []string{unitPath, envPath, filepath.Dir(dropin), a.deploymentPath("proj-1")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s still exists: %v", path, err)
		}
	}
	want := []string{"disable --now " + unit, "daemon-reload"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("systemctl calls = %v, want %v", calls, want)
	}
	registry, err := os.ReadFile(registryPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(registry), `"main"`) || !strings.Contains(string(registry), `"other"`) {
		t.Fatalf("registry after undeploy = %s", registry)
	}
}

func TestCommandHistorySurvivesRestart(t *testing.T) {
	stateDir := t.TempDir()
	cfg := Config{Endpoint: "https://orch.example", ReportKey: "report-key", ControlKey: "control-key", Hostname: "host-a", StateDir: stateDir}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.saveCommandStatus("cmd-1", "succeeded"); err != nil {
		t.Fatal(err)
	}
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if b.history["cmd-1"] != "succeeded" {
		t.Fatalf("history = %#v", b.history)
	}
}

func TestUndeployWithoutMarkerFails(t *testing.T) {
	a, err := New(Config{
		Endpoint:   "https://orchestrator.example",
		ReportKey:  "report-key",
		ControlKey: "control-key",
		Hostname:   "host-a",
		StateDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	res := a.execute(context.Background(), command{Action: "host.undeploy", Params: map[string]any{
		"project_id": "proj-1",
	}})
	if res.Status != "failed" || !strings.Contains(res.Error, "no deployment marker") {
		t.Fatalf("undeploy = %+v", res)
	}
}

func TestRunReportsAndPolls(t *testing.T) {
	f, srv := newFakeOrchestrator(t)
	f.queue = []command{{ID: "cmd_2", Action: "host.reboot"}}
	a := newTestAgent(t, srv, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if err := a.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reports) == 0 {
		t.Fatal("no reports were sent")
	}
	if len(f.commandAuth) == 0 {
		t.Fatal("no command polls were sent")
	}
	if len(f.results) != 1 {
		t.Fatalf("results = %d, want 1", len(f.results))
	}
}

func TestReportOutageAfterFailure(t *testing.T) {
	f, srv := newFakeOrchestrator(t)
	f.reportStatus = http.StatusInternalServerError
	a := newTestAgent(t, srv, nil, nil)

	if err := a.reportOnce(context.Background()); err == nil {
		t.Fatal("expected the 500 report to fail")
	}
	statePath := filepath.Join(a.outage.path)
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("outage state was not written: %v", err)
	}

	f.mu.Lock()
	f.reportStatus = 0
	f.mu.Unlock()
	if err := a.reportOnce(context.Background()); err != nil {
		t.Fatalf("successful report: %v", err)
	}

	f.mu.Lock()
	d := f.reports[len(f.reports)-1]
	f.mu.Unlock()
	if d.Outage == nil {
		t.Fatal("outage is missing from the first successful report")
	}
	if d.Outage.Failures != 1 || !strings.Contains(d.Outage.LastError, "HTTP 500") {
		t.Fatalf("outage = %+v", d.Outage)
	}
	if d.Outage.Restarted {
		t.Fatal("outage was marked restarted without a restart")
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("outage state remained after success: %v", err)
	}
}

func TestKeyAndBodyRedaction(t *testing.T) {
	f, srv := newFakeOrchestrator(t)
	f.reportStatus = http.StatusUnauthorized
	f.resultStatus = http.StatusBadRequest
	f.queue = []command{{ID: "cmd_3", Action: "host.reboot"}}

	var logs bytes.Buffer
	a := newTestAgent(t, srv, nil, log.New(&logs, "", 0))

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if err := a.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := logs.String()
	if !strings.Contains(got, "HTTP 401") {
		t.Fatalf("log does not contain the report failure: %q", got)
	}
	for _, secret := range []string{reportKey, controlKey, `"diy.info/v1"`, `"metrics"`, "auth=Bearer"} {
		if strings.Contains(got, secret) {
			t.Fatalf("log leaked %q: %s", secret, got)
		}
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := fixedNow()
	if got := parseRetryAfter("5", now); got != 5*time.Second {
		t.Fatalf("seconds = %s", got)
	}
	future := now.Add(7 * time.Second).Format(http.TimeFormat)
	if got := parseRetryAfter(future, now); got != 7*time.Second {
		t.Fatalf("HTTP date = %s", got)
	}
	if got := parseRetryAfter("nonsense", now); got != 0 {
		t.Fatalf("invalid = %s", got)
	}
	if got := parseRetryAfter("86400", now); got != 15*time.Minute {
		t.Fatalf("uncapped seconds = %s", got)
	}
	far := now.Add(24 * time.Hour).Format(http.TimeFormat)
	if got := parseRetryAfter(far, now); got != 15*time.Minute {
		t.Fatalf("uncapped HTTP date = %s", got)
	}
}

func TestIntegrationBoundaryCodes(t *testing.T) {
	if got := integrationErrorCode([]byte(`{"error":{"code":"unknown_integration"}}`)); got != "unknown_integration" {
		t.Fatalf("code = %q", got)
	}
	if got := integrationErrorCode([]byte(`not json`)); got != "" {
		t.Fatalf("bad body code = %q", got)
	}
	err := &statusError{Op: "report", Code: 422, IntegrationCode: "unknown_integration"}
	if got := integrationCode(err); got != "unknown_integration" {
		t.Fatalf("integrationCode = %q", got)
	}
	if got := err.Error(); got != "report: HTTP 422 (unknown_integration)" {
		t.Fatalf("Error() = %q", got)
	}
}

func TestRetryCommandWakesBothLoops(t *testing.T) {
	a := &Agent{
		wakeReport:  make(chan struct{}, 1),
		wakeControl: make(chan struct{}, 1),
	}
	res := a.execute(context.Background(), command{Action: "orchestrator.retry"})
	if res.Status != "succeeded" || res.Result["retry"] != true {
		t.Fatalf("result = %+v", res)
	}
	for name, ch := range map[string]chan struct{}{
		"report": a.wakeReport, "control": a.wakeControl,
	} {
		select {
		case <-ch:
		default:
			t.Fatalf("%s wake was not delivered", name)
		}
	}
}

func TestRequestRetryFlag(t *testing.T) {
	dir := t.TempDir()
	a := &Agent{stateDir: dir}
	if a.consumeRetryFlag() {
		t.Fatal("consumed a flag that was not there")
	}
	if err := RequestRetry(dir); err != nil {
		t.Fatalf("RequestRetry: %v", err)
	}
	if !a.consumeRetryFlag() {
		t.Fatal("the flag was not consumed")
	}
	if a.consumeRetryFlag() {
		t.Fatal("the flag was consumed twice")
	}
}

func TestLoopsRetryAtTheFlatInterval(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	outage, err := newOutageTracker(t.TempDir(), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{
		endpoint: srv.URL, reportURL: srv.URL + "/api/v1/report",
		commandsURL: srv.URL + "/api/v1/commands",
		reportKey:   reportKey, controlKey: controlKey,
		hostname: "host-a", version: "test",
		interval: 5 * time.Second, control: 5 * time.Second,
		client: srv.Client(), collector: NewCollector(),
		logger: log.New(io.Discard, "", 0),
		now:    fixedNow, outage: outage,
		wakeReport: make(chan struct{}, 1), wakeControl: make(chan struct{}, 1),
	}
	var reportWait, controlWait time.Duration
	a.waitFn = func(_ context.Context, d time.Duration, wake <-chan struct{}) bool {
		if wake == a.wakeReport {
			reportWait = d
		} else {
			controlWait = d
		}
		return false
	}
	a.reportLoop(context.Background())
	a.controlLoop(context.Background())
	if reportWait != 5*time.Second {
		t.Fatalf("report wait = %s, want 5s", reportWait)
	}
	if controlWait != 5*time.Second {
		t.Fatalf("control wait = %s, want 5s", controlWait)
	}
}

func TestControlHonoursRetryAfterAndUnauthorized(t *testing.T) {
	for _, tc := range []struct {
		status int
		retry  string
		want   time.Duration
	}{
		{http.StatusTooManyRequests, "7", 7 * time.Second},
		{http.StatusServiceUnavailable, "90", 90 * time.Second},
		{http.StatusUnauthorized, "", 5 * time.Minute},
		{http.StatusUnprocessableEntity, "", 60 * time.Second},
		{http.StatusServiceUnavailable, "", 5 * time.Second},
	} {
		t.Run(fmt.Sprintf("%d-%s", tc.status, tc.retry), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.retry != "" {
					w.Header().Set("Retry-After", tc.retry)
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			a := &Agent{
				endpoint: srv.URL, reportURL: srv.URL + "/api/v1/report",
				commandsURL: srv.URL + "/api/v1/commands",
				reportKey:   reportKey, controlKey: controlKey,
				hostname: "host-a", version: "test",
				interval: 5 * time.Second, control: 5 * time.Second,
				client: srv.Client(), collector: NewCollector(),
				logger:     log.New(io.Discard, "", 0),
				now:        fixedNow,
				wakeReport: make(chan struct{}, 1), wakeControl: make(chan struct{}, 1),
			}
			var got time.Duration
			a.waitFn = func(_ context.Context, d time.Duration, _ <-chan struct{}) bool {
				got = d
				return false
			}
			a.controlLoop(context.Background())
			if got != tc.want {
				t.Fatalf("control wait = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestReportBackfillsBufferedSamples(t *testing.T) {
	f, srv := newFakeOrchestrator(t)
	c := testCollector(t)
	if _, err := c.Collect(); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, c.ProcStat, "cpu  200 0 200 1400 0 0 0 0 0 0\n")
	a := newTestAgent(t, srv, c, nil)
	base := time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)
	current := base
	a.now = func() time.Time { return current }

	f.mu.Lock()
	f.reportStatus = http.StatusServiceUnavailable
	f.mu.Unlock()
	current = base.Add(time.Minute)
	if err := a.reportOnce(context.Background()); err == nil {
		t.Fatal("first report unexpectedly succeeded")
	}
	current = base.Add(2 * time.Minute)
	if err := a.reportOnce(context.Background()); err == nil {
		t.Fatal("second report unexpectedly succeeded")
	}

	f.mu.Lock()
	f.reportStatus = http.StatusAccepted
	f.mu.Unlock()
	current = base.Add(3 * time.Minute)
	if err := a.reportOnce(context.Background()); err != nil {
		t.Fatalf("recovery report: %v", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reports) != 3 {
		t.Fatalf("reports = %d, want 3", len(f.reports))
	}
	if len(f.reports[0].Samples) != 0 {
		t.Fatalf("first failed report carried samples: %+v", f.reports[0].Samples)
	}
	samples := f.reports[2].Samples
	if len(samples) != 2 {
		t.Fatalf("recovery report samples = %d, want 2", len(samples))
	}
	want := []time.Time{base.Add(time.Minute), base.Add(2 * time.Minute)}
	for i := range want {
		if !samples[i].CollectedAt.Equal(want[i]) {
			t.Errorf("sample[%d] at %s, want %s", i, samples[i].CollectedAt, want[i])
		}
		if len(samples[i].Metrics) == 0 {
			t.Errorf("sample[%d] has no metrics", i)
		}
	}
	if !f.reports[2].CollectedAt.Equal(base.Add(3 * time.Minute)) {
		t.Errorf("recovery report collected at %s", f.reports[2].CollectedAt)
	}
}

func TestReportHostRole(t *testing.T) {
	f, srv := newFakeOrchestrator(t)
	_ = f
	a := newTestAgent(t, srv, nil, nil)
	for _, tc := range []struct {
		name       string
		guest      string
		hypervisor string
		role       string
	}{
		{"vm", "kvm", "", "vm"},
		{"hypervisor", "", "proxmox", "hypervisor"},
		{"nested", "kvm", "libvirt", "nested"},
		{"baremetal", "", "", "baremetal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := a.buildReport(fixedNow(), Stats{VirtKnown: true, Guest: tc.guest, Hypervisor: tc.hypervisor}, nil)
			if got := state(t, d, "host.role").Value; got != tc.role {
				t.Fatalf("host.role = %v, want %q", got, tc.role)
			}
			if tc.guest == "" {
				if _, ok := findState(d, "host.guest"); ok {
					t.Fatal("unexpected host.guest")
				}
			} else if got := state(t, d, "host.guest").Value; got != tc.guest {
				t.Fatalf("host.guest = %v, want %q", got, tc.guest)
			}
			if tc.hypervisor == "" {
				if _, ok := findState(d, "host.hypervisor"); ok {
					t.Fatal("unexpected host.hypervisor")
				}
			} else if got := state(t, d, "host.hypervisor").Value; got != tc.hypervisor {
				t.Fatalf("host.hypervisor = %v, want %q", got, tc.hypervisor)
			}
		})
	}
}

func findState(d info.DeviceInfo, key string) (info.State, bool) {
	for _, s := range d.States {
		if s.Key == key {
			return s, true
		}
	}
	return info.State{}, false
}

func TestPendingSamplesStayWithinWireLimit(t *testing.T) {
	f, srv := newFakeOrchestrator(t)
	c := testCollector(t)
	if _, err := c.Collect(); err != nil {
		t.Fatal(err)
	}
	a := newTestAgent(t, srv, c, nil)
	base := time.Date(2026, 12, 6, 4, 0, 0, 0, time.UTC)
	current := base
	a.now = func() time.Time { return current }
	f.mu.Lock()
	f.reportStatus = http.StatusServiceUnavailable
	f.mu.Unlock()
	for i := 0; i < info.MaxReportSamples+100; i++ {
		current = base.Add(time.Duration(i) * time.Minute)
		_ = a.reportOnce(context.Background())
	}
	if len(a.pendingSamples) > info.MaxReportSamples {
		t.Fatalf("pending samples = %d, want at most %d", len(a.pendingSamples), info.MaxReportSamples)
	}
	f.mu.Lock()
	f.reportStatus = http.StatusAccepted
	f.mu.Unlock()
	current = current.Add(time.Minute)
	if err := a.reportOnce(context.Background()); err != nil {
		t.Fatalf("recovery report: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	last := f.reports[len(f.reports)-1]
	if len(last.Samples) > info.MaxReportSamples {
		t.Fatalf("recovery report carried %d samples, want at most %d", len(last.Samples), info.MaxReportSamples)
	}
}

func TestPendingSamplesMergeAndDrop(t *testing.T) {
	a := &Agent{}
	a.addPendingSample(info.Sample{CollectedAt: time.Unix(1, 0), Metrics: map[string]float64{"cpu": 1}})
	a.addPendingSample(info.Sample{CollectedAt: time.Unix(2, 0), Metrics: map[string]float64{"cpu": 2}})
	a.addPendingSample(info.Sample{CollectedAt: time.Unix(3, 0), Metrics: map[string]float64{"cpu": 3}})
	got := a.samplesBefore(time.Unix(3, 0))
	if len(got) != 2 || got[0].CollectedAt.Unix() != 1 || got[1].CollectedAt.Unix() != 2 {
		t.Fatalf("samplesBefore = %+v", got)
	}
	a.dropPendingThrough(time.Unix(2, 0))
	got = a.samplesBefore(time.Unix(4, 0))
	if len(got) != 1 || got[0].CollectedAt.Unix() != 3 {
		t.Fatalf("after drop = %+v", got)
	}
}
