package launcher_test

import (
	"strings"
	"testing"

	"netsplit/internal/config"
	"netsplit/internal/launcher"
)

func TestBuildBypassLists(t *testing.T) {
	cfg := config.DefaultConfig()
	chromium, noProxy := launcher.BuildBypassLists(cfg)
	for _, want := range []string{"<local>", "*.corp.example.com", "*.feishu.cn", "*.feishuapp.cn"} {
		if !strings.Contains(chromium, want) {
			t.Fatalf("chromium bypass missing %q: %s", want, chromium)
		}
	}
	for _, want := range []string{".corp.example.com", ".feishu.cn", "10.0.0.0/8"} {
		if !strings.Contains(noProxy, want) {
			t.Fatalf("NO_PROXY missing %q: %s", want, noProxy)
		}
	}
}

func TestProxyEnvScriptUsesSplitProxy(t *testing.T) {
	cfg := config.DefaultConfig()
	script := launcher.ProxyEnvScript(cfg)
	for _, want := range []string{
		`$env:HTTP_PROXY = "http://127.0.0.1:17890"`,
		`$env:HTTPS_PROXY = "http://127.0.0.1:17890"`,
		`$env:ALL_PROXY = "socks5h://127.0.0.1:17890"`,
		".corp.example.com",
		".feishu.cn",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("script missing %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "127.0.0.1:7890") {
		t.Fatalf("script points at the phone port instead of the split proxy:\n%s", script)
	}
}
