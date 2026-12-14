// Package session manages headless idalib worker instances and the TCP worker hub (127.0.0.1:9399).
package session

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"jig/internal/idalib"
	"jig/internal/pack"
)

// State describes the lifecycle stage of a worker session.
type State string

const (
	StateLaunching State = "launching"
	StateReady     State = "ready"
	StateStopping  State = "stopping"
	StateClosed    State = "closed"
	StateError     State = "error"
)

// Session represents one active headless idalib analysis process.
type Session struct {
	ID           string         `json:"id"`
	TargetName   string         `json:"targetName"`
	SourcePath   string         `json:"sourcePath"`
	DatabasePath string         `json:"databasePath"`
	State        State          `json:"state"`
	PID          int            `json:"pid"`
	StartedAt    time.Time      `json:"startedAt"`
	Error        string         `json:"error,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
	PackID       string         `json:"packId,omitempty"`
	PackPath     string         `json:"packPath,omitempty"`
	ReadOnly     bool           `json:"readOnly,omitempty"`
	Protected    bool           `json:"protected,omitempty"`
	Recovery     string         `json:"recovery,omitempty"`
	BackupDir    string         `json:"backupDir,omitempty"`
	LogPath      string         `json:"logPath,omitempty"`

	cmd     *exec.Cmd
	cancel  context.CancelFunc
	conn    net.Conn
	exited  chan struct{}
	closing bool
	writeM  sync.Mutex
	mu      sync.Mutex
	pack    *pack.Pack
}

// LaunchOptions configures how a new idalib worker opens a target.
type LaunchOptions struct {
	ReadOnly   bool
	Protected  bool
	Processor  string
	FileType   string
	ImageBase  string
	EntryPoint string
	LogDir     string
}

// Elapsed returns how long the session has been active.
func (s *Session) Elapsed() string {
	d := time.Since(s.StartedAt).Round(time.Second)
	m := int(d.Minutes())
	sec := int(d.Seconds()) % 60
	return fmt.Sprintf("%02d:%02d", m, sec)
}

// IsReadOnly reports whether this session disallows mutating operations.
func (s *Session) IsReadOnly() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ReadOnly
}

// IsProtected reports whether this session was opened by the UI and requires
// force=true to be closed through MCP.
func (s *Session) IsProtected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Protected
}

type pendingCall struct {
	sessionID string
	ch        chan toolResultPayload
}

type wireMessage struct {
	Type       string         `json:"type"`
	ID         string         `json:"id,omitempty"`
	InstanceID string         `json:"instanceId,omitempty"`
	Payload    map[string]any `json:"payload,omitempty"`
}

type toolResultPayload struct {
	OK     bool   `json:"ok"`
	Result any    `json:"result"`
	Error  string `json:"error"`
}

// Manager manages worker session lifecycles and the TCP hub that workers connect to.
type Manager struct {
	mu       sync.Mutex
	sessions map[string]*Session
	order    []string
	pending  map[string]*pendingCall
	reqSeq   atomic.Uint64
	ln       net.Listener
	hubAddr  string
	hubPort  int
	LogDir   string
	OnChange func()
	OnCrash  func(s *Session, reason string)
}

// NewManager creates an empty session manager.
func NewManager() *Manager {
	return &Manager{
		sessions: make(map[string]*Session),
		pending:  make(map[string]*pendingCall),
		hubPort:  9399,
	}
}

// StartHub listens on addr (e.g. "127.0.0.1:9399") for incoming worker TCP connections.
func (m *Manager) StartHub(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.ln = ln
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
		m.hubPort = tcpAddr.Port
		host, _, err := net.SplitHostPort(addr)
		if err != nil || host == "" {
			host = "127.0.0.1"
		}
		m.hubAddr = net.JoinHostPort(host, strconv.Itoa(tcpAddr.Port))
	} else {
		m.hubAddr = addr
	}
	m.mu.Unlock()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go m.handleConn(conn)
		}
	}()
	return nil
}

// CloseHub stops the TCP listener.
func (m *Manager) CloseHub() {
	m.mu.Lock()
	ln := m.ln
	m.ln = nil
	m.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
}

func (m *Manager) handleConn(conn net.Conn) {
	defer conn.Close()
	var boundID string
	defer func() {
		if boundID != "" {
			m.mu.Lock()
			if s, ok := m.sessions[boundID]; ok {
				s.mu.Lock()
				if s.conn == conn {
					s.conn = nil
				}
				s.mu.Unlock()
			}
			m.mu.Unlock()
			m.failPendingForSession(boundID, "worker 连接已断开，当前会话已失效")
			m.notify()
		}
	}()

	for {
		msg, err := readWireMessage(conn)
		if err != nil {
			return
		}
		switch msg.Type {
		case "hello", "heartbeat":
			if msg.InstanceID != "" {
				boundID = msg.InstanceID
				m.mu.Lock()
				s, ok := m.sessions[boundID]
				if !ok {
					targetName := boundID
					if p, ok := msg.Payload["inputPath"].(string); ok && p != "" {
						targetName = filepath.Base(p)
					}
					s = &Session{
						ID:           boundID,
						TargetName:   targetName,
						SourcePath:   stringField(msg.Payload, "inputPath"),
						DatabasePath: stringField(msg.Payload, "databasePath"),
						State:        StateReady,
						StartedAt:    time.Now(),
					}
					m.sessions[boundID] = s
					m.order = append(m.order, boundID)
				}
				s.mu.Lock()
				if s.State != StateStopping && s.State != StateClosed && !s.closing {
					s.conn = conn
					s.State = StateReady
				}
				s.Metadata = msg.Payload
				if dbPath := stringField(msg.Payload, "databasePath"); dbPath != "" && s.State != StateClosed && s.State != StateStopping {
					s.DatabasePath = dbPath
				}
				s.mu.Unlock()
				m.mu.Unlock()
				m.notify()
			}
		case "tool_result":
			if msg.ID != "" {
				m.mu.Lock()
				p := m.pending[msg.ID]
				delete(m.pending, msg.ID)
				m.mu.Unlock()
				if p != nil {
					res := toolResultPayload{
						OK:     boolField(msg.Payload, "ok"),
						Result: msg.Payload["result"],
						Error:  stringField(msg.Payload, "error"),
					}
					p.ch <- res
				}
			}
		}
	}
}

// CallTool invokes a tool on a connected worker session and waits for the result.
func (m *Manager) CallTool(ctx context.Context, instanceID, toolName string, arguments map[string]any) (any, error) {
	target, err := m.readySession(instanceID)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.sessions[target.ID] != target {
		m.mu.Unlock()
		return nil, fmt.Errorf("no active idalib session found")
	}
	target.mu.Lock()
	conn := target.conn
	targetID := target.ID
	target.mu.Unlock()
	if conn == nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("session %s is not connected yet", targetID)
	}

	reqID := fmt.Sprintf("req-%d", m.reqSeq.Add(1))
	pc := &pendingCall{sessionID: targetID, ch: make(chan toolResultPayload, 1)}
	m.pending[reqID] = pc
	m.mu.Unlock()

	if arguments == nil {
		arguments = map[string]any{}
	}
	msg := map[string]any{
		"type":       "tool_call",
		"id":         reqID,
		"instanceId": targetID,
		"payload": map[string]any{
			"tool":      toolName,
			"arguments": arguments,
		},
	}

	target.writeM.Lock()
	err = writeWireMessage(conn, msg)
	target.writeM.Unlock()
	if err != nil {
		m.mu.Lock()
		delete(m.pending, reqID)
		m.mu.Unlock()
		return nil, err
	}

	select {
	case <-ctx.Done():
		m.mu.Lock()
		delete(m.pending, reqID)
		m.mu.Unlock()
		// Best-effort cooperative cancellation so the worker can unwind via IDA's set_cancelled().
		target.writeM.Lock()
		_ = writeWireMessage(conn, map[string]any{
			"type":       "cancel",
			"id":         reqID,
			"instanceId": targetID,
		})
		target.writeM.Unlock()
		return nil, ctx.Err()
	case res := <-pc.ch:
		if !res.OK {
			if res.Error != "" {
				return nil, fmt.Errorf("%s", res.Error)
			}
			return nil, fmt.Errorf("tool %s failed", toolName)
		}
		return res.Result, nil
	}
}

func (m *Manager) failPendingForSession(sessionID, errMsg string) {
	m.mu.Lock()
	var dropped []*pendingCall
	for id, pc := range m.pending {
		if pc.sessionID == sessionID {
			dropped = append(dropped, pc)
			delete(m.pending, id)
		}
	}
	m.mu.Unlock()
	for _, pc := range dropped {
		select {
		case pc.ch <- toolResultPayload{OK: false, Error: errMsg}:
		default:
		}
	}
}

// Sessions returns all active registered sessions in creation order.
func (m *Manager) Sessions() []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	res := make([]*Session, 0, len(m.order))
	for _, id := range m.order {
		if s, ok := m.sessions[id]; ok && s.State != StateClosed {
			res = append(res, s)
		}
	}
	return res
}

// FindByPath returns an active session for the given target path if one exists.
func (m *Manager) FindByPath(path string) (*Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	clean := filepath.Clean(path)
	for _, id := range m.order {
		s := m.sessions[id]
		if filepath.Clean(s.SourcePath) == clean || filepath.Clean(s.DatabasePath) == clean {
			if s.State != StateClosed && s.State != StateError {
				return s, true
			}
		}
	}
	return nil, false
}

// Get returns a live session by id.
func (m *Manager) Get(id string) (*Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[id]
	if s == nil || s.State == StateClosed {
		return nil, false
	}
	return s, true
}

// AttachPack loads pack.json onto the session. The worker is unchanged.
func (m *Manager) AttachPack(id, path string) (*pack.Pack, error) {
	s, err := m.readySession(id)
	if err != nil {
		return nil, err
	}
	p, err := pack.Load(path)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.pack = p
	s.PackID = p.ID
	s.PackPath = p.Path
	s.mu.Unlock()
	m.notify()
	return p, nil
}

// DetachPack drops the session pack. Core tools stay.
func (m *Manager) DetachPack(id string) error {
	s, err := m.readySession(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.pack = nil
	s.PackID = ""
	s.PackPath = ""
	s.mu.Unlock()
	m.notify()
	return nil
}

// PackOf returns the pack attached to the session, if any.
func (m *Manager) PackOf(id string) *pack.Pack {
	s, err := m.readySession(id)
	if err != nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pack
}

// AttachedPacks is the union of packs on live sessions, first-seen pack id wins.
func (m *Manager) AttachedPacks() []*pack.Pack {
	seen := map[string]struct{}{}
	var out []*pack.Pack
	for _, s := range m.Sessions() {
		s.mu.Lock()
		p := s.pack
		s.mu.Unlock()
		if p == nil {
			continue
		}
		if _, ok := seen[p.ID]; ok {
			continue
		}
		seen[p.ID] = struct{}{}
		out = append(out, p)
	}
	return out
}

// ResolveReadyID resolves an explicit session id, alias, target name, or pack id
// to a canonical ready session ID. Empty ref succeeds only when exactly one ready session exists.
func (m *Manager) ResolveReadyID(ref string) (string, error) {
	s, err := m.readySession(ref)
	if err != nil {
		return "", err
	}
	return s.ID, nil
}

func (m *Manager) readySession(id string) (*Session, error) {
	ref := strings.TrimSpace(id)
	all := m.Sessions()
	var readyList []*Session
	for _, s := range all {
		if s.State == StateReady {
			readyList = append(readyList, s)
		}
	}
	if ref == "" {
		if len(readyList) == 1 {
			return readyList[0], nil
		}
		if len(readyList) == 0 {
			return nil, fmt.Errorf("no active idalib session found")
		}
		return nil, fmt.Errorf("instanceId is required when more than one session is open (%s)", formatSessionChoices(readyList))
	}
	// 1. Exact session ID match (including non-ready sessions via Get for compatibility).
	if s, ok := m.Get(ref); ok {
		return s, nil
	}
	// 2. Exact case-insensitive match against PackID, TargetName, file stem, or metadata alias.
	lower := strings.ToLower(ref)
	var exact []*Session
	for _, s := range readyList {
		if matchesSessionExact(s, lower) {
			exact = append(exact, s)
		}
	}
	if len(exact) == 1 {
		return exact[0], nil
	}
	if len(exact) > 1 {
		return nil, fmt.Errorf("ambiguous target %q (%s)", ref, formatSessionChoices(exact))
	}
	// 3. Unique case-insensitive substring match against TargetName, PackID, or metadata alias.
	var partial []*Session
	for _, s := range readyList {
		if matchesSessionPartial(s, lower) {
			partial = append(partial, s)
		}
	}
	if len(partial) == 1 {
		return partial[0], nil
	}
	if len(partial) > 1 {
		return nil, fmt.Errorf("ambiguous target %q (%s)", ref, formatSessionChoices(partial))
	}
	return nil, fmt.Errorf("no active idalib session found for %q (%s)", ref, formatSessionChoices(readyList))
}

func matchesSessionExact(s *Session, lower string) bool {
	s.mu.Lock()
	packID := s.PackID
	target := s.TargetName
	alias := stringField(s.Metadata, "alias")
	s.mu.Unlock()
	if packID != "" && strings.ToLower(packID) == lower {
		return true
	}
	if target != "" {
		tl := strings.ToLower(target)
		if tl == lower {
			return true
		}
		stem := strings.TrimSuffix(tl, filepath.Ext(tl))
		if stem == lower {
			return true
		}
	}
	if alias != "" && strings.ToLower(alias) == lower {
		return true
	}
	return false
}

func matchesSessionPartial(s *Session, lower string) bool {
	s.mu.Lock()
	packID := s.PackID
	target := s.TargetName
	alias := stringField(s.Metadata, "alias")
	s.mu.Unlock()
	if packID != "" && strings.Contains(strings.ToLower(packID), lower) {
		return true
	}
	if target != "" && strings.Contains(strings.ToLower(target), lower) {
		return true
	}
	if alias != "" && strings.Contains(strings.ToLower(alias), lower) {
		return true
	}
	return false
}

func formatSessionChoices(list []*Session) string {
	if len(list) == 0 {
		return "none ready"
	}
	parts := make([]string, 0, len(list))
	for _, s := range list {
		s.mu.Lock()
		label := s.ID + ":" + s.TargetName
		if s.PackID != "" {
			label += " [pack=" + s.PackID + "]"
		}
		s.mu.Unlock()
		parts = append(parts, label)
	}
	return strings.Join(parts, ", ")
}

// Register tracks a pre-constructed session.
func (m *Manager) Register(s *Session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[s.ID] = s
	m.order = append(m.order, s.ID)
}

// Launch starts one native idalib worker for openPath with default options.
func (m *Manager) Launch(ctx context.Context, targetName, sourcePath, openPath, idaDir string) (*Session, error) {
	return m.LaunchWithOptions(ctx, targetName, sourcePath, openPath, idaDir, LaunchOptions{})
}

// LaunchWithOptions starts one native idalib worker for openPath. The worker links the
// installed libidalib and loads Hex-Rays itself. This process does not start Python.
func (m *Manager) LaunchWithOptions(ctx context.Context, targetName, sourcePath, openPath, idaDir string, opts LaunchOptions) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if openPath == "" {
		return nil, fmt.Errorf("target path is required")
	}
	if existing, ok := m.FindByPath(openPath); ok {
		if opts.Protected {
			existing.mu.Lock()
			existing.Protected = true
			existing.mu.Unlock()
		}
		return existing, nil
	}
	label := targetName
	if label == "" {
		label = filepath.Base(sourcePath)
	}
	if label == "" || label == "." {
		label = filepath.Base(openPath)
	}
	if err := validateLaunchOptions(opts); err != nil {
		return nil, fmt.Errorf("无法打开 %s：%w", label, err)
	}
	if idalib.LibraryFile(idaDir) == "" {
		return nil, fmt.Errorf("无法打开 %s：没有找到 libidalib", label)
	}
	bin, err := workerBinary()
	if err != nil {
		return nil, fmt.Errorf("无法打开 %s：%w", label, err)
	}
	m.mu.Lock()
	hub := m.hubAddr
	defaultLogDir := m.LogDir
	m.mu.Unlock()
	if hub == "" {
		return nil, fmt.Errorf("无法打开 %s：worker hub 没有在监听", label)
	}
	host, port, err := net.SplitHostPort(hub)
	if err != nil {
		return nil, fmt.Errorf("无法打开 %s：%w", label, err)
	}
	recovery, backupDir, err := PrepareDatabaseForOpen(openPath)
	if err != nil {
		return nil, fmt.Errorf("无法打开 %s：%w", label, err)
	}
	install := idalib.ResolveInstallDir(idaDir)
	id, err := m.newID()
	if err != nil {
		return nil, fmt.Errorf("无法打开 %s：%w", label, err)
	}

	args := []string{
		"--center-host", host,
		"--center-port", port,
		"--path", openPath,
		"--instance-id", id,
		"--ida-dir", install,
	}
	if opts.ReadOnly {
		args = append(args, "--read-only")
	}
	if p := strings.TrimSpace(opts.Processor); p != "" {
		args = append(args, "--processor", p)
	}
	if ft := strings.TrimSpace(opts.FileType); ft != "" {
		args = append(args, "--file-type", ft)
	}
	if ib := strings.TrimSpace(opts.ImageBase); ib != "" {
		args = append(args, "--image-base", ib)
	}
	if ep := strings.TrimSpace(opts.EntryPoint); ep != "" {
		args = append(args, "--entry-point", ep)
	}

	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), "IDADIR="+install)
	var stderr bytes.Buffer
	var logFile *os.File
	var logPath string
	logDir := opts.LogDir
	if logDir == "" {
		logDir = defaultLogDir
	}
	if logDir != "" {
		if mkErr := os.MkdirAll(logDir, 0o700); mkErr == nil {
			lp := filepath.Join(logDir, "worker-"+id+".log")
			if lf, fErr := os.OpenFile(lp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600); fErr == nil {
				logFile = lf
				logPath = lp
			}
		}
	}
	if logFile != nil {
		cmd.Stderr = io.MultiWriter(&stderr, logFile)
	} else {
		cmd.Stderr = &stderr
	}

	s := &Session{
		ID:           id,
		TargetName:   label,
		SourcePath:   sourcePath,
		DatabasePath: openPath,
		State:        StateLaunching,
		StartedAt:    time.Now(),
		ReadOnly:     opts.ReadOnly,
		Protected:    opts.Protected,
		Recovery:     recovery,
		BackupDir:    backupDir,
		LogPath:      logPath,
		cmd:          cmd,
		exited:       make(chan struct{}),
	}
	m.Register(s)
	if err := cmd.Start(); err != nil {
		if logFile != nil {
			_ = logFile.Close()
		}
		m.failLaunch(s, err.Error())
		return nil, fmt.Errorf("无法打开 %s：%w", label, err)
	}
	s.mu.Lock()
	s.PID = cmd.Process.Pid
	s.mu.Unlock()
	m.notify()

	exited := s.exited
	go func() {
		waitErr := cmd.Wait()
		if logFile != nil {
			_ = logFile.Close()
		}
		var crashed bool
		var reason string
		s.mu.Lock()
		prevState := s.State
		switch s.State {
		case StateLaunching, StateReady:
			if s.closing {
				s.State = StateClosed
				break
			}
			s.State = StateError
			if waitErr != nil {
				s.Error = waitErr.Error()
				reason = waitErr.Error()
			} else {
				reason = "worker 意外退出"
				s.Error = reason
			}
			if prevState == StateReady {
				crashed = true
			}
		case StateStopping:
			if waitErr != nil && s.Error == "" {
				s.Error = waitErr.Error()
			}
			s.State = StateClosed
		}
		s.mu.Unlock()
		if crashed {
			m.failPendingForSession(s.ID, "worker 意外退出，当前会话已失效: "+reason)
			if m.OnCrash != nil {
				m.OnCrash(s, reason)
			}
		}
		close(exited)
		m.notify()
	}()

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		s.mu.Lock()
		ready := s.State == StateReady && s.conn != nil
		failed := s.State == StateError
		s.mu.Unlock()
		if ready {
			return s, nil
		}
		if failed {
			msg := strings.TrimSpace(stderr.String())
			if msg == "" {
				msg = "worker 退出"
			}
			m.failLaunch(s, msg)
			return nil, fmt.Errorf("无法打开 %s：%s", label, msg)
		}
		select {
		case <-ctx.Done():
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			m.failLaunch(s, ctx.Err().Error())
			return nil, ctx.Err()
		case <-exited:
		case <-ticker.C:
		}
	}
}

func validateLaunchOptions(opts LaunchOptions) error {
	if ib := strings.TrimSpace(opts.ImageBase); ib != "" {
		v, err := strconv.ParseUint(ib, 0, 64)
		if err != nil {
			return fmt.Errorf("imageBase 无效: %s", ib)
		}
		if v%16 != 0 {
			return fmt.Errorf("imageBase 必须按 16 字节对齐: %s", ib)
		}
	}
	if ep := strings.TrimSpace(opts.EntryPoint); ep != "" {
		if _, err := strconv.ParseUint(ep, 0, 64); err != nil {
			return fmt.Errorf("entryPoint 无效: %s", ep)
		}
	}
	return nil
}

// newID is a short UUID: 8 lowercase hex characters. A taken id is drawn again.
func (m *Manager) newID() (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var b [4]byte
	for range 8 {
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		id := hex.EncodeToString(b[:])
		if _, taken := m.sessions[id]; !taken {
			return id, nil
		}
	}
	return "", fmt.Errorf("无法分配会话 ID")
}

func (m *Manager) failLaunch(s *Session, msg string) {
	s.mu.Lock()
	s.State = StateClosed
	s.Error = msg
	s.mu.Unlock()
	m.notify()
}

func workerBinary() (string, error) {
	if p := os.Getenv("JIG_IDALIB_WORKER"); p != "" {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
		return "", fmt.Errorf("JIG_IDALIB_WORKER 不存在: %s", p)
	}
	exe, _ := os.Executable()
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	wd, _ := os.Getwd()
	for _, c := range workerCandidates(exe, wd) {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("没有找到原生 worker jig-idalib")
}

// workerCandidates is where a packaged app and a repo checkout keep the
// worker. The bundle copy wins, so an installed app does not pick up a
// checkout that happens to be the working directory.
func workerCandidates(exe, wd string) []string {
	var out []string
	if res := bundleResources(exe); res != "" {
		out = append(out, filepath.Join(res, "jig-idalib"))
	}
	var roots []string
	if exe != "" {
		roots = append(roots, filepath.Dir(exe))
	}
	if wd != "" && (len(roots) == 0 || wd != roots[0]) {
		roots = append(roots, wd)
	}
	for _, root := range roots {
		dir := root
		for range 5 {
			out = append(out, filepath.Join(dir, "native", "idalib-worker", "jig-idalib"))
			next := filepath.Dir(dir)
			if next == dir {
				break
			}
			dir = next
		}
		out = append(out, filepath.Join(root, "jig-idalib"))
	}
	return out
}

func bundleResources(exe string) string {
	dir := filepath.Dir(exe)
	if exe != "" && filepath.Base(dir) == "MacOS" && filepath.Base(filepath.Dir(dir)) == "Contents" {
		return filepath.Join(filepath.Dir(dir), "Resources")
	}
	return ""
}

// Close asks the worker to pack the database and exit. It does not kill the
// process: SIGKILL leaves the .i64 unpacked. The session stays Stopping until
// the process actually exits.
func (m *Manager) Close(id string) error {
	m.mu.Lock()
	s, ok := m.sessions[id]
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("session %s not found", id)
	}

	s.mu.Lock()
	s.closing = true
	s.State = StateStopping
	conn := s.conn
	s.conn = nil
	exited := s.exited
	s.mu.Unlock()

	if conn != nil {
		s.writeM.Lock()
		_ = writeWireMessage(conn, map[string]any{"type": "shutdown", "instanceId": id})
		s.writeM.Unlock()
		_ = conn.Close()
	}
	if exited == nil {
		s.mu.Lock()
		s.State = StateClosed
		s.mu.Unlock()
	} else {
		select {
		case <-exited:
			s.mu.Lock()
			if s.State == StateStopping || s.State == StateError {
				s.State = StateClosed
			}
			s.mu.Unlock()
		default:
		}
	}
	m.notify()
	return nil
}

func (m *Manager) notify() {
	if m.OnChange != nil {
		m.OnChange()
	}
}

func readWireMessage(r io.Reader) (wireMessage, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return wireMessage{}, err
	}
	length := binary.BigEndian.Uint32(hdr[:])
	if length == 0 || length > 64*1024*1024 {
		return wireMessage{}, fmt.Errorf("invalid frame length %d", length)
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(r, buf); err != nil {
		return wireMessage{}, err
	}
	var msg wireMessage
	if err := json.Unmarshal(buf, &msg); err != nil {
		return wireMessage{}, err
	}
	return msg, nil
}

func writeWireMessage(w io.Writer, msg any) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(b)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}

func boolField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	v, _ := m[key].(bool)
	return v
}
