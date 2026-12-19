package proxy_test

import (
	"bufio"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"netsplit/internal/config"
	"netsplit/internal/proxy"
	"netsplit/internal/winnet"
)

func TestRouteDecisionsAndDNSPacket(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Routing.HotspotDomains = append(cfg.Routing.HotspotDomains, "daily-cloudcode-pa.googleapis.com", "github.com")
	eng := proxy.NewRouteEngine(cfg)

	for _, target := range []string{
		"portal.corp.example.com",
		"gitlab.corp.example.com",
		"dc01.intranet.local",
		"git-internal",
		"10.10.5.38",
		"192.168.10.1",
		"tenant.feishu.cn",
		"app-demo.aedev.feishuapp.cn",
		"open.feishu.cn",
	} {
		d := eng.Decide(target)
		if d.Egress != "company" || !d.Strict {
			t.Fatalf("expected strict company for %q, got %+v", target, d)
		}
	}

	for _, target := range []string{"daily-cloudcode-pa.googleapis.com", "github.com", "www.gstatic.com"} {
		d := eng.Decide(target)
		if d.Egress != "hotspot" {
			t.Fatalf("expected hotspot for %q, got %+v", target, d)
		}
	}

	if d := eng.Decide("www.baidu.com"); d.Egress != "company" || d.Reason != "default-company" {
		t.Fatalf("expected default-company for baidu, got %+v", d)
	}

	// DNS query/response packet test
	pkt, err := proxy.BuildDNSQuery("example.com", 0x1234)
	if err != nil {
		t.Fatalf("BuildDNSQuery: %v", err)
	}
	resp := make([]byte, 0, len(pkt)+16)
	resp = append(resp, 0x12, 0x34, 0x81, 0x80, 0, 1, 0, 1, 0, 0, 0, 0)
	resp = append(resp, pkt[12:]...)
	resp = append(resp, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 93, 184, 216, 34)
	ips, ttl, tc, err := proxy.ParseDNSResponse(resp, 0x1234)
	if err != nil || tc || ttl != 60 || len(ips) != 1 || ips[0] != "93.184.216.34" {
		t.Fatalf("ParseDNSResponse unexpected: ips=%v ttl=%d tc=%v err=%v", ips, ttl, tc, err)
	}
}

func TestLiveDualEgressAndStrictIsolation(t *testing.T) {
	srcCfgPath := filepath.Join("..", "..", "config.json")
	origStore, err := config.LoadStore(srcCfgPath)
	if err != nil {
		t.Fatalf("LoadStore: %v", err)
	}
	cfg := origStore.Get()
	if cfg.Egress.ExternalMode != "wifi_hotspot" {
		t.Skip("live WLAN egress test only applies to wifi_hotspot mode")
	}
	cfg.Proxy.RequireHotspotSSID = false // allow live test on any active WLAN SSID

	tmpCfgPath := filepath.Join(t.TempDir(), "config.json")
	st, err := config.LoadStore(tmpCfgPath)
	if err != nil {
		t.Fatalf("LoadStore temp: %v", err)
	}
	if err := st.Save(cfg); err != nil {
		t.Fatalf("Save temp: %v", err)
	}

	wlan, _ := winnet.GetAdapterByAlias(cfg.Egress.WlanInterface)
	eth, _ := winnet.GetAdapterByAlias(cfg.Egress.CompanyEthernetAlias)
	if wlan == nil || !wlan.IsUp || wlan.IPv4 == "" {
		t.Skip("WLAN hotspot not connected; skipping live proxy test")
	}

	srv := proxy.NewServer(st)
	defer srv.CloseLogger()
	if err := srv.StartOnAddr("127.0.0.1:17899"); err != nil {
		t.Fatalf("StartOnAddr: %v", err)
	}
	defer srv.Stop()

	// 1. HTTPS CONNECT via WLAN hotspot -> gstatic 204
	checkGstaticHTTPS := func(proxyAddr string) {
		c, err := net.DialTimeout("tcp", proxyAddr, 8*time.Second)
		if err != nil {
			t.Fatalf("dial proxy: %v", err)
		}
		defer c.Close()
		_, _ = fmt.Fprintf(c, "CONNECT www.gstatic.com:443 HTTP/1.1\r\nHost: www.gstatic.com:443\r\n\r\n")
		br := bufio.NewReader(c)
		line, err := br.ReadString('\n')
		if err != nil || !strings.Contains(line, "200") {
			t.Fatalf("CONNECT gstatic failed: line=%q err=%v", line, err)
		}
		for {
			l, _ := br.ReadString('\n')
			if l == "\r\n" || l == "\n" || l == "" {
				break
			}
		}
		tc := tls.Client(c, &tls.Config{ServerName: "www.gstatic.com"})
		defer tc.Close()
		_, _ = fmt.Fprintf(tc, "GET /generate_204 HTTP/1.1\r\nHost: www.gstatic.com\r\nConnection: close\r\n\r\n")
		respBytes, _ := io.ReadAll(tc)
		if !strings.Contains(string(respBytes), "204 No Content") {
			t.Fatalf("expected 204 No Content from gstatic, got: %s", string(respBytes))
		}
	}
	checkGstaticHTTPS("127.0.0.1:17899")

	// 2. SOCKS5 via WLAN hotspot -> gstatic 204
	s5, err := net.DialTimeout("tcp", "127.0.0.1:17899", 8*time.Second)
	if err != nil {
		t.Fatalf("dial socks5: %v", err)
	}
	_, _ = s5.Write([]byte{0x05, 0x01, 0x00})
	greet := make([]byte, 2)
	_, _ = io.ReadFull(s5, greet)
	if greet[0] != 0x05 || greet[1] != 0x00 {
		t.Fatalf("socks5 greet failed: %v", greet)
	}
	dom := "www.gstatic.com"
	req := append([]byte{0x05, 0x01, 0x00, 0x03, byte(len(dom))}, dom...)
	portB := make([]byte, 2)
	binary.BigEndian.PutUint16(portB, 443)
	req = append(req, portB...)
	_, _ = s5.Write(req)
	rep := make([]byte, 10)
	_, _ = io.ReadFull(s5, rep)
	if rep[1] != 0x00 {
		t.Fatalf("socks5 connect failed: rep=%v", rep)
	}
	s5tc := tls.Client(s5, &tls.Config{ServerName: "www.gstatic.com"})
	_, _ = fmt.Fprintf(s5tc, "GET /generate_204 HTTP/1.1\r\nHost: www.gstatic.com\r\nConnection: close\r\n\r\n")
	s5Resp, _ := io.ReadAll(s5tc)
	_ = s5tc.Close()
	if !strings.Contains(string(s5Resp), "204 No Content") {
		t.Fatalf("expected 204 via SOCKS5, got: %s", string(s5Resp))
	}

	// 3. If Ethernet is up, verify live Feishu egress over Ethernet
	if eth != nil && eth.IsUp && eth.IPv4 != "" {
		for _, target := range []string{"open.feishu.cn:443"} {
			c, err := net.DialTimeout("tcp", "127.0.0.1:17899", 8*time.Second)
			if err != nil {
				t.Fatalf("dial proxy for %s: %v", target, err)
			}
			_, _ = fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
			br := bufio.NewReader(c)
			line, err := br.ReadString('\n')
			_ = c.Close()
			if err != nil || !strings.Contains(line, "200") {
				t.Fatalf("company CONNECT %s failed: line=%q err=%v", target, line, err)
			}
		}
	}

	// Verify RingBuffer events were captured
	events, seq, _ := srv.EventsSince(0, 0)
	if seq == 0 || len(events) < 2 {
		t.Fatalf("expected captured RouteEvents, got seq=%d len=%d", seq, len(events))
	}
	srv.Stop()

	// 4. Strict isolation when Ethernet is simulated disconnected
	isoStore, _ := config.LoadStore(filepath.Join(t.TempDir(), "config.json"))
	isoCfg := cfg
	isoCfg.Egress.CompanyEthernetAlias = "__SIMULATED_UNPLUGGED_ETH__"
	_ = isoStore.Save(isoCfg)

	isoSrv := proxy.NewServer(isoStore)
	defer isoSrv.CloseLogger()
	if err := isoSrv.StartOnAddr("127.0.0.1:17898"); err != nil {
		t.Fatalf("StartOnAddr iso: %v", err)
	}
	defer isoSrv.Stop()

	for _, blocked := range []string{"portal.corp.example.com:443", "open.feishu.cn:443"} {
		c, err := net.DialTimeout("tcp", "127.0.0.1:17898", 5*time.Second)
		if err != nil {
			t.Fatalf("dial iso: %v", err)
		}
		_, _ = fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", blocked, blocked)
		line, _ := bufio.NewReader(c).ReadString('\n')
		_ = c.Close()
		if !strings.Contains(line, "503") {
			t.Fatalf("expected 503 strict block for %s, got %q", blocked, line)
		}
	}
	// Hotspot whitelist STILL works when Ethernet is down
	checkGstaticHTTPS("127.0.0.1:17898")
}

func TestUpstreamProxyCascadingMode(t *testing.T) {
	// Mock HTTP upstream proxy that records CONNECT target and replies 200 + echoes back
	upLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upLn.Close()

	targetEcho := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("via-upstream-ok"))
	}))
	defer targetEcho.Close()
	echoAddr := strings.TrimPrefix(targetEcho.URL, "http://")

	go func() {
		for {
			c, err := upLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != http.MethodConnect {
					return
				}
				// Forward to local echo server to prove upstream tunnel works end-to-end
				dst, err := net.Dial("tcp", echoAddr)
				if err != nil {
					_, _ = conn.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
					return
				}
				defer dst.Close()
				_, _ = conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
				go io.Copy(dst, br)
				_, _ = io.Copy(conn, dst)
			}(c)
		}
	}()

	tmpCfg := filepath.Join(t.TempDir(), "config.json")
	st, _ := config.LoadStore(tmpCfg)
	cfg := config.DefaultConfig()
	cfg.Egress.ExternalMode = "upstream_proxy"
	cfg.Egress.UpstreamProxyURL = "http://" + upLn.Addr().String()
	cfg.Routing.HotspotDomains = []string{"upstream-test.google.com"}
	_ = st.Save(cfg)

	srv := proxy.NewServer(st)
	defer srv.CloseLogger()
	if err := srv.StartOnAddr("127.0.0.1:17897"); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	c, err := net.DialTimeout("tcp", "127.0.0.1:17897", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = fmt.Fprintf(c, "CONNECT upstream-test.google.com:443 HTTP/1.1\r\nHost: upstream-test.google.com:443\r\n\r\n")
	br := bufio.NewReader(c)
	line, _ := br.ReadString('\n')
	if !strings.Contains(line, "200") {
		t.Fatalf("expected 200 CONNECT via upstream, got %q", line)
	}
	for {
		l, _ := br.ReadString('\n')
		if l == "\r\n" || l == "\n" || l == "" {
			break
		}
	}
	_, _ = fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: upstream-test.google.com\r\nConnection: close\r\n\r\n")
	resp, _ := io.ReadAll(br)
	if !strings.Contains(string(resp), "via-upstream-ok") {
		t.Fatalf("expected via-upstream-ok, got %s", string(resp))
	}
}
