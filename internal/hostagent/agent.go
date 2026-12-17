// Package hostagent implements the diy-host monitoring report and the control
// command poller.
package hostagent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hutchx86/diy-orchestrator/internal/info"
	"github.com/hutchx86/diy-orchestrator/internal/netpolicy"
)

const (
	maxRememberedCommands = 128
	maxResponseBytes      = 1 << 20
	maxPendingSamples     = info.MaxReportSamples
)

var (
	unitNamePattern     = regexp.MustCompile(`^aiport-instance-[A-Za-z0-9_-]+\.service$`)
	instanceNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,12}$`)
	// projectIDPattern keeps a command's project_id from escaping the
	// deployments directory when it is used as a file name.
	projectIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

func runSystemctl(ctx context.Context, args ...string) error {
	return exec.CommandContext(ctx, "systemctl", args...).Run()
}

func runWGQuick(ctx context.Context, args ...string) error {
	return exec.CommandContext(ctx, "wg-quick", args...).Run()
}

// Config is the runtime configuration for one host agent.
type Config struct {
	Endpoint        string
	ReportKey       string
	ControlKey      string
	Hostname        string
	HostUUID        string
	Version         string
	Address         string
	Interval        time.Duration
	ControlInterval time.Duration
	StateDir        string
	ConfigFile      string
	CAFile          string
	// AllowPlaintext lets host.update and host.deploy fetch code from an
	// http:// orchestrator that is not on loopback. Anyone on the network path
	// could then replace what this root agent runs, so it is a lab-only switch.
	AllowPlaintext bool

	HTTPClient *http.Client
	Collector  *Collector
	Logger     *log.Logger
	Now        func() time.Time
}

// Agent reports host statistics and executes typed control commands.
type Agent struct {
	endpoint     string
	reportURL    string
	commandsURL  string
	reportKey    string
	controlKey   string
	hostname     string
	hostUUID     string
	version      string
	address      string
	stateDir     string
	configFile   string
	caFile       string
	systemRoot   string
	runSystemctl func(context.Context, ...string) error
	runWGQuick   func(context.Context, ...string) error
	interval     time.Duration
	control      time.Duration
	plaintext    bool
	allowPlain   bool

	client    *http.Client
	collector *Collector
	logger    *log.Logger
	now       func() time.Time
	outage    *outageTracker
	// wakeReport and wakeControl are separate so one retry request wakes both
	// loops deterministically.
	wakeReport  chan struct{}
	wakeControl chan struct{}
	// waitFn is a test seam; nil uses waitOrWake.
	waitFn func(context.Context, time.Duration, <-chan struct{}) bool

	done        map[string]commandResult
	order       []string
	updatedPath string
	history     map[string]string
	historyErr  string
	// pendingSamples holds readings taken while reports could not be delivered.
	// The sampler fills it independently of the report POST; the first accepted
	// report sends them so the orchestrator can backfill.
	sampleMu       sync.Mutex
	pendingSamples []info.Sample
	// collectMu serializes the metrics collector between the report loop and
	// the independent sampler.
	collectMu sync.Mutex
}

type command struct {
	ID     string         `json:"id"`
	Action string         `json:"action"`
	Params map[string]any `json:"params,omitempty"`
}

type commandResult struct {
	Status string         `json:"status"`
	Result map[string]any `json:"result,omitempty"`
	Error  string         `json:"error,omitempty"`
}

// hostDeployInstall is the install descriptor sent with host.deploy. It comes
// from the integration manifest through the orchestrator, so the agent does not
// need a compiled catalog.
type hostDeployInstall struct {
	Console string         `json:"console"`
	Parent  bool           `json:"parent"`
	Accel   bool           `json:"accel"`
	Host    hostDeployHost `json:"host"`
}

type hostDeployHost struct {
	Installer      string            `json:"installer"`
	UnitPattern    string            `json:"unit_pattern"`
	SourceDir      string            `json:"source_dir"`
	Interface      string            `json:"interface"`
	SingleInstance bool              `json:"single_instance"`
	Result         map[string]string `json:"result"`
}

func (h hostDeployHost) Unit(instance string) string {
	if strings.Contains(h.UnitPattern, "%s") {
		return fmt.Sprintf(h.UnitPattern, instance)
	}
	return h.UnitPattern
}

func (h hostDeployInstall) validate() error {
	switch h.Console {
	case "ignored", "optional", "required":
	default:
		return fmt.Errorf("install.console is invalid")
	}
	parsed, err := url.Parse(h.Host.Installer)
	if err != nil || parsed.Scheme != "" || parsed.Host != "" ||
		!strings.HasPrefix(parsed.Path, "/install/") ||
		parsed.RawQuery != "" || parsed.Fragment != "" || strings.Contains(parsed.Path, "..") {
		return fmt.Errorf("install.host.installer is invalid")
	}
	if h.Host.SourceDir != "" &&
		(!filepath.IsAbs(h.Host.SourceDir) || filepath.Clean(h.Host.SourceDir) != h.Host.SourceDir) {
		return fmt.Errorf("install.host.source_dir is invalid")
	}
	if strings.ContainsAny(h.Host.Interface, " \t\r\n/") {
		return fmt.Errorf("install.host.interface is invalid")
	}
	if strings.ContainsAny(h.Host.UnitPattern, " \t\r\n") {
		return fmt.Errorf("install.host.unit_pattern is invalid")
	}
	return nil
}

// New validates the configuration and builds an agent.
func New(cfg Config) (*Agent, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("endpoint: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("endpoint: scheme must be http or https, got %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("endpoint: host is empty")
	}
	if u.User != nil {
		return nil, errors.New("endpoint: must not contain credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("endpoint: must not contain a query or fragment")
	}
	if strings.TrimSpace(cfg.ReportKey) == "" {
		return nil, errors.New("report key is required")
	}
	if strings.TrimSpace(cfg.Hostname) == "" {
		return nil, errors.New("hostname is required")
	}
	if u.Scheme == "http" && !netpolicy.PlaintextHostAllowed(u.Hostname()) && !cfg.AllowPlaintext {
		return nil, errors.New("plaintext HTTP is only allowed on localhost or a literal private/loopback/CGNAT address; use https or DIY_HOST_ALLOW_PLAINTEXT=1")
	}

	interval := cfg.Interval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	controlInterval := cfg.ControlInterval
	if controlInterval <= 0 {
		controlInterval = 5 * time.Second
	}
	version := cfg.Version
	if version == "" {
		version = "dev"
	}

	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	// A report, command or result carries a bearer key. Never follow a
	// redirect: Go preserves Authorization across a same-host port change.
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	collector := cfg.Collector
	if collector == nil {
		collector = NewCollector()
	}
	logger := cfg.Logger
	if logger == nil {
		logger = log.Default()
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}

	outage, err := newOutageTracker(cfg.StateDir, logger)
	if err != nil {
		return nil, fmt.Errorf("outage state: %w", err)
	}

	agent := &Agent{
		endpoint:     endpoint,
		reportURL:    endpoint + "/api/v1/report",
		commandsURL:  endpoint + "/api/v1/commands",
		reportKey:    strings.TrimSpace(cfg.ReportKey),
		controlKey:   strings.TrimSpace(cfg.ControlKey),
		hostname:     strings.TrimSpace(cfg.Hostname),
		hostUUID:     strings.TrimSpace(cfg.HostUUID),
		version:      version,
		address:      cfg.Address,
		stateDir:     cfg.StateDir,
		configFile:   cfg.ConfigFile,
		caFile:       strings.TrimSpace(cfg.CAFile),
		systemRoot:   "/",
		runSystemctl: runSystemctl,
		runWGQuick:   runWGQuick,
		interval:     interval,
		control:      controlInterval,
		plaintext:    u.Scheme == "http" && !netpolicy.PlaintextHostAllowed(u.Hostname()),
		allowPlain:   cfg.AllowPlaintext,
		client:       client,
		collector:    collector,
		logger:       logger,
		now:          now,
		outage:       outage,
		done:         make(map[string]commandResult),
		history:      make(map[string]string),
		wakeReport:   make(chan struct{}, 1),
		wakeControl:  make(chan struct{}, 1),
	}
	agent.loadCommandHistory()
	return agent, nil
}

func (a *Agent) commandHistoryPath() string {
	if a.stateDir == "" {
		return ""
	}
	return filepath.Join(a.stateDir, "orchestrator-commands.json")
}

func (a *Agent) loadCommandHistory() {
	path := a.commandHistoryPath()
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		a.historyErr = err.Error()
		return
	}
	var payload struct {
		Seen map[string]string `json:"seen"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		a.historyErr = err.Error()
		return
	}
	if payload.Seen == nil {
		a.historyErr = "seen map is missing"
		return
	}
	for id, status := range payload.Seen {
		a.history[id] = status
	}
}

func (a *Agent) saveCommandStatus(id, status string) error {
	path := a.commandHistoryPath()
	if path == "" {
		return nil
	}
	updated := make(map[string]string, len(a.history)+1)
	for key, value := range a.history {
		updated[key] = value
	}
	updated[id] = status
	for len(updated) > maxRememberedCommands {
		for key := range updated {
			if key != id {
				delete(updated, key)
				break
			}
		}
	}
	data, err := json.Marshal(map[string]any{"seen": updated})
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".commands-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	a.history = updated
	return nil
}

// Run reports and polls until ctx is cancelled.
func (a *Agent) Run(ctx context.Context) error {
	if ctx.Err() != nil {
		return nil
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		a.watchRetryFlag(ctx)
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		a.reportLoop(ctx)
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		a.sampleLoop(ctx)
	}()
	if a.controlKey != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.controlLoop(ctx)
		}()
	}
	<-ctx.Done()
	wg.Wait()
	return nil
}

// watchRetryFlag turns the shell command's flag file into a wake for both
// loops. Polling at half a second keeps the command responsive without an
// inotify dependency.
func (a *Agent) watchRetryFlag(ctx context.Context) {
	if a.stateDir == "" {
		return
	}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if a.consumeRetryFlag() {
			a.signalRetry()
		}
	}
}

// signalRetry wakes both loops without blocking.
func (a *Agent) signalRetry() {
	select {
	case a.wakeReport <- struct{}{}:
	default:
	}
	select {
	case a.wakeControl <- struct{}{}:
	default:
	}
}

const retryFlagName = "orchestrator-retry"

// RequestRetry writes the retry flag for a running agent. The agent consumes
// it within a second and reports and polls immediately. The file holds no
// secret and is safe to leave when the agent is stopped.
func RequestRetry(stateDir string) error {
	stateDir = strings.TrimSpace(stateDir)
	if stateDir == "" {
		return errors.New("state directory is required")
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stateDir, retryFlagName), nil, 0o600)
}

func (a *Agent) consumeRetryFlag() bool {
	err := os.Remove(filepath.Join(a.stateDir, retryFlagName))
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		a.logf("diy-host: cannot consume the retry flag: %v", err)
		return true
	}
	return true
}

func (a *Agent) reportLoop(ctx context.Context) {
	for {
		err := a.reportOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			// This agent is the management path for every deployment on the
			// host, so a failed attempt never increases the wait. A recovered
			// orchestrator is noticed within one interval.
			a.logf("report failed: %v; retrying in %s", err, a.interval)
		}
		if !a.wait(ctx, a.interval, a.wakeReport) {
			return
		}
	}
}

func (a *Agent) controlLoop(ctx context.Context) {
	for {
		err := a.pollOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		// The server holds an empty long-poll for 25 seconds. A one second
		// idle pause bounds the next poll without making a queued command wait.
		wait := time.Second
		if err != nil {
			wait = a.control
			var se *statusError
			if errors.As(err, &se) {
				switch {
				case se.RetryAfter > 0:
					wait = se.RetryAfter
				case se.Code == http.StatusUnauthorized || se.Code == http.StatusForbidden:
					wait = 5 * time.Minute
				case se.Code == http.StatusUnprocessableEntity:
					wait = 60 * time.Second
				}
			}
			a.logf("control poll failed: %v; retrying in %s", err, wait)
		}
		if !a.wait(ctx, wait, a.wakeControl) {
			return
		}
	}
}

func (a *Agent) wait(ctx context.Context, d time.Duration, wake <-chan struct{}) bool {
	if a.waitFn != nil {
		return a.waitFn(ctx, d, wake)
	}
	return a.waitOrWake(ctx, d, wake)
}

// waitOrWake sleeps for d, but returns early when a retry request signals this
// loop to run immediately.
func (a *Agent) waitOrWake(ctx context.Context, d time.Duration, wake <-chan struct{}) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-wake:
		return true
	case <-timer.C:
		return true
	}
}

func (a *Agent) reportOnce(ctx context.Context) error {
	now := a.now().UTC()
	stats, collectErr := a.collectStats()
	report := a.buildReport(now, stats, collectErr)
	if err := report.Validate(); err != nil {
		err = fmt.Errorf("report: validate: %w", err)
		a.outage.fail(now, err)
		return err
	}
	if len(report.Metrics) > 0 {
		if sample := sampleMetrics(report.Metrics); len(sample) > 0 {
			a.addPendingSample(info.Sample{CollectedAt: report.CollectedAt, Metrics: sample})
		}
	}
	report.Samples = a.samplesBefore(report.CollectedAt)
	body, err := json.Marshal(report)
	if err != nil {
		err = fmt.Errorf("report: encode: %w", err)
		a.outage.fail(now, err)
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.reportURL, bytes.NewReader(body))
	if err != nil {
		err = fmt.Errorf("report: request: %w", err)
		a.outage.fail(now, err)
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.reportKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "diy-host/"+a.version)

	resp, err := a.client.Do(req)
	if err != nil {
		err = fmt.Errorf("report: %w", err)
		a.outage.fail(now, err)
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))

	if resp.StatusCode != http.StatusAccepted {
		err := &statusError{
			Op: "report", Code: resp.StatusCode,
			RetryAfter:      parseRetryAfter(resp.Header.Get("Retry-After"), a.now()),
			IntegrationCode: integrationErrorCode(respBody),
		}
		a.outage.fail(now, err)
		return err
	}
	a.outage.succeed()
	a.dropPendingThrough(report.CollectedAt)
	return nil
}

// sampleLoop takes readings on a fixed cadence, independent of the report POST.
// A blocked or timed-out POST therefore cannot leave a hole in the backfill.
func (a *Agent) sampleLoop(ctx context.Context) {
	interval := a.interval
	if interval <= 0 || interval > 5*time.Second {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := a.now().UTC()
			stats, err := a.collectStats()
			report := a.buildReport(now, stats, err)
			if metrics := sampleMetrics(report.Metrics); len(metrics) > 0 {
				a.addPendingSample(info.Sample{CollectedAt: report.CollectedAt, Metrics: metrics})
			}
		}
	}
}

func (a *Agent) collectStats() (Stats, error) {
	a.collectMu.Lock()
	defer a.collectMu.Unlock()
	return a.collector.Collect()
}

func (a *Agent) addPendingSample(sample info.Sample) {
	a.sampleMu.Lock()
	defer a.sampleMu.Unlock()
	a.pendingSamples = append(a.pendingSamples, sample)
	if len(a.pendingSamples) > maxPendingSamples {
		a.pendingSamples = a.pendingSamples[len(a.pendingSamples)-maxPendingSamples:]
	}
}

func (a *Agent) samplesBefore(at time.Time) []info.Sample {
	a.sampleMu.Lock()
	defer a.sampleMu.Unlock()
	out := make([]info.Sample, 0, len(a.pendingSamples))
	for _, sample := range a.pendingSamples {
		if sample.CollectedAt.Before(at) && len(sample.Metrics) > 0 {
			out = append(out, sample)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CollectedAt.Before(out[j].CollectedAt) })
	if len(out) > maxPendingSamples {
		out = out[len(out)-maxPendingSamples:]
	}
	return out
}

func (a *Agent) dropPendingThrough(at time.Time) {
	a.sampleMu.Lock()
	defer a.sampleMu.Unlock()
	kept := a.pendingSamples[:0]
	for _, sample := range a.pendingSamples {
		if sample.CollectedAt.After(at) {
			kept = append(kept, sample)
		}
	}
	a.pendingSamples = kept
}

func (a *Agent) buildReport(now time.Time, stats Stats, collectErr error) info.DeviceInfo {
	health := "ok"
	metrics := make([]info.Metric, 0, 6)
	states := make([]info.State, 0, 10)

	if stats.CPUPercent != nil {
		metrics = append(metrics, info.Metric{
			Key: "cpu.percent", Label: "CPU", Unit: "percent", Value: *stats.CPUPercent,
		})
	}
	if stats.MemTotal > 0 {
		metrics = append(metrics,
			info.Metric{Key: "mem.used_bytes", Label: "Memory used", Unit: "bytes", Value: stats.MemUsed},
			info.Metric{Key: "mem.total_bytes", Label: "Memory total", Unit: "bytes", Value: stats.MemTotal},
		)
	}
	if stats.DiskTotal > 0 {
		metrics = append(metrics,
			info.Metric{Key: "disk.used_bytes", Label: "Disk used", Unit: "bytes", Value: stats.DiskUsed},
			info.Metric{Key: "disk.total_bytes", Label: "Disk total", Unit: "bytes", Value: stats.DiskTotal},
		)
	}
	if stats.TempCelsius != nil {
		metrics = append(metrics, info.Metric{
			Key: "temp.celsius", Label: "Temperature", Unit: "celsius", Value: *stats.TempCelsius,
		})
	}
	if stats.Load1 != nil {
		metrics = append(metrics,
			info.Metric{Key: "load.1", Label: "Load 1m", Unit: "count", Value: *stats.Load1},
			info.Metric{Key: "load.5", Label: "Load 5m", Unit: "count", Value: *stats.Load5},
			info.Metric{Key: "load.15", Label: "Load 15m", Unit: "count", Value: *stats.Load15},
		)
	}

	if stats.OS != "" {
		states = append(states, info.State{Key: "os.distribution", Label: "OS", Value: stats.OS, Severity: "ok"})
	}
	if stats.Kernel != "" {
		states = append(states, info.State{Key: "kernel", Label: "Kernel", Value: stats.Kernel, Severity: "ok"})
	}
	if stats.Arch != "" {
		states = append(states, info.State{Key: "arch", Label: "Architecture", Value: stats.Arch, Severity: "ok"})
	}
	if stats.VirtKnown {
		role := "baremetal"
		switch {
		case stats.Guest != "" && stats.Hypervisor != "":
			role = "nested"
		case stats.Hypervisor != "":
			role = "hypervisor"
		case stats.Guest != "":
			role = "vm"
		}
		states = append(states, info.State{Key: "host.role", Label: "Host role", Value: role, Severity: "ok"})
		if stats.Guest != "" {
			states = append(states, info.State{Key: "host.guest", Label: "Guest virtualization", Value: stats.Guest, Severity: "ok"})
		}
		if stats.Hypervisor != "" {
			states = append(states, info.State{Key: "host.hypervisor", Label: "Hypervisor", Value: stats.Hypervisor, Severity: "ok"})
		}
	}
	states = append(states,
		info.State{Key: "agent.version", Label: "Agent version", Value: a.version, Severity: "ok"},
		info.State{Key: "hostname", Label: "Hostname", Value: a.hostname, Severity: "ok"},
	)
	if collectErr != nil {
		health = "error"
		states = append(states, info.State{
			Key: "collection", Label: "Collection", Value: collectErr.Error(), Severity: "error",
		})
	}

	return info.DeviceInfo{
		Schema:      info.SchemaV1,
		CollectedAt: now,
		Kind:        "diy-host",
		HostUUID:    a.hostUUID,
		Instance: info.Instance{
			ID:            a.hostname,
			Name:          a.hostname,
			Model:         "Host agent",
			Version:       a.version,
			Address:       a.address,
			UptimeSeconds: stats.Uptime,
			Health:        health,
		},
		Metrics:      metrics,
		States:       states,
		Entities:     []info.Entity{},
		Capabilities: hostCapabilities(a.controlKey),
		Outage:       a.outage.pending(now),
	}
}

func hostCapabilities(controlKey string) []string {
	caps := []string{"orchestrator.retry"}
	if strings.TrimSpace(controlKey) != "" {
		caps = append(caps, "host.update")
		if runtime.GOOS == "linux" {
			caps = append(caps, "host.deploy", "host.undeploy")
		}
	}
	return caps
}

func (a *Agent) pollOnce(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.commandsURL+"?wait=25s", nil)
	if err != nil {
		return fmt.Errorf("commands: request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+a.controlKey)
	req.Header.Set("User-Agent", "diy-host/"+a.version)

	resp, err := a.client.Do(req)
	if err != nil {
		return fmt.Errorf("commands: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNoContent:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil
	case http.StatusOK:
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return &statusError{
			Op: "commands", Code: resp.StatusCode,
			RetryAfter:      parseRetryAfter(resp.Header.Get("Retry-After"), a.now()),
			IntegrationCode: integrationErrorCode(body),
		}
	}

	var payload struct {
		Command command `json:"command"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&payload); err != nil {
		return fmt.Errorf("commands: decode: %w", err)
	}
	if payload.Command.ID == "" {
		return errors.New("commands: response has no command id")
	}

	if a.historyErr != "" {
		return a.postAndMaybeRestart(ctx, payload.Command.ID, commandResult{
			Status: "failed",
			Error:  "state_unreadable: " + a.historyErr,
		})
	}
	if result, ok := a.done[payload.Command.ID]; ok {
		return a.postAndMaybeRestart(ctx, payload.Command.ID, result)
	}
	if status, ok := a.history[payload.Command.ID]; ok {
		result := commandResult{Status: "failed", Result: map[string]any{"duplicate": true}}
		switch status {
		case "succeeded":
			result = commandResult{Status: "succeeded", Result: map[string]any{"duplicate": true}}
		case "failed":
			result.Error = "duplicate_failed"
		default:
			result.Error = "result_unknown: command was started before the agent restarted"
		}
		a.remember(payload.Command.ID, result)
		return a.postAndMaybeRestart(ctx, payload.Command.ID, result)
	}
	if err := a.saveCommandStatus(payload.Command.ID, "running"); err != nil {
		return a.postAndMaybeRestart(ctx, payload.Command.ID, commandResult{
			Status: "failed",
			Error:  "state_not_writable: " + err.Error(),
		})
	}
	result := a.execute(ctx, payload.Command)
	a.remember(payload.Command.ID, result)
	_ = a.saveCommandStatus(payload.Command.ID, result.Status)
	return a.postAndMaybeRestart(ctx, payload.Command.ID, result)
}

func (a *Agent) postAndMaybeRestart(ctx context.Context, id string, result commandResult) error {
	if err := a.postResult(ctx, id, result); err != nil {
		return err
	}
	if a.updatedPath == "" {
		return nil
	}
	path := a.updatedPath
	a.updatedPath = ""
	a.logf("diy-host: update installed; exec %s", path)
	args := append([]string{path}, os.Args[1:]...)
	env := agentEnv()
	if a.configFile == "" {
		env = os.Environ()
	}
	if err := syscall.Exec(path, args, env); err != nil {
		return fmt.Errorf("exec updated binary: %w", err)
	}
	return nil
}

// execute handles only the fixed actions this agent implements.
func (a *Agent) execute(ctx context.Context, cmd command) commandResult {
	switch cmd.Action {
	case "host.update":
		return a.update()
	case "host.deploy":
		return a.deploy(ctx, cmd.Params)
	case "host.undeploy":
		return a.undeploy(ctx, cmd.Params)
	case "orchestrator.retry":
		a.signalRetry()
		return commandResult{Status: "succeeded", Result: map[string]any{"retry": true}}
	default:
		return commandResult{
			Status: "failed",
			Result: map[string]any{"action": cmd.Action},
			Error:  fmt.Sprintf("unsupported action %q", cmd.Action),
		}
	}
}

func (a *Agent) update() commandResult {
	if err := a.codeTransportAllowed(); err != nil {
		return commandResult{Status: "failed", Error: err.Error()}
	}
	arch := runtime.GOARCH
	if arch == "arm" {
		arch = "armv7"
	}
	asset := "diy-host-" + runtime.GOOS + "-" + arch
	base := a.endpoint + "/install/diy-host/" + asset
	body, err := a.download(base, 32<<20)
	if err != nil {
		return commandResult{Status: "failed", Error: "download binary: " + err.Error()}
	}
	sumBody, err := a.download(base+".sha256", 1<<20)
	if err != nil {
		return commandResult{Status: "failed", Error: "download checksum: " + err.Error()}
	}
	fields := strings.Fields(string(sumBody))
	if len(fields) == 0 {
		return commandResult{Status: "failed", Error: "checksum file is empty"}
	}
	got := sha256.Sum256(body)
	if !strings.EqualFold(fields[0], hex.EncodeToString(got[:])) {
		return commandResult{Status: "failed", Error: "checksum does not match"}
	}

	exe, err := os.Executable()
	if err != nil {
		return commandResult{Status: "failed", Error: "locate executable: " + err.Error()}
	}
	dir := filepath.Dir(exe)
	tmp, err := os.CreateTemp(dir, ".diy-host-update-*")
	if err != nil {
		return commandResult{Status: "failed", Error: "create update file: " + err.Error()}
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o755); err != nil {
		tmp.Close()
		return commandResult{Status: "failed", Error: "chmod update file: " + err.Error()}
	}
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return commandResult{Status: "failed", Error: "write update file: " + err.Error()}
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return commandResult{Status: "failed", Error: "sync update file: " + err.Error()}
	}
	if err := tmp.Close(); err != nil {
		return commandResult{Status: "failed", Error: "close update file: " + err.Error()}
	}
	if err := os.Rename(name, exe); err != nil {
		return commandResult{Status: "failed", Error: "install update: " + err.Error()}
	}
	a.updatedPath = exe
	return commandResult{Status: "succeeded", Result: map[string]any{"updated": true, "asset": asset}}
}

// deploy installs one integration on this host. The installer is downloaded
// from the orchestrator, and the one-time enrollment token is passed in the
// environment rather than argv so it does not appear in process listings.
func (a *Agent) deploy(ctx context.Context, raw map[string]any) commandResult {
	projectID := paramText(raw, "project_id")
	projectName := paramText(raw, "project_name")
	kind := paramText(raw, "kind")
	token := paramText(raw, "token")
	console := paramText(raw, "console")
	instance := paramText(raw, "instance_name")
	parent := paramText(raw, "parent_iface")
	accel := paramText(raw, "accel")
	force := paramBool(raw, "force")

	if !projectIDPattern.MatchString(projectID) {
		return commandResult{Status: "failed", Error: "project_id is missing or invalid"}
	}
	if !instanceNamePattern.MatchString(instance) && instance != "" {
		return commandResult{Status: "failed", Error: "instance_name is invalid"}
	}
	if err := a.codeTransportAllowed(); err != nil {
		return commandResult{Status: "failed", Error: err.Error()}
	}
	if token == "" {
		return commandResult{Status: "failed", Error: "enrollment token is required"}
	}
	var install hostDeployInstall
	if err := paramInto(raw, "install", &install); err != nil {
		return commandResult{Status: "failed", Error: err.Error()}
	}
	if err := install.validate(); err != nil {
		return commandResult{Status: "failed", Error: err.Error()}
	}
	if install.Console == "ignored" {
		console = ""
	}
	if install.Console == "required" && console == "" {
		return commandResult{Status: "failed", Error: "console is required"}
	}
	if instance == "" {
		instance = "main"
	}
	if accel == "" {
		accel = "auto"
	}
	if !force && a.deploymentExists(projectID) {
		return commandResult{
			Status: "succeeded",
			Result: map[string]any{
				"already":      true,
				"project_id":   projectID,
				"project_name": projectName,
				"kind":         kind,
				"instance":     instance,
			},
		}
	}

	if install.Host.SingleInstance {
		if other := a.otherDeployment(kind, projectID); other != "" {
			return commandResult{Status: "failed", Error: "this host already runs the " + kind + " hub for deployment " + other}
		}
	}

	body, err := a.download(a.endpoint+install.Host.Installer, 1<<20)
	if err != nil {
		return commandResult{Status: "failed", Error: "download installer: " + err.Error()}
	}
	dir, err := os.MkdirTemp("", "diy-host-deploy-*")
	if err != nil {
		return commandResult{Status: "failed", Error: "create installer directory: " + err.Error()}
	}
	defer os.RemoveAll(dir)
	script := filepath.Join(dir, "install.sh")
	if err := os.WriteFile(script, body, 0o700); err != nil {
		return commandResult{Status: "failed", Error: "write installer: " + err.Error()}
	}

	args := []string{script, "--orchestrator", a.endpoint, "--name", instance}
	if a.plaintext {
		args = append(args, "--allow-plaintext")
	}
	if install.Console != "ignored" && console != "" {
		args = append(args, "--console", console)
	}
	if install.Accel && accel != "" {
		args = append(args, "--accel", accel)
	}
	if install.Parent && parent != "" {
		args = append(args, "--parent-iface", parent)
	}
	if a.caFile != "" {
		args = append(args, "--ca", a.caFile)
	}
	run := exec.CommandContext(ctx, "/bin/sh", args...)
	run.Env = deployEnv(token)
	var output tailBuffer
	run.Stdout = &output
	run.Stderr = &output
	if err := run.Run(); err != nil {
		detail := strings.TrimSpace(output.String())
		if detail != "" {
			detail = ": " + tailText(detail, 500)
		}
		return commandResult{Status: "failed", Error: "installer failed" + detail}
	}

	unit := install.Host.Unit(instance)
	sourceDir := install.Host.SourceDir
	iface := install.Host.Interface
	marker := deploymentMarker{
		ProjectID:   projectID,
		ProjectName: projectName,
		Kind:        kind,
		Instance:    instance,
		Unit:        unit,
		Dir:         sourceDir,
		Iface:       iface,
		DeployedAt:  a.now().UTC(),
	}
	if err := a.saveDeployment(marker); err != nil {
		return commandResult{Status: "failed", Error: "record deployment: " + err.Error()}
	}
	result := map[string]any{
		"deployed":     true,
		"project_id":   projectID,
		"project_name": projectName,
		"kind":         kind,
		"instance":     instance,
		"unit":         unit,
	}
	for key, value := range install.Host.Result {
		result[key] = value
	}
	return commandResult{Status: "succeeded", Result: result}
}

func (a *Agent) undeploy(ctx context.Context, raw map[string]any) commandResult {
	projectID := paramText(raw, "project_id")
	if !projectIDPattern.MatchString(projectID) {
		return commandResult{Status: "failed", Error: "project_id is missing or invalid"}
	}
	markerPath := a.deploymentPath(projectID)
	if markerPath == "" {
		return commandResult{Status: "failed", Error: "the host has no state directory"}
	}
	data, err := os.ReadFile(markerPath)
	if errors.Is(err, os.ErrNotExist) {
		return commandResult{Status: "failed", Error: "no deployment marker for this project"}
	}
	if err != nil {
		return commandResult{Status: "failed", Error: "read deployment marker: " + err.Error()}
	}
	var marker deploymentMarker
	if err := json.Unmarshal(data, &marker); err != nil {
		return commandResult{Status: "failed", Error: "parse deployment marker: " + err.Error()}
	}
	switch marker.Kind {
	case "diy-port":
		return a.undeployPort(ctx, markerPath, projectID, marker)
	case "diy-key":
		return a.undeployKey(ctx, markerPath, projectID, marker)
	case "diy-sdwan":
		return a.undeploySDWAN(ctx, markerPath, projectID, marker)
	default:
		return commandResult{Status: "failed", Error: fmt.Sprintf("unsupported integration %q", marker.Kind)}
	}
}

func (a *Agent) undeployPort(ctx context.Context, markerPath, projectID string, marker deploymentMarker) commandResult {
	unit := marker.Unit
	if unit == "" && marker.Instance != "" {
		unit = "aiport-instance-" + marker.Instance + ".service"
	}
	if !unitNamePattern.MatchString(unit) {
		return commandResult{Status: "failed", Error: "deployment marker has an invalid unit name"}
	}
	instance := strings.TrimSuffix(strings.TrimPrefix(unit, "aiport-instance-"), ".service")
	if !instanceNamePattern.MatchString(instance) {
		return commandResult{Status: "failed", Error: "deployment marker has an invalid instance name"}
	}

	unitPath := filepath.Join(a.systemRoot, "etc/systemd/system", unit)
	dropinDir := unitPath + ".d"
	envPath := filepath.Join(a.systemRoot, "etc/diy-port", "orchestrator-"+instance+".env")
	if _, err := os.Stat(unitPath); err == nil {
		if err := a.runSystemctl(ctx, "disable", "--now", unit); err != nil {
			return commandResult{Status: "failed", Error: "stop unit: " + err.Error()}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return commandResult{Status: "failed", Error: "inspect unit: " + err.Error()}
	}
	for _, path := range []string{unitPath, envPath} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return commandResult{Status: "failed", Error: "remove " + path + ": " + err.Error()}
		}
	}
	if err := os.RemoveAll(dropinDir); err != nil {
		return commandResult{Status: "failed", Error: "remove unit drop-in: " + err.Error()}
	}
	if err := a.runSystemctl(ctx, "daemon-reload"); err != nil {
		return commandResult{Status: "failed", Error: "reload systemd: " + err.Error()}
	}
	dir := marker.Dir
	if dir == "" {
		dir = "/opt/diy-port"
	}
	if err := removePortRegistryEntry(dir, instance); err != nil {
		return commandResult{Status: "failed", Error: "remove instance registry entry: " + err.Error()}
	}
	if err := os.Remove(markerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return commandResult{Status: "failed", Error: "remove deployment marker: " + err.Error()}
	}
	return undeployResult(projectID, marker.Kind, instance, unit)
}

// removePortRegistryEntry deletes one instance from the project's registry so
// a later deploy with the same name can create it again. The state directory
// is deliberately left alone.
func removePortRegistryEntry(dir, instance string) error {
	path := filepath.Join(dir, "diyport", "instances", "registry.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var registry map[string]json.RawMessage
	if err := json.Unmarshal(data, &registry); err != nil {
		return err
	}
	if _, ok := registry[instance]; !ok {
		return nil
	}
	delete(registry, instance)
	updated, err := json.MarshalIndent(registry, "", "  ")
	if err != nil {
		return err
	}
	updated = append(updated, '\n')
	dirPath := filepath.Dir(path)
	if err := os.MkdirAll(dirPath, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dirPath, ".registry-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(updated); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func (a *Agent) undeployKey(ctx context.Context, markerPath, projectID string, marker deploymentMarker) commandResult {
	instance := marker.Instance
	if !instanceNamePattern.MatchString(instance) {
		return commandResult{Status: "failed", Error: "deployment marker has an invalid instance name"}
	}
	dir := marker.Dir
	if dir == "" {
		dir = "/opt/diy-key"
	}
	unit := marker.Unit
	if unit == "" {
		unit = "diy-key-instance-" + instance + ".service"
	}
	python := filepath.Join(dir, "venv", "bin", "python")
	if _, err := os.Stat(python); err != nil {
		return commandResult{Status: "failed", Error: "diy-key venv is missing: " + err.Error()}
	}
	run := exec.CommandContext(ctx, python, "core/instance_manager.py", "destroy", instance, "--keep-state")
	run.Dir = filepath.Join(dir, "diykey")
	var output tailBuffer
	run.Stdout = &output
	run.Stderr = &output
	if err := run.Run(); err != nil {
		detail := strings.TrimSpace(output.String())
		if detail != "" {
			detail = ": " + tailText(detail, 500)
		}
		return commandResult{Status: "failed", Error: "instance manager failed" + detail}
	}
	envPath := filepath.Join(dir, "diykey", "instances", instance, "diykey.env")
	if err := stripOrchestratorEnv(envPath); err != nil {
		return commandResult{Status: "failed", Error: "remove orchestrator env: " + err.Error()}
	}
	if err := os.Remove(markerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return commandResult{Status: "failed", Error: "remove deployment marker: " + err.Error()}
	}
	return undeployResult(projectID, marker.Kind, instance, unit)
}

func (a *Agent) undeploySDWAN(ctx context.Context, markerPath, projectID string, marker deploymentMarker) commandResult {
	unit := marker.Unit
	if unit == "" {
		unit = "sdwand.service"
	}
	if unit != "sdwand.service" {
		return commandResult{Status: "failed", Error: "deployment marker has an invalid unit name"}
	}
	unitPath := filepath.Join(a.systemRoot, "etc/systemd/system", unit)
	if _, err := os.Stat(unitPath); err == nil {
		if err := a.runSystemctl(ctx, "disable", "--now", unit); err != nil {
			return commandResult{Status: "failed", Error: "stop unit: " + err.Error()}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return commandResult{Status: "failed", Error: "inspect unit: " + err.Error()}
	}
	if err := os.Remove(unitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return commandResult{Status: "failed", Error: "remove unit: " + err.Error()}
	}
	iface := marker.Iface
	if iface == "" {
		iface = "wg0"
	}
	confPath := filepath.Join(a.systemRoot, "etc/wireguard", iface+".conf")
	if _, err := os.Stat(confPath); err == nil {
		if err := a.runWGQuick(ctx, "down", iface); err != nil {
			return commandResult{Status: "failed", Error: "stop WireGuard interface: " + err.Error()}
		}
		if err := os.Remove(confPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return commandResult{Status: "failed", Error: "remove WireGuard config: " + err.Error()}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return commandResult{Status: "failed", Error: "inspect WireGuard config: " + err.Error()}
	}
	for _, name := range []string{"env", "reporter.json", "control.json", "web-password"} {
		if err := os.Remove(filepath.Join(a.systemRoot, "etc/sdwand", name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return commandResult{Status: "failed", Error: "remove " + name + ": " + err.Error()}
		}
	}
	if err := os.Remove(filepath.Join(a.systemRoot, "etc/sysctl.d/99-sdwand-forwarding.conf")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return commandResult{Status: "failed", Error: "remove forwarding drop-in: " + err.Error()}
	}
	if err := a.runSystemctl(ctx, "daemon-reload"); err != nil {
		return commandResult{Status: "failed", Error: "reload systemd: " + err.Error()}
	}
	if err := os.Remove(markerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return commandResult{Status: "failed", Error: "remove deployment marker: " + err.Error()}
	}
	result := undeployResult(projectID, marker.Kind, marker.Instance, unit)
	result.Result["state_retained"] = "/etc/sdwand and /var/lib/sdwand"
	return result
}

func undeployResult(projectID, kind, instance, unit string) commandResult {
	return commandResult{
		Status: "succeeded",
		Result: map[string]any{
			"undeployed": true,
			"project_id": projectID,
			"kind":       kind,
			"instance":   instance,
			"unit":       unit,
		},
	}
}

func paramText(raw map[string]any, key string) string {
	if raw == nil {
		return ""
	}
	if v, ok := raw[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func paramBool(raw map[string]any, key string) bool {
	if raw == nil {
		return false
	}
	switch v := raw[key].(type) {
	case bool:
		return v
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "on", "yes":
			return true
		}
	}
	return false
}

// paramInto decodes one nested command parameter into a typed struct.
func paramInto(raw map[string]any, key string, target any) error {
	if raw == nil {
		return fmt.Errorf("%s is required", key)
	}
	value, ok := raw[key]
	if !ok || value == nil {
		return fmt.Errorf("%s is required", key)
	}
	body, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	if err := json.Unmarshal(body, target); err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	return nil
}

// sampleMetrics keeps only numeric readings for the historical buffer.
func sampleMetrics(metrics []info.Metric) map[string]float64 {
	out := make(map[string]float64, len(metrics))
	for _, metric := range metrics {
		if value, ok := info.Number(metric.Value); ok {
			out[metric.Key] = value
		}
	}
	return out
}

func deployEnv(token string) []string {
	allow := map[string]bool{
		"PATH": true, "HOME": true, "TMPDIR": true, "TMP": true, "TEMP": true,
		"LANG": true, "LC_ALL": true, "LC_CTYPE": true, "TZ": true,
		"SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
		"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true,
		"http_proxy": true, "https_proxy": true, "no_proxy": true,
		// Test harness destinations. They hold no credentials.
		"DEPLOY_OUT": true, "DEPLOY_TOKEN_OUT": true,
	}
	env := make([]string, 0, len(allow)+1)
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		if allow[key] {
			env = append(env, item)
		}
	}
	return append(env, "DIY_ORCHESTRATOR_TOKEN="+token)
}

// agentEnv removes report and control secrets before the agent execs a new
// binary. The replacement reads its configuration from the env file.
func agentEnv() []string {
	secret := map[string]bool{
		"DIY_ORCHESTRATOR_KEY":         true,
		"DIY_ORCHESTRATOR_CONTROL_KEY": true,
		"DIY_HOST_REPORT_KEY":          true,
		"DIY_HOST_CONTROL_KEY":         true,
	}
	env := make([]string, 0, len(os.Environ()))
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		if secret[key] {
			continue
		}
		env = append(env, item)
	}
	return env
}

type deploymentMarker struct {
	ProjectID   string    `json:"project_id"`
	ProjectName string    `json:"project_name"`
	Kind        string    `json:"kind"`
	Instance    string    `json:"instance"`
	Unit        string    `json:"unit,omitempty"`
	Dir         string    `json:"dir,omitempty"`
	Iface       string    `json:"iface,omitempty"`
	DeployedAt  time.Time `json:"deployed_at"`
}

func (a *Agent) deploymentPath(projectID string) string {
	if a.stateDir == "" {
		return ""
	}
	return filepath.Join(a.stateDir, "deployments", projectID+".json")
}

func (a *Agent) deploymentExists(projectID string) bool {
	path := a.deploymentPath(projectID)
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

func (a *Agent) saveDeployment(m deploymentMarker) error {
	path := a.deploymentPath(m.ProjectID)
	if path == "" {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".deploy-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

type tailBuffer struct {
	buf bytes.Buffer
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	n, err := b.buf.Write(p)
	if b.buf.Len() > 8192 {
		data := b.buf.Bytes()
		keep := append([]byte(nil), data[len(data)-8192:]...)
		b.buf.Reset()
		b.buf.Write(keep)
	}
	return n, err
}

func (b *tailBuffer) String() string { return b.buf.String() }

func tailText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return "..." + s[len(s)-max:]
}

func (a *Agent) download(target string, limit int64) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "diy-host/"+a.version)
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		// A truncated shell script would still run, so refuse it outright.
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return data, nil
}

// codeTransportAllowed refuses to fetch an executable or installer over
// plaintext HTTP unless the operator opted in for a lab network.
func (a *Agent) codeTransportAllowed() error {
	if a.plaintext && !a.allowPlain {
		return errors.New("refusing to download code over plaintext HTTP; use an https orchestrator " +
			"or set DIY_HOST_ALLOW_PLAINTEXT=1 on a trusted lab network")
	}
	return nil
}

// otherDeployment returns the project ID of another recorded deployment of
// kind on this host, or "".
func (a *Agent) otherDeployment(kind, projectID string) string {
	if a.stateDir == "" {
		return ""
	}
	entries, err := os.ReadDir(filepath.Join(a.stateDir, "deployments"))
	if err != nil {
		return ""
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(a.stateDir, "deployments", name))
		if err != nil {
			continue
		}
		var m deploymentMarker
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if m.Kind == kind && m.ProjectID != projectID {
			return m.ProjectID
		}
	}
	return ""
}

// stripOrchestratorEnv removes the lines the installer wrote and keeps the
// instance's own settings. The file is deleted only when nothing else is left.
func stripOrchestratorEnv(path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var kept []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "DIY_ORCHESTRATOR_") || strings.HasPrefix(line, "DIYKEY_CONSOLE_HOST=") {
			continue
		}
		if strings.TrimSpace(line) != "" {
			kept = append(kept, line)
		}
	}
	if len(kept) == 0 {
		return os.Remove(path)
	}
	return os.WriteFile(path, []byte(strings.Join(kept, "\n")+"\n"), 0o600)
}

func (a *Agent) postResult(ctx context.Context, id string, result commandResult) error {
	body, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("result: encode: %w", err)
	}
	target := a.commandsURL + "/" + url.PathEscape(id) + "/result"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("result: request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+a.controlKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "diy-host/"+a.version)

	resp, err := a.client.Do(req)
	if err != nil {
		return fmt.Errorf("result: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode != http.StatusOK {
		return &statusError{Op: "result", Code: resp.StatusCode, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), a.now())}
	}
	return nil
}

func (a *Agent) remember(id string, result commandResult) {
	a.done[id] = result
	a.order = append(a.order, id)
	if len(a.order) > maxRememberedCommands {
		oldest := a.order[0]
		a.order = a.order[1:]
		delete(a.done, oldest)
	}
}

func (a *Agent) logf(format string, args ...any) {
	if a.logger != nil {
		a.logger.Printf(format, args...)
	}
}

type statusError struct {
	Op              string
	Code            int
	RetryAfter      time.Duration
	IntegrationCode string
}

func (e *statusError) Error() string {
	if e.IntegrationCode != "" {
		return fmt.Sprintf("%s: HTTP %d (%s)", e.Op, e.Code, e.IntegrationCode)
	}
	return fmt.Sprintf("%s: HTTP %d", e.Op, e.Code)
}

func integrationCode(err error) string {
	var se *statusError
	if errors.As(err, &se) {
		return se.IntegrationCode
	}
	return ""
}

func integrationErrorCode(body []byte) string {
	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) == nil {
		return payload.Error.Code
	}
	return ""
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0
		}
		return min(time.Duration(seconds)*time.Second, 15*time.Minute)
	}
	if when, err := http.ParseTime(value); err == nil {
		if d := when.Sub(now); d > 0 {
			return min(d, 15*time.Minute)
		}
	}
	return 0
}
