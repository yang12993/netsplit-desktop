package proxy

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"netsplit/internal/config"
	"netsplit/internal/winnet"
)

var ErrCompanyNetworkUnavailable = errors.New("公司网络不可用（已严格隔离，禁止走外网/热点）")

type RouteEvent struct {
	Seq        uint64 `json:"seq"`
	Timestamp  string `json:"timestamp"`
	Protocol   string `json:"protocol"` // "HTTP" | "HTTPS" | "SOCKS5"
	Host       string `json:"host"`
	Port       int    `json:"port"`
	Egress     string `json:"egress"` // "company" | "hotspot" | "blocked" | "error"
	Adapter    string `json:"adapter"`
	Reason     string `json:"reason"`
	TargetIP   string `json:"target_ip"`
	Detail     string `json:"detail,omitempty"`
	Result     string `json:"result,omitempty"`
	StatusCode int    `json:"status_code,omitempty"`
	Rev        uint64 `json:"rev,omitempty"`
}

type ProxyStats struct {
	Running        bool              `json:"running"`
	ListenAddr     string            `json:"listen_addr"`
	TotalHotspot   uint64            `json:"total_hotspot"`
	TotalCompany   uint64            `json:"total_company"`
	TotalBlocked   uint64            `json:"total_blocked"`
	ActiveHotspot  int64             `json:"active_hotspot"`
	ActiveCompany  int64             `json:"active_company"`
	ExternalMode   string            `json:"external_mode"`
	CompanySource  string            `json:"company_source"`
	ExternalSource string            `json:"external_source"`
	MetricWarning  string            `json:"metric_warning"`
	AdbStatus      *winnet.AdbStatus `json:"adb_status,omitempty"`
}

type eventRing struct {
	mu     sync.RWMutex
	max    int
	seq    uint64
	rev    uint64
	events []RouteEvent
}

func newEventRing(max int) *eventRing {
	return &eventRing{max: max, events: make([]RouteEvent, 0, max)}
}

func (r *eventRing) push(ev RouteEvent) RouteEvent {
	r.mu.Lock()
	r.seq++
	r.rev++
	ev.Seq = r.seq
	ev.Rev = r.rev
	if len(r.events) >= r.max {
		copy(r.events, r.events[1:])
		r.events[len(r.events)-1] = ev
	} else {
		r.events = append(r.events, ev)
	}
	r.mu.Unlock()
	return ev
}

func (r *eventRing) since(seq, rev uint64) ([]RouteEvent, uint64, uint64) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.events) == 0 {
		return []RouteEvent{}, r.seq, r.rev
	}
	out := make([]RouteEvent, 0, len(r.events))
	for _, ev := range r.events {
		if ev.Seq > seq || ev.Rev > rev {
			out = append(out, ev)
		}
	}
	return out, r.seq, r.rev
}

func (r *eventRing) updateResult(seq uint64, result string, statusCode int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.events {
		if r.events[i].Seq != seq {
			continue
		}
		r.rev++
		r.events[i].Result = result
		r.events[i].StatusCode = statusCode
		r.events[i].Rev = r.rev
		return
	}
}

func (r *eventRing) clear() {
	r.mu.Lock()
	r.events = r.events[:0]
	r.mu.Unlock()
}

type Server struct {
	store  *config.Store
	router *RouteEngine
	dns    *ScopedDNSResolver
	ring   *eventRing

	mu       sync.Mutex
	running  bool
	listener net.Listener
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	logFile  *os.File
	logger   *log.Logger

	companyTunnelsMu  sync.Mutex
	companyTunnels    map[net.Conn]struct{}
	externalTunnelsMu sync.Mutex
	externalTunnels   map[net.Conn]struct{}

	totalHotspot  atomic.Uint64
	totalCompany  atomic.Uint64
	totalBlocked  atomic.Uint64
	activeHotspot atomic.Int64
	activeCompany atomic.Int64

	statusMu       sync.RWMutex
	companySource  string
	externalSource string
	metricWarning  string
	adbStatus      *winnet.AdbStatus

	adbMu sync.Mutex
}

func NewServer(store *config.Store) *Server {
	cfg := store.Get()
	s := &Server{
		store:           store,
		router:          NewRouteEngine(cfg),
		dns:             NewScopedDNSResolver(cfg.Proxy.DNSFallbacks, cfg.Proxy.DNSCacheTTLSec),
		ring:            newEventRing(400),
		companyTunnels:  make(map[net.Conn]struct{}),
		externalTunnels: make(map[net.Conn]struct{}),
	}
	s.initLogger()
	return s
}

func (s *Server) initLogger() {
	rtDir := s.store.RuntimeDir()
	_ = os.MkdirAll(rtDir, 0o755)
	logPath := filepath.Join(rtDir, "proxy.log")
	if info, err := os.Stat(logPath); err == nil && info.Size() > 2*1024*1024 {
		_ = os.Remove(logPath + ".bak")
		_ = os.Rename(logPath, logPath+".bak")
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		s.logger = log.New(os.Stdout, "", log.LstdFlags)
		return
	}
	s.logFile = f
	s.logger = log.New(f, "", log.LstdFlags)
}

func (s *Server) CloseLogger() {
	if s.logFile != nil {
		_ = s.logFile.Close()
		s.logFile = nil
	}
}

func (s *Server) Router() *RouteEngine { return s.router }

func (s *Server) ReloadRules() {
	cfg := s.store.Get()
	s.router.Update(cfg)
	s.dns.UpdateSettings(cfg.Proxy.DNSFallbacks, cfg.Proxy.DNSCacheTTLSec)
	s.dns.ClearScope("")
	s.logf("[INFO] Rules hot-reloaded: strict_company=%d hotspot_whitelist=%d external_mode=%s",
		len(cfg.Routing.StrictCompanyDomains), len(cfg.Routing.HotspotDomains), cfg.Egress.ExternalMode)
	if cfg.Egress.ExternalMode == "upstream_proxy" && cfg.Egress.AdbAutoForward {
		go s.SyncAdbForward(false)
	} else {
		s.statusMu.Lock()
		s.adbStatus = nil
		s.statusMu.Unlock()
	}
}

func (s *Server) logf(format string, args ...any) {
	if s.logger != nil {
		s.logger.Printf(format, args...)
	}
}

func (s *Server) recordEvent(ev RouteEvent) uint64 {
	ev.Timestamp = time.Now().Format("15:04:05")
	stored := s.ring.push(ev)
	switch ev.Egress {
	case "hotspot":
		s.totalHotspot.Add(1)
	case "company":
		s.totalCompany.Add(1)
	case "blocked":
		s.totalBlocked.Add(1)
	}
	if s.router.LogRoutes() {
		s.logf("[%s:%s|%s] %s:%d -> %s %s",
			strings.ToUpper(ev.Egress), ev.Adapter, ev.Reason, ev.Host, ev.Port, ev.TargetIP, ev.Detail)
	}
	return stored.Seq
}

func (s *Server) EventsSince(seq, rev uint64) ([]RouteEvent, uint64, uint64) {
	return s.ring.since(seq, rev)
}

func classifyConnError(err error) string {
	if err == nil {
		return "连接失败"
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded") || strings.Contains(msg, "i/o timeout"):
		return "超时"
	case strings.Contains(msg, "reset") || strings.Contains(msg, "forcibly closed") || strings.Contains(msg, "broken pipe"):
		return "连接被重置"
	default:
		return "连接失败"
	}
}

func relayResult(serverBytes int64, err error) string {
	if err != nil && !errors.Is(err, io.EOF) {
		return classifyConnError(err)
	}
	if serverBytes == 0 {
		return "连接失败"
	}
	return "已连通"
}
func (s *Server) ClearEvents() { s.ring.clear() }

func (s *Server) Start() error {
	return s.StartOnAddr("")
}

func (s *Server) StartOnAddr(overrideAddr string) error {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return nil
	}
	cfg := s.store.Get()
	addr := overrideAddr
	if addr == "" {
		addr = net.JoinHostPort(cfg.Proxy.Host, strconv.Itoa(cfg.Proxy.Port))
	}
	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("监听 %s 失败: %w", addr, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.listener = ln
	s.cancel = cancel
	s.running = true
	s.mu.Unlock()

	s.ReloadRules()
	s.logf("[INFO] NetSplit Go dual-egress proxy listening on %s", ln.Addr().String())

	s.wg.Add(2)
	go s.acceptLoop(ctx, ln)
	go s.watchInterfaces(ctx)
	return nil
}

func (s *Server) Stop() {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}
	s.running = false
	cancel := s.cancel
	ln := s.listener
	s.listener = nil
	s.cancel = nil
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if ln != nil {
		_ = ln.Close()
	}
	s.evictTunnels("company", "proxy stop")
	s.evictTunnels("hotspot", "proxy stop")
	s.wg.Wait()
	s.logf("[INFO] NetSplit Go proxy stopped")
}

func (s *Server) Stats() ProxyStats {
	s.mu.Lock()
	running := s.running
	addr := ""
	if s.listener != nil {
		addr = s.listener.Addr().String()
	}
	s.mu.Unlock()

	cfg := s.store.Get()
	s.statusMu.RLock()
	compSrc := s.companySource
	extSrc := s.externalSource
	warn := s.metricWarning
	var adbCopy *winnet.AdbStatus
	if s.adbStatus != nil {
		cp := *s.adbStatus
		adbCopy = &cp
	}
	s.statusMu.RUnlock()

	return ProxyStats{
		Running:        running,
		ListenAddr:     addr,
		TotalHotspot:   s.totalHotspot.Load(),
		TotalCompany:   s.totalCompany.Load(),
		TotalBlocked:   s.totalBlocked.Load(),
		ActiveHotspot:  s.activeHotspot.Load(),
		ActiveCompany:  s.activeCompany.Load(),
		ExternalMode:   cfg.Egress.ExternalMode,
		CompanySource:  compSrc,
		ExternalSource: extSrc,
		MetricWarning:  warn,
		AdbStatus:      adbCopy,
	}
}

func (s *Server) acceptLoop(ctx context.Context, ln net.Listener) {
	defer s.wg.Done()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			s.handleClient(ctx, c)
		}(conn)
	}
}

func (s *Server) resolveCompanyAdapter(cfg config.Config) (winnet.AdapterInfo, string, error) {
	ethAlias := cfg.Egress.CompanyEthernetAlias
	if ethAlias == "" {
		ethAlias = "以太网"
	}
	eth, _ := winnet.GetAdapterByAlias(ethAlias)
	if eth != nil && eth.IsUp && eth.IPv4 != "" {
		return *eth, "ethernet", nil
	}
	if cfg.Egress.CompanyMode == "auto" && cfg.Egress.CompanyWifiSSID != "" {
		wlanAlias := cfg.Egress.WlanInterface
		if wlanAlias == "" {
			wlanAlias = "WLAN"
		}
		st := winnet.GetWlanStatus(wlanAlias)
		if st.IsConnected && st.SSID == cfg.Egress.CompanyWifiSSID {
			wlan, _ := winnet.GetAdapterByAlias(wlanAlias)
			if wlan != nil && wlan.IsUp && wlan.IPv4 != "" {
				return *wlan, "wifi:" + st.SSID, nil
			}
		}
	}
	return winnet.AdapterInfo{}, "", fmt.Errorf("%w：%s 已断开且 Wi-Fi 非 %s", ErrCompanyNetworkUnavailable, ethAlias, cfg.Egress.CompanyWifiSSID)
}

func (s *Server) resolveExternalAdapter(cfg config.Config) (winnet.AdapterInfo, string, error) {
	mode := cfg.Egress.ExternalMode
	switch mode {
	case "usb_tether":
		usb, err := winnet.FindUSBTetherAdapter(cfg.Egress.UsbAdapterAlias)
		if err != nil {
			return winnet.AdapterInfo{}, "", err
		}
		if usb == nil || !usb.IsUp || usb.IPv4 == "" {
			return winnet.AdapterInfo{}, "", errors.New("未检测到可用的手机 USB 网络共享 (RNDIS/NCM) 网卡")
		}
		return *usb, "usb:" + usb.Alias, nil
	case "wifi_hotspot", "":
		wlanAlias := cfg.Egress.WlanInterface
		if wlanAlias == "" {
			wlanAlias = "WLAN"
		}
		wlan, err := winnet.GetAdapterByAlias(wlanAlias)
		if err != nil || wlan == nil || !wlan.IsUp || wlan.IPv4 == "" {
			return winnet.AdapterInfo{}, "", fmt.Errorf("无线网卡 %s 未连接或未获取到 IPv4", wlanAlias)
		}
		if cfg.Proxy.RequireHotspotSSID {
			st := winnet.GetWlanStatus(wlanAlias)
			if !st.IsConnected || st.SSID != cfg.Networks.Hotspot.SSID {
				return winnet.AdapterInfo{}, "", fmt.Errorf("WLAN 当前为 '%s'，非热点 '%s'", st.SSID, cfg.Networks.Hotspot.SSID)
			}
		}
		return *wlan, "wifi:" + cfg.Networks.Hotspot.SSID, nil
	default:
		return winnet.AdapterInfo{}, "upstream", nil
	}
}

func (s *Server) dialViaUpstreamProxy(ctx context.Context, upstreamRaw, targetHost string, targetPort int) (net.Conn, string, error) {
	u, err := url.Parse(strings.TrimSpace(upstreamRaw))
	if err != nil || u.Host == "" {
		return nil, "", fmt.Errorf("无效的上游代理地址: %q", upstreamRaw)
	}
	scheme := strings.ToLower(u.Scheme)
	proxyAddr := u.Host
	if !strings.Contains(proxyAddr, ":") {
		if scheme == "socks5" || scheme == "socks5h" {
			proxyAddr = net.JoinHostPort(proxyAddr, "1080")
		} else {
			proxyAddr = net.JoinHostPort(proxyAddr, "7890")
		}
	}

	d := &net.Dialer{Timeout: 8 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, "", fmt.Errorf("连接上游代理 %s 失败: %w", proxyAddr, err)
	}

	if scheme == "socks5" || scheme == "socks5h" {
		_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
		if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
			conn.Close()
			return nil, "", err
		}
		greet := make([]byte, 2)
		if _, err := io.ReadFull(conn, greet); err != nil || greet[0] != 0x05 || greet[1] != 0x00 {
			conn.Close()
			return nil, "", errors.New("上游 SOCKS5 握手失败")
		}
		if len(targetHost) > 255 {
			conn.Close()
			return nil, "", errors.New("域名过长")
		}
		req := make([]byte, 0, 7+len(targetHost))
		req = append(req, 0x05, 0x01, 0x00, 0x03, byte(len(targetHost)))
		req = append(req, targetHost...)
		portBuf := make([]byte, 2)
		binary.BigEndian.PutUint16(portBuf, uint16(targetPort))
		req = append(req, portBuf...)
		if _, err := conn.Write(req); err != nil {
			conn.Close()
			return nil, "", err
		}
		hdr := make([]byte, 4)
		if _, err := io.ReadFull(conn, hdr); err != nil {
			conn.Close()
			return nil, "", err
		}
		if hdr[1] != 0x00 {
			conn.Close()
			return nil, "", fmt.Errorf("上游 SOCKS5 拒绝建连 (rep=%d)", hdr[1])
		}
		switch hdr[3] {
		case 0x01:
			_, _ = io.ReadFull(conn, make([]byte, 6))
		case 0x03:
			dl := make([]byte, 1)
			if _, err := io.ReadFull(conn, dl); err == nil {
				_, _ = io.ReadFull(conn, make([]byte, int(dl[0])+2))
			}
		case 0x04:
			_, _ = io.ReadFull(conn, make([]byte, 18))
		}
		_ = conn.SetDeadline(time.Time{})
		return conn, "upstream:" + proxyAddr, nil
	}

	// Default HTTP CONNECT to upstream proxy
	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	authority := net.JoinHostPort(targetHost, strconv.Itoa(targetPort))
	reqStr := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Connection: keep-alive\r\n\r\n", authority, authority)
	if _, err := conn.Write([]byte(reqStr)); err != nil {
		conn.Close()
		return nil, "", err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		conn.Close()
		return nil, "", fmt.Errorf("上游 HTTP CONNECT 响应失败: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		conn.Close()
		return nil, "", fmt.Errorf("上游代理返回 %s", resp.Status)
	}
	_ = conn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		peeked, _ := br.Peek(br.Buffered())
		return &prefixedConn{Conn: conn, prefix: peeked}, "upstream:" + proxyAddr, nil
	}
	return conn, "upstream:" + proxyAddr, nil
}

type prefixedConn struct {
	net.Conn
	prefix []byte
}

func (p *prefixedConn) Read(b []byte) (int, error) {
	if len(p.prefix) > 0 {
		n := copy(b, p.prefix)
		p.prefix = p.prefix[n:]
		return n, nil
	}
	return p.Conn.Read(b)
}

func (s *Server) openRoutedConnection(
	ctx context.Context,
	protocol string,
	host string,
	port int,
) (net.Conn, string, uint64, error) {
	cfg := s.store.Get()
	decision := s.router.Decide(host)

	if decision.Egress == "loopback" {
		d := &net.Dialer{Timeout: 8 * time.Second}
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		return conn, "loopback", 0, err
	}

	if decision.Egress == "company" {
		adapter, src, err := s.resolveCompanyAdapter(cfg)
		if err != nil {
			seq := s.recordEvent(RouteEvent{
				Protocol: protocol,
				Host:     host,
				Port:     port,
				Egress:   "blocked",
				Adapter:  "none",
				Reason:   decision.Reason,
				Detail:   err.Error(),
				Result:   "连接失败",
			})
			return nil, "blocked", seq, fmt.Errorf("%w: %v", ErrCompanyNetworkUnavailable, err)
		}
		ips, err := s.dns.Resolve(ctx, host, adapter, "company", true, false)
		if err != nil {
			seq := s.recordEvent(RouteEvent{
				Protocol: protocol,
				Host:     host,
				Port:     port,
				Egress:   "error",
				Adapter:  adapter.Alias,
				Reason:   decision.Reason,
				Detail:   err.Error(),
				Result:   classifyConnError(err),
			})
			return nil, "company", seq, err
		}
		dialer := winnet.NewBoundTCPDialer(adapter, 10*time.Second)
		var lastErr error
		for _, ip := range ips {
			c, err := dialer.DialContext(ctx, "tcp4", net.JoinHostPort(ip, strconv.Itoa(port)))
			if err == nil {
				seq := s.recordEvent(RouteEvent{
					Protocol: protocol,
					Host:     host,
					Port:     port,
					Egress:   "company",
					Adapter:  fmt.Sprintf("%s(%s)", adapter.Alias, src),
					Reason:   decision.Reason,
					TargetIP: ip,
					Result:   "已连通",
				})
				return c, "company", seq, nil
			}
			lastErr = err
		}
		s.dns.Evict("company", host)
		seq := s.recordEvent(RouteEvent{
			Protocol: protocol,
			Host:     host,
			Port:     port,
			Egress:   "error",
			Adapter:  adapter.Alias,
			Reason:   decision.Reason,
			Detail:   fmt.Sprint(lastErr),
			Result:   classifyConnError(lastErr),
		})
		return nil, "company", seq, fmt.Errorf("公司网建连失败 %s:%d: %w", host, port, lastErr)
	}

	// External VPN egress (3 modes: wifi_hotspot | usb_tether | upstream_proxy)
	if cfg.Egress.ExternalMode == "upstream_proxy" {
		c, label, err := s.dialViaUpstreamProxy(ctx, cfg.Egress.UpstreamProxyURL, host, port)
		if err != nil {
			seq := s.recordEvent(RouteEvent{
				Protocol: protocol,
				Host:     host,
				Port:     port,
				Egress:   "error",
				Adapter:  "upstream",
				Reason:   decision.Reason,
				Detail:   err.Error(),
				Result:   classifyConnError(err),
			})
			return nil, "hotspot", seq, err
		}
		seq := s.recordEvent(RouteEvent{
			Protocol: protocol,
			Host:     host,
			Port:     port,
			Egress:   "hotspot",
			Adapter:  label,
			Reason:   decision.Reason,
			TargetIP: label,
			Result:   "已连通",
		})
		return c, "hotspot", seq, nil
	}

	adapter, src, err := s.resolveExternalAdapter(cfg)
	if err != nil {
		seq := s.recordEvent(RouteEvent{
			Protocol: protocol,
			Host:     host,
			Port:     port,
			Egress:   "error",
			Adapter:  "external",
			Reason:   decision.Reason,
			Detail:   err.Error(),
			Result:   classifyConnError(err),
		})
		return nil, "hotspot", seq, err
	}

	ips, err := s.dns.Resolve(ctx, host, adapter, "hotspot", false, true)
	if err != nil {
		seq := s.recordEvent(RouteEvent{
			Protocol: protocol,
			Host:     host,
			Port:     port,
			Egress:   "error",
			Adapter:  adapter.Alias,
			Reason:   decision.Reason,
			Detail:   err.Error(),
			Result:   classifyConnError(err),
		})
		return nil, "hotspot", seq, err
	}

	dialer := winnet.NewBoundTCPDialer(adapter, 12*time.Second)
	var lastErr error
	for idx, ip := range ips {
		if idx >= 4 {
			break
		}
		c, err := dialer.DialContext(ctx, "tcp4", net.JoinHostPort(ip, strconv.Itoa(port)))
		if err == nil {
			seq := s.recordEvent(RouteEvent{
				Protocol: protocol,
				Host:     host,
				Port:     port,
				Egress:   "hotspot",
				Adapter:  fmt.Sprintf("%s(%s)", adapter.Alias, src),
				Reason:   decision.Reason,
				TargetIP: ip,
				Result:   "已连通",
			})
			return c, "hotspot", seq, nil
		}
		lastErr = err
		if idx == 0 {
			s.dns.Evict("hotspot", host)
		}
	}
	seq := s.recordEvent(RouteEvent{
		Protocol: protocol,
		Host:     host,
		Port:     port,
		Egress:   "error",
		Adapter:  adapter.Alias,
		Reason:   decision.Reason,
		Detail:   fmt.Sprint(lastErr),
		Result:   classifyConnError(lastErr),
	})
	return nil, "hotspot", seq, fmt.Errorf("外网建连失败 %s:%d: %w", host, port, lastErr)
}

func (s *Server) registerTunnel(egress string, c1, c2 net.Conn) {
	if egress == "hotspot" {
		s.externalTunnelsMu.Lock()
		s.externalTunnels[c1] = struct{}{}
		s.externalTunnels[c2] = struct{}{}
		s.externalTunnelsMu.Unlock()
		s.activeHotspot.Add(1)
	} else if egress == "company" {
		s.companyTunnelsMu.Lock()
		s.companyTunnels[c1] = struct{}{}
		s.companyTunnels[c2] = struct{}{}
		s.companyTunnelsMu.Unlock()
		s.activeCompany.Add(1)
	}
}

func (s *Server) unregisterTunnel(egress string, c1, c2 net.Conn) {
	if egress == "hotspot" {
		s.externalTunnelsMu.Lock()
		delete(s.externalTunnels, c1)
		delete(s.externalTunnels, c2)
		s.externalTunnelsMu.Unlock()
		s.activeHotspot.Add(-1)
	} else if egress == "company" {
		s.companyTunnelsMu.Lock()
		delete(s.companyTunnels, c1)
		delete(s.companyTunnels, c2)
		s.companyTunnelsMu.Unlock()
		s.activeCompany.Add(-1)
	}
}

func (s *Server) evictTunnels(egress, reason string) {
	var conns []net.Conn
	if egress == "hotspot" {
		s.externalTunnelsMu.Lock()
		for c := range s.externalTunnels {
			conns = append(conns, c)
		}
		s.externalTunnels = make(map[net.Conn]struct{})
		s.externalTunnelsMu.Unlock()
	} else {
		s.companyTunnelsMu.Lock()
		for c := range s.companyTunnels {
			conns = append(conns, c)
		}
		s.companyTunnels = make(map[net.Conn]struct{})
		s.companyTunnelsMu.Unlock()
	}
	for _, c := range conns {
		_ = c.Close()
	}
	if len(conns) > 0 {
		s.logf("[INFO] Evicted %d %s tunnel socket(s): %s", len(conns), egress, reason)
	}
}

func (s *Server) relay(egress string, client, remote net.Conn) (int64, error) {
	s.registerTunnel(egress, client, remote)
	defer s.unregisterTunnel(egress, client, remote)
	defer remote.Close()
	defer client.Close()

	done := make(chan struct{}, 2)
	var serverBytes int64
	var serverErr error
	go func() {
		_, _ = io.Copy(remote, client)
		if tc, ok := remote.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		serverBytes, serverErr = io.Copy(client, remote)
		if tc, ok := client.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
	// Allow brief grace for reverse FIN before force closing
	_ = client.SetDeadline(time.Now().Add(200 * time.Millisecond))
	_ = remote.SetDeadline(time.Now().Add(200 * time.Millisecond))
	<-done
	return serverBytes, serverErr
}

func (s *Server) finishTunnel(seq uint64, egress string, client, remote net.Conn) {
	n, err := s.relay(egress, client, remote)
	if seq != 0 {
		s.ring.updateResult(seq, relayResult(n, err), 0)
	}
}

func (s *Server) handleClient(ctx context.Context, client net.Conn) {
	defer client.Close()
	_ = client.SetReadDeadline(time.Now().Add(15 * time.Second))
	br := bufio.NewReaderSize(client, 8192)
	first, err := br.Peek(1)
	if err != nil || len(first) == 0 {
		return
	}
	_ = client.SetReadDeadline(time.Time{})

	if first[0] == 0x05 {
		s.handleSOCKS5(ctx, client, br)
		return
	}
	s.handleHTTP(ctx, client, br)
}

func (s *Server) handleSOCKS5(ctx context.Context, client net.Conn, br *bufio.Reader) {
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(br, hdr); err != nil {
		return
	}
	nmethods := int(hdr[1])
	methods := make([]byte, nmethods)
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	hasNoAuth := false
	for _, m := range methods {
		if m == 0x00 {
			hasNoAuth = true
			break
		}
	}
	if !hasNoAuth {
		_, _ = client.Write([]byte{0x05, 0xFF})
		return
	}
	if _, err := client.Write([]byte{0x05, 0x00}); err != nil {
		return
	}

	reqHdr := make([]byte, 4)
	if _, err := io.ReadFull(br, reqHdr); err != nil {
		return
	}
	if reqHdr[0] != 0x05 || reqHdr[1] != 0x01 {
		_, _ = client.Write([]byte{0x05, 0x07, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	var host string
	switch reqHdr[3] {
	case 0x01:
		ipb := make([]byte, 4)
		if _, err := io.ReadFull(br, ipb); err != nil {
			return
		}
		host = net.IPv4(ipb[0], ipb[1], ipb[2], ipb[3]).String()
	case 0x03:
		dl, err := br.ReadByte()
		if err != nil {
			return
		}
		db := make([]byte, int(dl))
		if _, err := io.ReadFull(br, db); err != nil {
			return
		}
		host = string(db)
	default:
		_, _ = client.Write([]byte{0x05, 0x08, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(br, pb); err != nil {
		return
	}
	port := int(binary.BigEndian.Uint16(pb))

	remote, egress, seq, err := s.openRoutedConnection(ctx, "SOCKS5", host, port)
	if err != nil {
		rep := byte(0x05)
		if errors.Is(err, ErrCompanyNetworkUnavailable) {
			rep = 0x02 // connection not allowed by ruleset
		}
		_, _ = client.Write([]byte{0x05, rep, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	if _, err := client.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
		remote.Close()
		return
	}
	if br.Buffered() > 0 {
		peeked, _ := br.Peek(br.Buffered())
		client = &prefixedConn{Conn: client, prefix: peeked}
	}
	s.finishTunnel(seq, egress, client, remote)
}

func parseHostPort(authority string, defaultPort int) (string, int) {
	authority = strings.TrimSpace(authority)
	if h, pStr, err := net.SplitHostPort(authority); err == nil {
		if p, err2 := strconv.Atoi(pStr); err2 == nil {
			return h, p
		}
	}
	if strings.HasPrefix(authority, "[") && strings.HasSuffix(authority, "]") {
		return authority[1 : len(authority)-1], defaultPort
	}
	return authority, defaultPort
}

func (s *Server) handleHTTP(ctx context.Context, client net.Conn, br *bufio.Reader) {
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}

	if strings.EqualFold(req.Method, http.MethodConnect) {
		host, port := parseHostPort(req.Host, 443)
		remote, egress, seq, err := s.openRoutedConnection(ctx, "HTTPS", host, port)
		if err != nil {
			status := "502 Bad Gateway"
			if errors.Is(err, ErrCompanyNetworkUnavailable) {
				status = "503 Service Unavailable"
			}
			body := err.Error()
			_, _ = fmt.Fprintf(client, "HTTP/1.1 %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
				status, len(body), body)
			return
		}
		if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
			remote.Close()
			return
		}
		if br.Buffered() > 0 {
			peeked, _ := br.Peek(br.Buffered())
			client = &prefixedConn{Conn: client, prefix: peeked}
		}
		s.finishTunnel(seq, egress, client, remote)
		return
	}

	// Plain HTTP proxy request
	host := req.URL.Hostname()
	port := 80
	if pStr := req.URL.Port(); pStr != "" {
		if p, err := strconv.Atoi(pStr); err == nil {
			port = p
		}
	} else if req.URL.Scheme == "https" {
		port = 443
	} else if host == "" {
		host, port = parseHostPort(req.Host, 80)
	}
	if host == "" {
		_, _ = client.Write([]byte("HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n"))
		return
	}

	remote, egress, seq, err := s.openRoutedConnection(ctx, "HTTP", host, port)
	if err != nil {
		status := "502 Bad Gateway"
		if errors.Is(err, ErrCompanyNetworkUnavailable) {
			status = "503 Service Unavailable"
		}
		body := err.Error()
		_, _ = fmt.Fprintf(client, "HTTP/1.1 %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
			status, len(body), body)
		return
	}

	req.RequestURI = ""
	req.Header.Del("Proxy-Connection")
	req.Header.Del("Proxy-Authorization")
	req.Header.Set("Connection", "close")
	if err := req.Write(remote); err != nil {
		if seq != 0 {
			s.ring.updateResult(seq, classifyConnError(err), 0)
		}
		remote.Close()
		return
	}
	_ = remote.SetReadDeadline(time.Now().Add(20 * time.Second))
	resp, readErr := http.ReadResponse(bufio.NewReader(remote), req)
	_ = remote.SetReadDeadline(time.Time{})
	if readErr != nil {
		if seq != 0 {
			s.ring.updateResult(seq, classifyConnError(readErr), 0)
		}
		remote.Close()
		return
	}
	if seq != 0 {
		s.ring.updateResult(seq, fmt.Sprintf("HTTP %d", resp.StatusCode), resp.StatusCode)
	}
	_ = resp.Write(client)
	_ = resp.Body.Close()
	remote.Close()
	_ = egress
}

func (s *Server) watchInterfaces(ctx context.Context) {
	defer s.wg.Done()

	snap := func(a *winnet.AdapterInfo) string {
		if a == nil || !a.IsUp || a.IPv4 == "" {
			return "down"
		}
		return fmt.Sprintf("up|%d|%s|%s", a.IfIndex, a.IPv4, strings.Join(a.DNSServers, ","))
	}

	cfg := s.store.Get()
	cAdp, cSrc, _ := s.resolveCompanyAdapter(cfg)
	eAdp, eSrc, _ := s.resolveExternalAdapter(cfg)
	prevComp := snap(&cAdp) + "|" + cSrc
	prevExt := snap(&eAdp) + "|" + eSrc

	s.updateStatusSnapshot(cfg, &cAdp, cSrc, &eAdp, eSrc)

	lastReconnect := time.Time{}
	lastAdbCheck := time.Time{}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cfg = s.store.Get()
			cAdp, cSrc, _ = s.resolveCompanyAdapter(cfg)
			eAdp, eSrc, _ = s.resolveExternalAdapter(cfg)
			curComp := snap(&cAdp) + "|" + cSrc
			curExt := snap(&eAdp) + "|" + eSrc

			if curComp != prevComp {
				s.logf("[INFO] Company interface changed: %s -> %s", prevComp, curComp)
				s.dns.ClearScope("company")
				s.evictTunnels("company", "company interface changed")
				prevComp = curComp
			}
			if curExt != prevExt {
				s.logf("[INFO] External interface changed: %s -> %s", prevExt, curExt)
				s.dns.ClearScope("hotspot")
				s.evictTunnels("hotspot", "external interface changed")
				prevExt = curExt
			}

			if cfg.Egress.ExternalMode == "upstream_proxy" && cfg.Egress.AdbAutoForward {
				if time.Since(lastAdbCheck) >= 4*time.Second {
					lastAdbCheck = time.Now()
					s.SyncAdbForward(false)
				}
			} else {
				s.statusMu.Lock()
				s.adbStatus = nil
				s.statusMu.Unlock()
			}

			s.updateStatusSnapshot(cfg, &cAdp, cSrc, &eAdp, eSrc)

			// Auto-reconnect hotspot R only in wifi_hotspot mode when WLAN is truly disconnected
			if cfg.Egress.ExternalMode == "wifi_hotspot" &&
				cfg.Proxy.AutoReconnectHotspot &&
				!eAdp.IsUp &&
				time.Since(lastReconnect) >= time.Duration(cfg.Proxy.AutoReconnectIntervalSec)*time.Second {
				lastReconnect = time.Now()
				s.tryAutoReconnectHotspot(cfg)
			}
		}
	}
}

// SyncAdbForward checks the connected USB phone and ensures `adb forward` is active.
func (s *Server) SyncAdbForward(force bool) winnet.AdbStatus {
	s.adbMu.Lock()
	defer s.adbMu.Unlock()

	cfg := s.store.Get()
	st := winnet.EnsureAdbForward(cfg.Egress.AdbExePath, cfg.Egress.AdbLocalPort, cfg.Egress.AdbRemotePort, force)
	if st.Forwarded {
		if err := winnet.ProbeClash(st.LocalPort); err != nil {
			st.Forwarded = false
			st.Message = fmt.Sprintf("端口已转到手机，但 Clash 没有正常响应：%v。请确认手机 Clash 已打开并监听 %d。", err, st.RemotePort)
		}
	}

	s.statusMu.Lock()
	var prevMsg string
	var prevForwarded bool
	if s.adbStatus != nil {
		prevMsg = s.adbStatus.Message
		prevForwarded = s.adbStatus.Forwarded
	}
	cp := st
	s.adbStatus = &cp
	if cfg.Egress.ExternalMode == "upstream_proxy" && cfg.Egress.AdbAutoForward {
		if st.Forwarded {
			s.externalSource = fmt.Sprintf("上游代理: %s (ADB 已转发)", cfg.Egress.UpstreamProxyURL)
		} else {
			s.externalSource = "未连接"
		}
	}
	s.statusMu.Unlock()

	if st.Changed || st.Forwarded != prevForwarded || st.Message != prevMsg {
		s.logf("[INFO] ADB forward status: forwarded=%v device=%s msg=%s", st.Forwarded, st.DeviceID, st.Message)
		if st.Changed || (prevForwarded && !st.Forwarded) {
			s.evictTunnels("hotspot", "adb forward state changed")
		}
	}
	return st
}

func (s *Server) updateStatusSnapshot(cfg config.Config, cAdp *winnet.AdapterInfo, cSrc string, eAdp *winnet.AdapterInfo, eSrc string) {
	compText := "未连接"
	if cAdp != nil && cAdp.IsUp && cAdp.IPv4 != "" {
		compText = fmt.Sprintf("%s (%s)", cAdp.Alias, cAdp.IPv4)
	}
	extText := "未连接"
	if cfg.Egress.ExternalMode == "upstream_proxy" {
		if cfg.Egress.AdbAutoForward {
			s.statusMu.RLock()
			adbSt := s.adbStatus
			s.statusMu.RUnlock()
			if adbSt == nil || adbSt.Forwarded {
				extText = fmt.Sprintf("上游代理: %s (ADB 已转发)", cfg.Egress.UpstreamProxyURL)
			} else {
				extText = "未连接"
			}
		} else {
			extText = "上游代理: " + cfg.Egress.UpstreamProxyURL
		}
	} else if eAdp != nil && eAdp.IsUp && eAdp.IPv4 != "" {
		extText = fmt.Sprintf("%s (%s)", eAdp.Alias, eAdp.IPv4)
	}

	warn := ""
	if cfg.Egress.ExternalMode == "usb_tether" {
		warn = winnet.DetectMetricConflict(cAdp, eAdp)
	} else if cfg.Egress.ExternalMode == "upstream_proxy" {
		if usbUp, usbErr := winnet.FindUSBTetherAdapter(cfg.Egress.UsbAdapterAlias); usbErr == nil && usbUp != nil && usbUp.IsUp && usbUp.IPv4 != "" {
			warn = fmt.Sprintf("手机 USB 网络共享「%s」正在使用。请关掉 USB 网络共享，只保留 USB 调试。否则未从本程序启动的软件会走手机，公司内网会断开。", usbUp.Alias)
		}
	}

	s.statusMu.Lock()
	s.companySource = compText
	s.externalSource = extText
	s.metricWarning = warn
	s.statusMu.Unlock()
}

func (s *Server) tryAutoReconnectHotspot(cfg config.Config) {
	wlanAlias := cfg.Egress.WlanInterface
	if wlanAlias == "" {
		wlanAlias = "WLAN"
	}
	st := winnet.GetWlanStatus(wlanAlias)
	sl := strings.ToLower(st.State)
	if st.IsConnected || sl == "associating" || sl == "authenticating" || sl == "connecting" ||
		st.State == "正在连接" || st.State == "正在关联" || st.State == "正在验证" {
		return
	}
	hotspotSSID := cfg.Networks.Hotspot.SSID
	if hotspotSSID == "" {
		return
	}
	visible := winnet.GetVisibleSSIDs(wlanAlias)
	found := false
	for _, v := range visible {
		if v == hotspotSSID {
			found = true
			break
		}
	}
	if !found {
		return
	}
	profiles := cfg.Networks.Hotspot.Profiles
	if len(profiles) == 0 {
		profiles = []string{hotspotSSID}
	}
	for _, prof := range profiles {
		if ok, _ := winnet.ConnectWlanProfile(prof, wlanAlias); ok {
			s.logf("[INFO] Auto-reconnect hotspot triggered: profile=%s ssid=%s", prof, hotspotSSID)
			return
		}
	}
}
