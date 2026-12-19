package launcher

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"netsplit/internal/config"
)

var (
	user32           = windows.NewLazySystemDLL("user32.dll")
	procMessageBoxW  = user32.NewProc("MessageBoxW")
	comdlg32         = windows.NewLazySystemDLL("comdlg32.dll")
	procGetOpenFileW = comdlg32.NewProc("GetOpenFileNameW")
)

const (
	mbOK          = 0x00000000
	mbYesNo       = 0x00000004
	mbIconError   = 0x00000010
	mbIconWarning = 0x00000030
	mbTopmost     = 0x00040000
	idYes         = 6

	ofnPathMustExist = 0x00000800
	ofnFileMustExist = 0x00001000
	ofnNoChangeDir   = 0x00000008
)

type openFileName struct {
	lStructSize       uint32
	hwndOwner         uintptr
	hInstance         uintptr
	lpstrFilter       *uint16
	lpstrCustomFilter *uint16
	nMaxCustFilter    uint32
	nFilterIndex      uint32
	lpstrFile         *uint16
	nMaxFile          uint32
	lpstrFileTitle    *uint16
	nMaxFileTitle     uint32
	lpstrInitialDir   *uint16
	lpstrTitle        *uint16
	flags             uint32
	nFileOffset       uint16
	nFileExtension    uint16
	lpstrDefExt       *uint16
	lCustData         uintptr
	lpfnHook          uintptr
	lpTemplateName    *uint16
	pvReserved        uintptr
	dwReserved        uint32
	flagsEx           uint32
}

func ShowMessageBox(title, text string, flags uint32) int {
	t, _ := windows.UTF16PtrFromString(title)
	m, _ := windows.UTF16PtrFromString(text)
	r, _, _ := procMessageBoxW.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), uintptr(flags|mbTopmost))
	return int(r)
}

func BrowseExeFile() (string, error) {
	buf := make([]uint16, 1024)
	filter := "可执行程序 (*.exe)\x00*.exe\x00所有文件 (*.*)\x00*.*\x00\x00"
	filterU16 := utf16WithNulls(filter)
	titleU16, _ := windows.UTF16PtrFromString("选择要分流启动的程序 (.exe)")
	initDir, _ := windows.UTF16PtrFromString(`C:\Program Files`)

	ofn := openFileName{
		lStructSize:     uint32(unsafe.Sizeof(openFileName{})),
		lpstrFilter:     &filterU16[0],
		nFilterIndex:    1,
		lpstrFile:       &buf[0],
		nMaxFile:        uint32(len(buf)),
		lpstrInitialDir: initDir,
		lpstrTitle:      titleU16,
		flags:           ofnPathMustExist | ofnFileMustExist | ofnNoChangeDir,
	}
	ret, _, _ := procGetOpenFileW.Call(uintptr(unsafe.Pointer(&ofn)))
	if ret == 0 {
		return "", nil // cancelled
	}
	return windows.UTF16ToString(buf), nil
}

func utf16WithNulls(s string) []uint16 {
	out := make([]uint16, 0, len(s)+1)
	for _, r := range s {
		out = append(out, uint16(r))
	}
	return out
}

func BuildBypassLists(cfg config.Config) (string, string) {
	chromium := []string{"<local>", "localhost", "127.0.0.1", "::1", "10.*", "172.16.*", "192.168.*"}
	noProxy := []string{"localhost", "127.0.0.1", "::1", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"}

	seenC := map[string]struct{}{}
	for _, x := range chromium {
		seenC[x] = struct{}{}
	}
	seenN := map[string]struct{}{}
	for _, x := range noProxy {
		seenN[x] = struct{}{}
	}

	for _, raw := range cfg.Routing.StrictCompanyDomains {
		dom := config.ExtractDomain(raw)
		if dom == "" {
			continue
		}
		cp := "*." + dom
		if _, ok := seenC[cp]; !ok {
			seenC[cp] = struct{}{}
			chromium = append(chromium, cp)
		}
		np := "." + dom
		if _, ok := seenN[np]; !ok {
			seenN[np] = struct{}{}
			noProxy = append(noProxy, np)
		}
	}
	return strings.Join(chromium, ";"), strings.Join(noProxy, ",")
}

// ProxyEnvScript returns PowerShell commands that point the current terminal at the split proxy.
func ProxyEnvScript(cfg config.Config) string {
	host := strings.TrimSpace(cfg.Proxy.Host)
	if host == "" {
		host = "127.0.0.1"
	}
	port := cfg.Proxy.Port
	if port <= 0 {
		port = 17890
	}
	proxyURL := fmt.Sprintf("http://%s:%d", host, port)
	socksURL := fmt.Sprintf("socks5h://%s:%d", host, port)
	_, noProxy := BuildBypassLists(cfg)
	lines := []string{
		`$env:HTTP_PROXY = "` + proxyURL + `"`,
		`$env:HTTPS_PROXY = "` + proxyURL + `"`,
		`$env:ALL_PROXY = "` + socksURL + `"`,
		`$env:http_proxy = $env:HTTP_PROXY`,
		`$env:https_proxy = $env:HTTPS_PROXY`,
		`$env:all_proxy = $env:ALL_PROXY`,
		`$env:NO_PROXY = "` + noProxy + `"`,
		`$env:no_proxy = $env:NO_PROXY`,
	}
	return strings.Join(lines, "\r\n")
}

func splitExtraArgs(raw string) []string {
	var args []string
	var cur strings.Builder
	inQuote := false
	for _, r := range raw {
		switch r {
		case '"':
			inQuote = !inQuote
		case ' ', '\t':
			if inQuote {
				cur.WriteRune(r)
			} else if cur.Len() > 0 {
				args = append(args, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		args = append(args, cur.String())
	}
	return args
}

func singleInstanceApp(app config.CustomApp, exePath string) (label, image string, extras []string) {
	base := strings.ToLower(filepath.Base(exePath))
	switch {
	case strings.EqualFold(app.ID, "antigravity") || base == "antigravity.exe":
		return "Antigravity", "Antigravity.exe", []string{"language_server.exe"}
	case strings.EqualFold(app.ID, "cursor") || base == "cursor.exe":
		return "Cursor", "Cursor.exe", nil
	default:
		return "", "", nil
	}
}

func findUnproxiedProcess(image, proxyURL string) bool {
	ps := `Get-CimInstance Win32_Process -Filter "Name='` + image + `'" | Select-Object ProcessId, CommandLine | ConvertTo-Json -Compress`
	cmd := exec.Command("powershell", "-NoProfile", "-WindowStyle", "Hidden", "-Command", ps)
	cmd.SysProcAttr = &windows.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	raw := strings.TrimSpace(string(out))
	if raw == "" {
		return false
	}
	type procItem struct {
		ProcessID   int    `json:"ProcessId"`
		CommandLine string `json:"CommandLine"`
	}
	var items []procItem
	if strings.HasPrefix(raw, "[") {
		_ = json.Unmarshal([]byte(raw), &items)
	} else {
		var single procItem
		if json.Unmarshal([]byte(raw), &single) == nil {
			items = []procItem{single}
		}
	}
	lowProxy := strings.ToLower(proxyURL)
	for _, it := range items {
		if it.ProcessID == 0 || strings.Contains(it.CommandLine, "--type=") {
			continue
		}
		if !strings.Contains(strings.ToLower(it.CommandLine), lowProxy) {
			return true
		}
	}
	return false
}

func LaunchApp(app config.CustomApp, cfg config.Config, interactive bool) error {
	exePath := config.ExpandPath(app.ExePath)
	if exePath == "" {
		return fmt.Errorf("应用 %q 的程序路径为空", app.Name)
	}
	if _, err := os.Stat(exePath); err != nil {
		msg := fmt.Sprintf("未找到可执行文件：\n%s", exePath)
		if interactive {
			ShowMessageBox(app.Name, msg, mbOK|mbIconError)
		}
		return fmt.Errorf("%s", msg)
	}

	proxyHost := cfg.Proxy.Host
	if proxyHost == "" {
		proxyHost = "127.0.0.1"
	}
	proxyURL := fmt.Sprintf("http://%s:%d", proxyHost, cfg.Proxy.Port)
	socksURL := fmt.Sprintf("socks5h://%s:%d", proxyHost, cfg.Proxy.Port)
	bypassChromium, noProxy := BuildBypassLists(cfg)

	chromeDefaultProfile := (strings.EqualFold(app.ID, "chrome") || strings.EqualFold(filepath.Base(exePath), "chrome.exe")) && !app.IsolatedProfile
	if chromeDefaultProfile && findUnproxiedProcess("chrome.exe", proxyURL) {
		ans := ShowMessageBox(
			app.Name,
			"检测到当前已有【未走分流代理】的 Chrome 正在运行。\n"+
				"关闭独立配置后，Chrome 会复用已打开的窗口，代理参数不会生效。\n\n"+
				"点击【是】：关闭现有 Chrome，再用当前用户配置以分流模式打开；\n"+
				"点击【否】：取消启动。",
			mbYesNo|mbIconWarning,
		)
		if ans != idYes {
			return nil
		}
		k := exec.Command("taskkill", "/IM", "chrome.exe", "/F")
		k.SysProcAttr = &windows.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
		_ = k.Run()
		time.Sleep(1200 * time.Millisecond)
	}

	if label, image, extras := singleInstanceApp(app, exePath); image != "" && findUnproxiedProcess(image, proxyURL) {
		ans := ShowMessageBox(
			app.Name,
			"检测到当前已有【未走分流代理】的 "+label+" 正在运行。\n"+
				"因为 "+label+" 是单实例进程，直接打开会复用旧进程导致代理不生效。\n\n"+
				"点击【是】：立即关闭旧 "+label+" 并以分流模式重启；\n"+
				"点击【否】：取消启动。",
			mbYesNo|mbIconWarning,
		)
		if ans != idYes {
			return nil
		}
		for _, img := range append([]string{image}, extras...) {
			k := exec.Command("taskkill", "/IM", img, "/F")
			k.SysProcAttr = &windows.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
			_ = k.Run()
		}
		time.Sleep(1200 * time.Millisecond)
	}

	var args []string
	if app.IsolatedProfile {
		localAppData := os.Getenv("LOCALAPPDATA")
		if localAppData == "" {
			localAppData = filepath.Dir(exePath)
		}
		safeID := strings.Map(func(r rune) rune {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
				return r
			}
			return '_'
		}, app.ID)
		if safeID == "" {
			safeID = "default"
		}
		profDir := filepath.Join(localAppData, "NetSplitProfiles", safeID)
		_ = os.MkdirAll(profDir, 0o755)
		args = append(args, "--user-data-dir="+profDir)
	}

	mode := strings.ToLower(strings.TrimSpace(app.Mode))
	if mode == "" {
		mode = "both"
	}
	if mode == "chromium" || mode == "both" {
		args = append(args,
			"--proxy-server="+proxyURL,
			"--proxy-bypass-list="+bypassChromium,
			"--disable-quic",
		)
	}
	if strings.TrimSpace(app.ExtraArgs) != "" {
		args = append(args, splitExtraArgs(app.ExtraArgs)...)
	}

	cmd := exec.Command(exePath, args...)
	cmd.Dir = filepath.Dir(exePath)
	if mode == "env" {
		// NetSplit itself has no console. A new console keeps the proxy environment
		// on the shell. wt.exe is only an alias and hands off to an existing
		// Windows Terminal, which drops that environment.
		cmd.SysProcAttr = &windows.SysProcAttr{CreationFlags: windows.CREATE_NEW_CONSOLE}
	}
	if mode == "env" || mode == "both" {
		env := os.Environ()
		env = setEnvKV(env, "HTTP_PROXY", proxyURL)
		env = setEnvKV(env, "HTTPS_PROXY", proxyURL)
		env = setEnvKV(env, "ALL_PROXY", socksURL)
		env = setEnvKV(env, "NO_PROXY", noProxy)
		env = setEnvKV(env, "http_proxy", proxyURL)
		env = setEnvKV(env, "https_proxy", proxyURL)
		env = setEnvKV(env, "all_proxy", socksURL)
		env = setEnvKV(env, "no_proxy", noProxy)
		cmd.Env = env
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动 %s 失败: %w", app.Name, err)
	}
	return nil
}

func setEnvKV(env []string, key, val string) []string {
	prefix := key + "="
	for i, kv := range env {
		if len(kv) >= len(prefix) && strings.EqualFold(kv[:len(prefix)], prefix) {
			env[i] = prefix + val
			return env
		}
	}
	return append(env, prefix+val)
}

func escapePS(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

func CreateShortcut(lnkPath, targetPath, args, workingDir, iconPath, description string) error {
	if err := os.MkdirAll(filepath.Dir(lnkPath), 0o755); err != nil {
		return err
	}
	if iconPath == "" {
		iconPath = targetPath
	}
	ps := fmt.Sprintf(
		"$w = New-Object -ComObject WScript.Shell; "+
			"$s = $w.CreateShortcut('%s'); "+
			"$s.TargetPath = '%s'; "+
			"$s.Arguments = '%s'; "+
			"$s.WorkingDirectory = '%s'; "+
			"$s.IconLocation = '%s,0'; "+
			"$s.Description = '%s'; "+
			"$s.Save()",
		escapePS(lnkPath),
		escapePS(targetPath),
		escapePS(args),
		escapePS(workingDir),
		escapePS(iconPath),
		escapePS(description),
	)
	cmd := exec.Command("powershell", "-NoProfile", "-WindowStyle", "Hidden", "-Command", ps)
	cmd.SysProcAttr = &windows.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("创建快捷方式失败: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func DesktopDir() string {
	ps := `[Environment]::GetFolderPath('Desktop')`
	cmd := exec.Command("powershell", "-NoProfile", "-WindowStyle", "Hidden", "-Command", ps)
	cmd.SysProcAttr = &windows.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	out, err := cmd.Output()
	if err == nil {
		p := strings.TrimSpace(string(out))
		if p != "" {
			if _, statErr := os.Stat(p); statErr == nil {
				return p
			}
		}
	}
	up := os.Getenv("USERPROFILE")
	if up != "" {
		cand := filepath.Join(up, "Desktop")
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return "."
}

func StartupShortcutPath() string {
	appData := os.Getenv("APPDATA")
	if appData == "" {
		return ""
	}
	return filepath.Join(appData, "Microsoft", "Windows", "Start Menu", "Programs", "Startup", "NetSplit.lnk")
}

func IsAutoStartEnabled() bool {
	p := StartupShortcutPath()
	if p == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

func SetAutoStart(enabled bool, exePath string) error {
	p := StartupShortcutPath()
	if p == "" {
		return fmt.Errorf("无法定位开机启动目录")
	}
	if !enabled {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return CreateShortcut(p, exePath, "--minimized", filepath.Dir(exePath), exePath, "NetSplit 双网分流助手")
}
