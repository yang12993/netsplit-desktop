package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"netsplit/internal/config"
	"netsplit/internal/launcher"
	"netsplit/internal/proxy"
	"netsplit/internal/ui"
	"netsplit/internal/winnet"
)

type DaemonInfo struct {
	PID       int    `json:"pid"`
	Addr      string `json:"addr"`
	Token     string `json:"token"`
	StartedAt int64  `json:"started_at"`
}

type Server struct {
	store    *config.Store
	proxySrv *proxy.Server
	token    string
	exePath  string
	listener net.Listener
	httpSrv  *http.Server
	onShowUI func()
	onQuit   func()
	onSyncUI func()
	wifiMu   sync.Mutex
	wifiBusy bool
}

func generateToken() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func New(store *config.Store, proxySrv *proxy.Server, exePath string, onShowUI, onQuit, onSyncTray func()) *Server {
	return &Server{
		store:    store,
		proxySrv: proxySrv,
		token:    generateToken(),
		exePath:  exePath,
		onShowUI: onShowUI,
		onQuit:   onQuit,
		onSyncUI: onSyncTray,
	}
}

func (s *Server) Token() string { return s.token }

func (s *Server) Addr() string {
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

func (s *Server) Start() error {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	s.listener = ln

	mux := http.NewServeMux()
	mux.Handle("/", ui.AssetsHandler())
	mux.HandleFunc("/api/health", s.handleHealth)
	mux.HandleFunc("/api/show", s.auth(s.handleShow))
	mux.HandleFunc("/api/status", s.auth(s.handleStatus))
	mux.HandleFunc("/api/proxy/toggle", s.auth(s.handleProxyToggle))
	mux.HandleFunc("/api/wifi/toggle", s.auth(s.handleWifiToggle))
	mux.HandleFunc("/api/adb/forward", s.auth(s.handleAdbForward))
	mux.HandleFunc("/api/config", s.auth(s.handleConfig))
	mux.HandleFunc("/api/rules/add", s.auth(s.handleRuleAdd))
	mux.HandleFunc("/api/rules/remove", s.auth(s.handleRuleRemove))
	mux.HandleFunc("/api/rules/batch", s.auth(s.handleRuleBatch))
	mux.HandleFunc("/api/route/test", s.auth(s.handleRouteTest))
	mux.HandleFunc("/api/logs", s.auth(s.handleLogs))
	mux.HandleFunc("/api/logs/clear", s.auth(s.handleLogsClear))
	mux.HandleFunc("/api/apps", s.auth(s.handleApps))
	mux.HandleFunc("/api/apps/browse", s.auth(s.handleAppsBrowse))
	mux.HandleFunc("/api/apps/launch", s.auth(s.handleAppsLaunch))
	mux.HandleFunc("/api/apps/shortcut", s.auth(s.handleAppsShortcut))
	mux.HandleFunc("/api/autostart", s.auth(s.handleAutoStart))

	s.httpSrv = &http.Server{Handler: s.cors(mux)}

	if err := s.writeDaemonFile(); err != nil {
		_ = ln.Close()
		return err
	}
	go func() {
		_ = s.httpSrv.Serve(ln)
	}()
	return nil
}

func (s *Server) Stop() {
	_ = os.Remove(filepath.Join(s.store.RuntimeDir(), "daemon.json"))
	if s.httpSrv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = s.httpSrv.Shutdown(ctx)
		cancel()
	}
}

func (s *Server) writeDaemonFile() error {
	rt := s.store.RuntimeDir()
	if err := os.MkdirAll(rt, 0o755); err != nil {
		return err
	}
	info := DaemonInfo{
		PID:       os.Getpid(),
		Addr:      s.Addr(),
		Token:     s.token,
		StartedAt: time.Now().Unix(),
	}
	data, _ := json.MarshalIndent(info, "", "  ")
	p := filepath.Join(rt, "daemon.json")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func ReadDaemonInfo(runtimeDir string) (*DaemonInfo, error) {
	data, err := os.ReadFile(filepath.Join(runtimeDir, "daemon.json"))
	if err != nil {
		return nil, err
	}
	var info DaemonInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-NetSplit-Token")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("X-NetSplit-Token")
		if tok == "" {
			tok = r.URL.Query().Get("token")
		}
		if tok != s.token {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, code int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(payload)
}

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(dst)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pid": os.Getpid()})
}

func (s *Server) handleShow(w http.ResponseWriter, r *http.Request) {
	if s.onShowUI != nil {
		go s.onShowUI()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.Get()
	adapters, _ := winnet.ListIPv4Adapters()
	wlan := winnet.GetWlanStatus(cfg.Egress.WlanInterface)
	stats := s.proxySrv.Stats()

	s.wifiMu.Lock()
	wifiBusy := s.wifiBusy
	s.wifiMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"stats":      stats,
		"wlan":       wlan,
		"adapters":   adapters,
		"autostart":  launcher.IsAutoStartEnabled(),
		"wifi_busy":  wifiBusy,
		"config":     cfg,
		"config_dir": filepath.Dir(s.store.Path()),
	})
}

func (s *Server) handleProxyToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST only"})
		return
	}
	st := s.proxySrv.Stats()
	if st.Running {
		s.proxySrv.Stop()
	} else {
		if err := s.proxySrv.Start(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	}
	if s.onSyncUI != nil {
		s.onSyncUI()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stats": s.proxySrv.Stats()})
}

func (s *Server) handleWifiToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST only"})
		return
	}
	s.wifiMu.Lock()
	if s.wifiBusy {
		s.wifiMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "正在切换 Wi-Fi，请稍候"})
		return
	}
	s.wifiBusy = true
	s.wifiMu.Unlock()

	defer func() {
		s.wifiMu.Lock()
		s.wifiBusy = false
		s.wifiMu.Unlock()
		if s.onSyncUI != nil {
			s.onSyncUI()
		}
	}()

	res, err := winnet.ToggleWiFi(s.store.Get())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

func (s *Server) handleAdbForward(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST only"})
		return
	}
	st := s.proxySrv.SyncAdbForward(true)
	if s.onSyncUI != nil {
		s.onSyncUI()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"adb_status": st,
		"stats":      s.proxySrv.Stats(),
	})
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": s.store.Get()})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET/POST only"})
		return
	}
	var req struct {
		Egress *config.EgressConfig `json:"egress"`
		Proxy  *config.ProxyConfig  `json:"proxy"`
		UI     *config.UIConfig     `json:"ui"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	cfg := s.store.Get()
	oldHost, oldPort := cfg.Proxy.Host, cfg.Proxy.Port
	if req.Egress != nil {
		cfg.Egress = *req.Egress
	}
	if req.Proxy != nil {
		cfg.Proxy = *req.Proxy
	}
	if req.UI != nil {
		cfg.UI = *req.UI
	}
	if err := s.store.Save(cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.proxySrv.ReloadRules()
	// Restart listener if host/port changed while running
	if (cfg.Proxy.Host != oldHost || cfg.Proxy.Port != oldPort) && s.proxySrv.Stats().Running {
		s.proxySrv.Stop()
		if err := s.proxySrv.Start(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	}
	if s.onSyncUI != nil {
		s.onSyncUI()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": s.store.Get()})
}

func (s *Server) handleRuleAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST only"})
		return
	}
	var req struct {
		List   string `json:"list"` // "hotspot" | "company"
		Domain string `json:"domain"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	dom, err := s.store.AddDomain(req.List, req.Domain)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.proxySrv.ReloadRules()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "domain": dom, "routing": s.store.Get().Routing})
}

func (s *Server) handleRuleRemove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST only"})
		return
	}
	var req struct {
		List   string `json:"list"`
		Domain string `json:"domain"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if err := s.store.RemoveDomain(req.List, req.Domain); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.proxySrv.ReloadRules()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "routing": s.store.Get().Routing})
}

func (s *Server) handleRuleBatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST only"})
		return
	}
	var req struct {
		List string `json:"list"`
		Text string `json:"text"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	lines := strings.FieldsFunc(req.Text, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ',' || r == ';' || r == ' ' || r == '\t'
	})
	var added []string
	var errs []string
	for _, raw := range lines {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		dom, err := s.store.AddDomain(req.List, raw)
		if err != nil {
			errs = append(errs, err.Error())
		} else {
			added = append(added, dom)
		}
	}
	s.proxySrv.ReloadRules()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"added":   added,
		"errors":  errs,
		"routing": s.store.Get().Routing,
	})
}

func (s *Server) handleRouteTest(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.Query().Get("target")
	host := config.ExtractDomain(raw)
	if host == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请输入域名、URL 或 IP"})
		return
	}
	d := s.proxySrv.Router().Decide(host)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"host":     host,
		"decision": d,
	})
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	sinceStr := r.URL.Query().Get("since")
	since, _ := strconv.ParseUint(sinceStr, 10, 64)
	rev, _ := strconv.ParseUint(r.URL.Query().Get("rev"), 10, 64)
	events, latestSeq, latestRev := s.proxySrv.EventsSince(since, rev)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"events":     events,
		"latest_seq": latestSeq,
		"latest_rev": latestRev,
	})
}

func (s *Server) handleLogsClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST only"})
		return
	}
	s.proxySrv.ClearEvents()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleApps(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "apps": s.store.Get().CustomApps})
	case http.MethodPost:
		var app config.CustomApp
		if err := decodeJSON(r, &app); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		app.Name = strings.TrimSpace(app.Name)
		app.ExePath = strings.TrimSpace(app.ExePath)
		if app.Name == "" || app.ExePath == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请填写应用名称和程序路径"})
			return
		}
		if app.ID == "" {
			app.ID = fmt.Sprintf("app-%d", time.Now().UnixMilli())
		}
		if app.Mode == "" {
			app.Mode = "both"
		}
		cfg := s.store.Get()
		updated := false
		for i := range cfg.CustomApps {
			if cfg.CustomApps[i].ID == app.ID {
				cfg.CustomApps[i] = app
				updated = true
				break
			}
		}
		if !updated {
			cfg.CustomApps = append(cfg.CustomApps, app)
		}
		if err := s.store.Save(cfg); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if s.onSyncUI != nil {
			s.onSyncUI()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "apps": s.store.Get().CustomApps})
	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "缺少 id"})
			return
		}
		cfg := s.store.Get()
		out := make([]config.CustomApp, 0, len(cfg.CustomApps))
		for _, a := range cfg.CustomApps {
			if a.ID != id {
				out = append(out, a)
			}
		}
		cfg.CustomApps = out
		if err := s.store.Save(cfg); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if s.onSyncUI != nil {
			s.onSyncUI()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "apps": s.store.Get().CustomApps})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
	}
}

func (s *Server) handleAppsBrowse(w http.ResponseWriter, r *http.Request) {
	path, err := launcher.BrowseExeFile()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": path})
}

func (s *Server) findApp(id string) (config.CustomApp, bool) {
	for _, a := range s.store.Get().CustomApps {
		if a.ID == id {
			return a, true
		}
	}
	return config.CustomApp{}, false
}

func (s *Server) handleAppsLaunch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST only"})
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	app, ok := s.findApp(req.ID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "未找到该应用配置"})
		return
	}
	if !s.proxySrv.Stats().Running {
		if err := s.proxySrv.Start(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if s.onSyncUI != nil {
			s.onSyncUI()
		}
	}
	if err := launcher.LaunchApp(app, s.store.Get(), true); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAppsShortcut(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST only"})
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	app, ok := s.findApp(req.ID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "未找到该应用配置"})
		return
	}
	desktop := launcher.DesktopDir()
	safeName := strings.Map(func(c rune) rune {
		if strings.ContainsRune(`\/:*?"<>|`, c) {
			return '-'
		}
		return c
	}, app.Name)
	lnkPath := filepath.Join(desktop, safeName+".lnk")
	iconPath := config.ExpandPath(app.ExePath)
	if _, err := os.Stat(iconPath); err != nil {
		iconPath = s.exePath
	}
	args := fmt.Sprintf(`--launch-app "%s"`, app.ID)
	if err := launcher.CreateShortcut(lnkPath, s.exePath, args, filepath.Dir(s.exePath), iconPath, "NetSplit 分流启动: "+app.Name); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": lnkPath})
}

func (s *Server) handleAutoStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST only"})
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if err := launcher.SetAutoStart(req.Enabled, s.exePath); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "autostart": launcher.IsAutoStartEnabled()})
}

func IsErrInvalidDaemon(err error) bool {
	return errors.Is(err, os.ErrNotExist)
}
