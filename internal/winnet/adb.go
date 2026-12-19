package winnet

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows/registry"

	"netsplit/internal/config"
)

// AdbStatus describes the live status of ADB USB phone detection and port forwarding.
type AdbStatus struct {
	Available    bool   `json:"available"`
	AdbPath      string `json:"adb_path,omitempty"`
	DeviceCount  int    `json:"device_count"`
	Unauthorized int    `json:"unauthorized"`
	DeviceID     string `json:"device_id,omitempty"`
	Forwarded    bool   `json:"forwarded"`
	Changed      bool   `json:"changed,omitempty"`
	LocalPort    int    `json:"local_port"`
	RemotePort   int    `json:"remote_port"`
	Message      string `json:"message"`
}

func runAdbCommand(adbPath string, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, adbPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func readRegistryPath(root registry.Key, subkey string) string {
	k, err := registry.OpenKey(root, subkey, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	val, _, err := k.GetStringValue("Path")
	if err != nil {
		return ""
	}
	return val
}

func searchPathListForAdb(pathList string) string {
	for _, dir := range filepath.SplitList(pathList) {
		dir = strings.TrimSpace(strings.Trim(dir, `"`))
		if dir == "" {
			continue
		}
		dir = config.ExpandPath(dir)
		cand := filepath.Join(dir, "adb.exe")
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	return ""
}

// ResolveAdbPath finds adb.exe from explicit config, process PATH, live Windows registry PATH,
// or common Android platform-tools installation directories.
func ResolveAdbPath(configured string) string {
	if c := strings.TrimSpace(configured); c != "" {
		c = config.ExpandPath(c)
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
		if info, err := os.Stat(filepath.Join(c, "adb.exe")); err == nil && !info.IsDir() {
			return filepath.Join(c, "adb.exe")
		}
	}

	if p, err := exec.LookPath("adb.exe"); err == nil {
		return p
	}
	if p, err := exec.LookPath("adb"); err == nil {
		return p
	}

	// Read fresh user/system PATH from registry so a long-running tray process discovers newly added PATH entries.
	if p := searchPathListForAdb(readRegistryPath(registry.CURRENT_USER, `Environment`)); p != "" {
		return p
	}
	if p := searchPathListForAdb(readRegistryPath(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`)); p != "" {
		return p
	}

	candidates := []string{
		config.ExpandPath(`%LOCALAPPDATA%\Android\Sdk\platform-tools\adb.exe`),
		config.ExpandPath(`%USERPROFILE%\scoop\shims\adb.exe`),
		`C:\Scoop\shims\adb.exe`,
		`C:\platform-tools\adb.exe`,
		`D:\platform-tools\adb.exe`,
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append([]string{
			filepath.Join(exeDir, "platform-tools", "adb.exe"),
			filepath.Join(exeDir, "adb.exe"),
		}, candidates...)
	}
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	return ""
}

// ParseAdbDevices parses `adb devices` stdout into online device serials and unauthorized count.
func ParseAdbDevices(output string) (online []string, unauthorized int) {
	for _, raw := range strings.Split(output, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "*") || strings.HasPrefix(strings.ToLower(line), "list of devices") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[1] {
		case "device":
			online = append(online, fields[0])
		case "unauthorized":
			unauthorized++
		}
	}
	return online, unauthorized
}

// HasAdbForward checks whether `adb forward --list` already maps tcp:<localPort> -> tcp:<remotePort>
// for the given device (or any device when deviceID is empty).
func HasAdbForward(output string, deviceID string, localPort, remotePort int) bool {
	wantLocal := fmt.Sprintf("tcp:%d", localPort)
	wantRemote := fmt.Sprintf("tcp:%d", remotePort)
	for _, raw := range strings.Split(output, "\n") {
		fields := strings.Fields(strings.TrimSpace(raw))
		if len(fields) < 3 {
			continue
		}
		if deviceID != "" && fields[0] != deviceID {
			continue
		}
		if fields[1] == wantLocal && fields[2] == wantRemote {
			return true
		}
	}
	return false
}

// EnsureAdbForward checks for a connected USB-debugging phone and ensures `adb forward tcp:local tcp:remote`
// is active. When forceReconnect is true, any existing mapping on localPort is recreated.
func EnsureAdbForward(configuredPath string, localPort, remotePort int, forceReconnect bool) AdbStatus {
	if localPort <= 0 || localPort > 65535 {
		localPort = 7890
	}
	if remotePort <= 0 || remotePort > 65535 {
		remotePort = 7890
	}
	st := AdbStatus{
		LocalPort:  localPort,
		RemotePort: remotePort,
	}

	adbPath := ResolveAdbPath(configuredPath)
	if adbPath == "" {
		st.Message = "未找到 adb.exe，请将 platform-tools 加入 PATH"
		return st
	}
	st.Available = true
	st.AdbPath = adbPath

	devOut, err := runAdbCommand(adbPath, 4*time.Second, "devices")
	if err != nil && strings.TrimSpace(devOut) == "" {
		st.Message = fmt.Sprintf("adb 执行失败: %v", err)
		return st
	}

	online, unauth := ParseAdbDevices(devOut)
	st.DeviceCount = len(online)
	st.Unauthorized = unauth

	if len(online) == 0 {
		if unauth > 0 {
			st.Message = "已检测到手机，请在手机屏幕点击「允许 USB 调试」"
		} else {
			st.Message = "未检测到已连接 USB 调试的手机"
		}
		return st
	}

	deviceID := online[0]
	st.DeviceID = deviceID

	if !forceReconnect {
		listOut, err := runAdbCommand(adbPath, 3*time.Second, "-s", deviceID, "forward", "--list")
		if err == nil && HasAdbForward(listOut, deviceID, localPort, remotePort) {
			st.Forwarded = true
			st.Message = fmt.Sprintf("已转发 %s (tcp:%d → %d)", deviceID, localPort, remotePort)
			return st
		}
	} else {
		_, _ = runAdbCommand(adbPath, 3*time.Second, "-s", deviceID, "forward", "--remove", fmt.Sprintf("tcp:%d", localPort))
	}

	fwdOut, err := runAdbCommand(adbPath, 4*time.Second, "-s", deviceID, "forward",
		fmt.Sprintf("tcp:%d", localPort), fmt.Sprintf("tcp:%d", remotePort))
	if err != nil {
		msg := strings.TrimSpace(fwdOut)
		if msg == "" {
			msg = err.Error()
		}
		st.Message = fmt.Sprintf("ADB 端口转发失败: %s", msg)
		return st
	}

	st.Forwarded = true
	st.Changed = true
	st.Message = fmt.Sprintf("已自动转发 %s (tcp:%d → %d)", deviceID, localPort, remotePort)
	return st
}

// ProbeClash checks that the local forwarded port reaches a working phone proxy.
// The request is sent through Clash, so the phone fetches the probe URL.
func ProbeClash(localPort int) error {
	if localPort <= 0 || localPort > 65535 {
		return fmt.Errorf("本地端口无效: %d", localPort)
	}
	proxyURL, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", localPort))
	if err != nil {
		return err
	}
	client := &http.Client{
		Timeout: 4 * time.Second,
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get("http://www.gstatic.com/generate_204")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}
