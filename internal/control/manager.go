package control

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Status is the command lifecycle state.
type Status string

const longLease = 30 * time.Minute

// maxFinishedPerProject bounds the in-memory history of completed commands.
const maxFinishedPerProject = 100

const (
	StatusPending   Status = "pending"
	StatusDelivered Status = "delivered"
	StatusSucceeded Status = "succeeded"
	StatusFailed    Status = "failed"
	StatusExpired   Status = "expired"
	StatusCancelled Status = "cancelled"
)

// Command is one queued control action. Parameters are held in memory only.
type Command struct {
	ID              string         `json:"id"`
	ProjectID       string         `json:"project_id"`
	Action          string         `json:"action"`
	Params          map[string]any `json:"params,omitempty"`
	Status          Status         `json:"status"`
	CreatedAt       time.Time      `json:"created_at"`
	DeliveredAt     *time.Time     `json:"delivered_at,omitempty"`
	CompletedAt     *time.Time     `json:"completed_at,omitempty"`
	LeaseUntil      *time.Time     `json:"lease_until,omitempty"`
	Attempts        int            `json:"attempts"`
	Result          map[string]any `json:"result,omitempty"`
	Error           string         `json:"error,omitempty"`
	RequestedBy     string         `json:"requested_by,omitempty"`
	HasSecretResult bool           `json:"has_secret_result,omitempty"`
	ResultRevealed  bool           `json:"result_revealed,omitempty"`

	secretFields  []string
	secretResults []string
	timeout       time.Duration
}

var (
	ErrInvalidAction   = errors.New("control: unknown action")
	ErrInvalidParams   = errors.New("control: invalid parameters")
	ErrConfirmation    = errors.New("control: destructive action requires confirmation")
	ErrQueueFull       = errors.New("control: command queue is full")
	ErrTooManyWaiters  = errors.New("control: too many command waiters")
	ErrNotFound        = errors.New("control: command not found")
	ErrNotDelivered    = errors.New("control: command is not delivered")
	ErrInFlight        = errors.New("control: command is already in flight")
	ErrInvalidStatus   = errors.New("control: result status must be succeeded or failed")
	ErrNoSecretResult  = errors.New("control: command result has no secret")
	ErrAlreadyRevealed = errors.New("control: secret result was already revealed")
)

// Catalog resolves a kind's action list. The integrations registry implements
// it; the core catalogs stay available as the fallback.
type Catalog interface {
	Actions(kind string) []Action
	FindAction(kind, name string) (Action, bool)
}

// Manager owns the in-memory command queue. Nothing is persisted, so pending
// commands and history are lost on restart. Secrets never reach disk.
type Manager struct {
	mu            sync.Mutex
	commands      map[string]*Command
	byProject     map[string][]string
	maxPerProject int
	maxWaiters    int
	waiters       map[string]int
	lease         time.Duration
	maxAttempts   int
	pendingTTL    time.Duration
	now           func() time.Time
	audit         func(string, map[string]any)
	catalog       Catalog
	notify        chan struct{}
}

// New builds a manager. audit may be nil.
func New(audit func(string, map[string]any)) *Manager {
	return &Manager{
		commands:      make(map[string]*Command),
		byProject:     make(map[string][]string),
		maxPerProject: 50,
		maxWaiters:    4,
		waiters:       make(map[string]int),
		lease:         60 * time.Second,
		maxAttempts:   3,
		pendingTTL:    10 * time.Minute,
		now:           time.Now,
		audit:         audit,
		notify:        make(chan struct{}),
	}
}

// broadcastLocked wakes every long-poll waiter. The channel is replaced under
// the manager lock, so a waiter that missed the close sees the new channel.
func (m *Manager) broadcastLocked() {
	close(m.notify)
	m.notify = make(chan struct{})
}

// SetCatalog points the manager at the integration registry.
func (m *Manager) SetCatalog(catalog Catalog) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.catalog = catalog
}

func (m *Manager) find(kind, action string) (Action, bool) {
	m.mu.Lock()
	catalog := m.catalog
	m.mu.Unlock()
	if catalog == nil {
		return Action{}, false
	}
	return catalog.FindAction(kind, action)
}

// Submit validates and queues a command from operator input. Parameters are
// checked against the action's form fields.
func (m *Manager) Submit(projectID, kind, action string, raw map[string]any, confirm bool, requestedBy string) (Command, error) {
	return m.submit(projectID, kind, action, raw, confirm, requestedBy, true)
}

// SubmitInternal queues a command whose parameters are assembled by the server.
// It still checks the action and confirmation, but skips form normalization
// because the payload carries descriptors that are not operator fields.
func (m *Manager) SubmitInternal(projectID, kind, action string, raw map[string]any, confirm bool, requestedBy string) (Command, error) {
	return m.submit(projectID, kind, action, raw, confirm, requestedBy, false)
}

func (m *Manager) submit(projectID, kind, action string, raw map[string]any, confirm bool, requestedBy string, normalize bool) (Command, error) {
	a, ok := m.find(kind, action)
	if !ok {
		return Command{}, fmt.Errorf("%w: %q", ErrInvalidAction, action)
	}
	if (a.Destructive || a.Interruptive) && !confirm {
		return Command{}, ErrConfirmation
	}
	var params map[string]any
	if normalize {
		var err error
		params, err = Normalize(a, raw)
		if err != nil {
			return Command{}, err
		}
	} else {
		params = make(map[string]any, len(raw))
		for key, value := range raw {
			params[key] = value
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.sweepLocked(now)

	active := 0
	for _, id := range m.byProject[projectID] {
		switch m.commands[id].Status {
		case StatusPending, StatusDelivered:
			active++
		}
	}
	if active >= m.maxPerProject {
		return Command{}, ErrQueueFull
	}

	id, err := newCommandID()
	if err != nil {
		return Command{}, err
	}
	cmd := &Command{
		ID:            id,
		ProjectID:     projectID,
		Action:        action,
		Params:        params,
		Status:        StatusPending,
		CreatedAt:     now,
		RequestedBy:   requestedBy,
		secretFields:  SecretFields(a),
		secretResults: append([]string(nil), a.SecretResults...),
	}
	if a.LongRunning {
		cmd.timeout = longLease
	}
	m.commands[id] = cmd
	m.byProject[projectID] = append(m.byProject[projectID], id)
	m.broadcastLocked()
	m.log("command_created", map[string]any{
		"project_id": projectID, "command_id": id, "action": action,
		"destructive": a.Destructive, "interruptive": a.Interruptive,
		"requested_by": requestedBy,
	})
	return adminCopy(cmd), nil
}

// Next delivers the oldest pending command for a project. It returns false
// when nothing is pending or another command is still in flight.
func (m *Manager) Next(projectID string) (Command, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nextLocked(projectID)
}

func (m *Manager) nextLocked(projectID string) (Command, bool) {
	now := m.now()
	m.sweepLocked(now)

	for _, id := range m.byProject[projectID] {
		if m.commands[id].Status == StatusDelivered {
			return Command{}, false
		}
	}
	for _, id := range m.byProject[projectID] {
		cmd := m.commands[id]
		if cmd.Status != StatusPending {
			continue
		}
		at := now
		lease := now.Add(m.lease)
		if cmd.timeout > 0 {
			lease = now.Add(cmd.timeout)
		}
		cmd.Status = StatusDelivered
		cmd.DeliveredAt = &at
		cmd.LeaseUntil = &lease
		cmd.Attempts++
		m.log("command_delivered", map[string]any{
			"project_id": projectID, "command_id": id, "action": cmd.Action,
			"attempt": cmd.Attempts,
		})
		return fullCopy(cmd), true
	}
	return Command{}, false
}

// WaitNext returns a pending command immediately, or waits up to timeout for
// one to be queued. The queue check and the notification channel are captured
// under the same lock, so a submit cannot slip between them.
func (m *Manager) WaitNext(ctx context.Context, projectID string, timeout time.Duration) (Command, bool) {
	if timeout <= 0 {
		return m.Next(projectID)
	}
	deadline := time.Now().Add(timeout)
	for {
		m.mu.Lock()
		if cmd, ok := m.nextLocked(projectID); ok {
			m.mu.Unlock()
			return cmd, true
		}
		ch := m.notify
		m.mu.Unlock()

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return Command{}, false
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ch:
			timer.Stop()
		case <-timer.C:
			return Command{}, false
		case <-ctx.Done():
			timer.Stop()
			return Command{}, false
		}
	}
}

// WaitReady waits until a command can be claimed, without marking it
// delivered. The caller re-authenticates and then calls Next, so a revoked key
// or a deleted project cannot receive a command while its request is parked.
// At most four requests may wait on one project at once.
func (m *Manager) WaitReady(ctx context.Context, projectID string, timeout time.Duration) (bool, error) {
	if timeout <= 0 {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.sweepLocked(m.now())
		return m.deliverableLocked(projectID), nil
	}
	m.mu.Lock()
	m.sweepLocked(m.now())
	if m.deliverableLocked(projectID) {
		m.mu.Unlock()
		return true, nil
	}
	if m.maxWaiters > 0 && m.waiters[projectID] >= m.maxWaiters {
		m.mu.Unlock()
		return false, ErrTooManyWaiters
	}
	m.waiters[projectID]++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.waiters[projectID]--
		if m.waiters[projectID] <= 0 {
			delete(m.waiters, projectID)
		}
		m.mu.Unlock()
	}()

	deadline := time.Now().Add(timeout)
	for {
		m.mu.Lock()
		m.sweepLocked(m.now())
		if m.deliverableLocked(projectID) {
			m.mu.Unlock()
			return true, nil
		}
		ch := m.notify
		m.mu.Unlock()

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, nil
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ch:
			timer.Stop()
		case <-timer.C:
			return false, nil
		case <-ctx.Done():
			timer.Stop()
			return false, nil
		}
	}
}

func (m *Manager) deliverableLocked(projectID string) bool {
	for _, id := range m.byProject[projectID] {
		if m.commands[id].Status == StatusDelivered {
			return false
		}
	}
	for _, id := range m.byProject[projectID] {
		if m.commands[id].Status == StatusPending {
			return true
		}
	}
	return false
}

// Result completes a delivered command. A repeat result for a completed
// command is idempotent.
func (m *Manager) Result(projectID, commandID, status string, result map[string]any, errMsg string) (Command, error) {
	if status != string(StatusSucceeded) && status != string(StatusFailed) {
		return Command{}, ErrInvalidStatus
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cmd, ok := m.commands[commandID]
	if !ok || cmd.ProjectID != projectID {
		return Command{}, ErrNotFound
	}
	switch cmd.Status {
	case StatusSucceeded, StatusFailed, StatusExpired, StatusCancelled:
		return adminCopy(cmd), nil
	case StatusDelivered:
	default:
		return Command{}, ErrNotDelivered
	}
	now := m.now()
	cmd.Status = Status(status)
	stored := cloneMap(result)
	// Every settings action may answer with a snapshot of the current values.
	if strings.HasPrefix(cmd.Action, "settings.") {
		redactSettingsSecrets(stored)
	}
	cmd.Result = stored
	cmd.ResultRevealed = false
	cmd.Error = errMsg
	cmd.CompletedAt = &now
	cmd.LeaseUntil = nil
	if status == string(StatusSucceeded) {
		cmd.Error = ""
	}
	scrubParams(cmd)
	m.log("command_result", map[string]any{
		"project_id": projectID, "command_id": commandID, "action": cmd.Action,
		"status": status,
	})
	m.broadcastLocked()
	return adminCopy(cmd), nil
}

// RevealResult returns the secret part of a result once, then replaces those
// keys in the stored result with [redacted]. The caller gets the only copy.
func (m *Manager) RevealResult(projectID, commandID string) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cmd, ok := m.commands[commandID]
	if !ok || cmd.ProjectID != projectID {
		return nil, ErrNotFound
	}
	if !hasSecretKey(cmd.Result, cmd.secretResults) {
		return nil, ErrNoSecretResult
	}
	if cmd.ResultRevealed {
		return nil, ErrAlreadyRevealed
	}
	full := cloneMap(cmd.Result)
	cmd.ResultRevealed = true
	cmd.Result = redact(cmd.Result, cmd.secretResults)
	m.log("command_result_revealed", map[string]any{
		"project_id": projectID, "command_id": commandID, "action": cmd.Action,
	})
	return full, nil
}

// Cancel cancels a pending command. A delivered command cannot be cancelled.
func (m *Manager) Cancel(projectID, commandID string) (Command, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cmd, ok := m.commands[commandID]
	if !ok || cmd.ProjectID != projectID {
		return Command{}, ErrNotFound
	}
	if cmd.Status == StatusDelivered {
		return Command{}, ErrInFlight
	}
	if cmd.Status != StatusPending {
		return adminCopy(cmd), nil
	}
	now := m.now()
	cmd.Status = StatusCancelled
	cmd.CompletedAt = &now
	scrubParams(cmd)
	m.log("command_cancelled", map[string]any{
		"project_id": projectID, "command_id": commandID, "action": cmd.Action,
	})
	return adminCopy(cmd), nil
}

// DeleteProject drops the in-memory command history for a removed project.
// Commands are never persisted, so this only releases memory.
func (m *Manager) DeleteProject(projectID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range m.byProject[projectID] {
		delete(m.commands, id)
	}
	delete(m.byProject, projectID)
}

// List returns newest first, with secret parameters redacted.
func (m *Manager) List(projectID string, limit int) []Command {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweepLocked(m.now())
	ids := m.byProject[projectID]
	if limit <= 0 || limit > len(ids) {
		limit = len(ids)
	}
	out := make([]Command, 0, limit)
	for i := len(ids) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, adminCopy(m.commands[ids[i]]))
	}
	return out
}

// Get returns one command with secrets redacted.
func (m *Manager) Get(projectID, commandID string) (Command, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cmd, ok := m.commands[commandID]
	if !ok || cmd.ProjectID != projectID {
		return Command{}, false
	}
	return adminCopy(cmd), true
}

// Sweep expires old pending and delivered commands.
func (m *Manager) Sweep() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweepLocked(m.now())
}

func (m *Manager) sweepLocked(now time.Time) {
	for _, cmd := range m.commands {
		switch cmd.Status {
		case StatusPending:
			if now.Sub(cmd.CreatedAt) > m.pendingTTL {
				cmd.Status = StatusExpired
				at := now
				cmd.CompletedAt = &at
				scrubParams(cmd)
			}
		case StatusDelivered:
			if cmd.LeaseUntil != nil && now.After(*cmd.LeaseUntil) {
				cmd.LeaseUntil = nil
				cmd.DeliveredAt = nil
				if cmd.Attempts >= m.maxAttempts {
					cmd.Status = StatusExpired
					at := now
					cmd.CompletedAt = &at
					scrubParams(cmd)
				} else {
					cmd.Status = StatusPending
				}
			}
		}
	}
	m.pruneLocked()
}

// pruneLocked drops the oldest finished commands beyond the per-project cap.
// Pending and delivered commands are never dropped.
func (m *Manager) pruneLocked() {
	for projectID, ids := range m.byProject {
		finished := 0
		for _, id := range ids {
			if isFinished(m.commands[id].Status) {
				finished++
			}
		}
		if finished <= maxFinishedPerProject {
			continue
		}
		drop := finished - maxFinishedPerProject
		kept := ids[:0]
		for _, id := range ids {
			if drop > 0 && isFinished(m.commands[id].Status) {
				delete(m.commands, id)
				drop--
				continue
			}
			kept = append(kept, id)
		}
		m.byProject[projectID] = kept
	}
}

func isFinished(s Status) bool {
	switch s {
	case StatusSucceeded, StatusFailed, StatusExpired, StatusCancelled:
		return true
	}
	return false
}

// scrubParams replaces secret parameters once a command can no longer be
// delivered, so enrollment tokens and API keys do not linger in memory.
func scrubParams(cmd *Command) {
	cmd.Params = redact(cmd.Params, cmd.secretFields)
}

// redactSettingsSecrets removes values that a settings snapshot marks as
// secret. It is applied to settings results before they enter the command
// history, so the device-settings page and every admin response stay safe.
func redactSettingsSecrets(value any) {
	switch v := value.(type) {
	case map[string]any:
		kind, _ := v["kind"].(string)
		secret, _ := v["secret"].(bool)
		if secret || kind == "secret" {
			if _, ok := v["value"]; ok {
				v["value"] = "[redacted]"
			}
		}
		for _, child := range v {
			redactSettingsSecrets(child)
		}
	case []any:
		for _, child := range v {
			redactSettingsSecrets(child)
		}
	}
}

func (m *Manager) log(event string, fields map[string]any) {
	if m.audit != nil {
		m.audit(event, fields)
	}
}

func adminCopy(cmd *Command) Command {
	out := *cmd
	out.Params = redact(cmd.Params, cmd.secretFields)
	out.Result = redact(cmd.Result, cmd.secretResults)
	out.HasSecretResult = hasSecretKey(cmd.Result, cmd.secretResults)
	out.secretFields = nil
	out.secretResults = nil
	return out
}

func fullCopy(cmd *Command) Command {
	out := *cmd
	out.Params = cloneMap(cmd.Params)
	out.Result = cloneMap(cmd.Result)
	out.secretFields = nil
	out.secretResults = nil
	return out
}

func hasSecretKey(result map[string]any, secrets []string) bool {
	for _, key := range secrets {
		if _, ok := result[key]; ok {
			return true
		}
	}
	return false
}

func redact(params map[string]any, secrets []string) map[string]any {
	if params == nil {
		return nil
	}
	out := cloneMap(params)
	for _, key := range secrets {
		if _, ok := out[key]; ok {
			out[key] = "[redacted]"
		}
	}
	return out
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func newCommandID() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("control: generate command id: %w", err)
	}
	return "cmd_" + hex.EncodeToString(b), nil
}
