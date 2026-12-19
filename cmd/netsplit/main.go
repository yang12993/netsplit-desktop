package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"netsplit/internal/api"
	"netsplit/internal/config"
	"netsplit/internal/launcher"
	"netsplit/internal/proxy"
	"netsplit/internal/tray"
	"netsplit/internal/ui"
	"netsplit/internal/winnet"
)

const mutexName = `Local\NetSplitDesktopSingleInstance`

var (
	user32                  = windows.NewLazySystemDLL("user32.dll")
	procFindWindowW         = user32.NewProc("FindWindowW")
	procShowWindow          = user32.NewProc("ShowWindow")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
)

func main() {
	ui.EnableHighDPI()

	flagUI := flag.Bool("ui", false, "Run WebView2 UI window subprocess")
	flagUIURL := flag.String("ui-url", "", "WebView2 target URL")
	flagMinimized := flag.Bool("minimized", false, "Start minimized in system tray")
	flagLaunchApp := flag.String("launch-app", "", "Ensure daemon & proxy are running, then launch app ID")
	flagConfig := flag.String("config", "", "Custom config.json path")
	flag.Parse()

	// 1. On-demand WebView2 UI child process (exits completely when closed -> frees WebView2 RAM)
	if *flagUI {
		if *flagUIURL == "" {
			os.Exit(1)
		}
		if err := ui.RunWindow(*flagUIURL); err != nil {
			launcher.ShowMessageBox("NetSplit UI 启动失败",
				fmt.Sprintf("无法初始化 Edge WebView2 窗口：%v\n请确认系统已安装 Microsoft Edge WebView2 Runtime。", err),
				0x10)
			os.Exit(1)
		}
		return
	}

	store, err := config.LoadStore(*flagConfig)
	if err != nil {
		launcher.ShowMessageBox("NetSplit 启动失败", fmt.Sprintf("加载配置失败：%v", err), 0x10)
		os.Exit(1)
	}

	exePath, err := os.Executable()
	if err != nil {
		exePath = os.Args[0]
	}

	// 2. Single-instance mutex check
	mNamePtr, _ := windows.UTF16PtrFromString(mutexName)
	hMutex, err := windows.CreateMutex(nil, false, mNamePtr)
	alreadyRunning := (err == windows.ERROR_ALREADY_EXISTS)
	if hMutex != 0 {
		defer windows.CloseHandle(hMutex)
	}

	if alreadyRunning {
		handleSecondaryInvocation(store, *flagLaunchApp, *flagMinimized)
		return
	}

	// 3. Primary Daemon Process
	proxySrv := proxy.NewServer(store)
	defer proxySrv.CloseLogger()

	cfg := store.Get()
	if cfg.UI.StartProxyOnLaunch || *flagLaunchApp != "" {
		if err := proxySrv.Start(); err != nil {
			launcher.ShowMessageBox("NetSplit 代理启动异常", err.Error(), 0x30)
		}
	}

	var uiMu sync.Mutex
	var uiCmd *exec.Cmd
	var trayInst *tray.Tray
	var apiSrv *api.Server

	openOrFocusUI := func() {
		uiMu.Lock()
		if uiCmd != nil && uiCmd.Process != nil {
			// Check if still alive; if so, bring window to front
			if focusExistingWindow("NetSplit — 双网智能分流助手") {
				uiMu.Unlock()
				return
			}
		}
		url := fmt.Sprintf("http://%s/?token=%s", apiSrv.Addr(), apiSrv.Token())
		cmd := exec.Command(exePath, "--ui", "--ui-url", url)
		cmd.Dir = filepath.Dir(exePath)
		if err := cmd.Start(); err != nil {
			uiMu.Unlock()
			launcher.ShowMessageBox("打开界面失败", err.Error(), 0x10)
			return
		}
		uiCmd = cmd
		uiMu.Unlock()

		_ = cmd.Wait()
		uiMu.Lock()
		if uiCmd == cmd {
			uiCmd = nil
		}
		uiMu.Unlock()
	}

	syncTray := func() {
		if trayInst == nil {
			return
		}
		st := proxySrv.Stats()
		state := tray.StateGray
		tip := "NetSplit — 代理已停止"
		if st.Running {
			extReady := st.ExternalSource != "" && st.ExternalSource != "未连接"
			if extReady {
				state = tray.StateGreen
				tip = fmt.Sprintf("NetSplit 运行中 (%s) · %s", st.ListenAddr, st.ExternalSource)
			} else {
				state = tray.StateOrange
				tip = fmt.Sprintf("NetSplit 运行中 (%s) · 等待外网连接", st.ListenAddr)
			}
		}
		if len([]rune(tip)) > 120 {
			tip = string([]rune(tip)[:120])
		}
		trayInst.Update(state, tip)
	}

	quitAll := func() {
		uiMu.Lock()
		if uiCmd != nil && uiCmd.Process != nil {
			_ = uiCmd.Process.Kill()
		}
		uiMu.Unlock()
		if apiSrv != nil {
			apiSrv.Stop()
		}
		proxySrv.Stop()
		if trayInst != nil {
			trayInst.Stop()
		}
	}

	apiSrv = api.New(store, proxySrv, exePath, openOrFocusUI, quitAll, syncTray)
	if err := apiSrv.Start(); err != nil {
		launcher.ShowMessageBox("NetSplit 本地服务失败", err.Error(), 0x10)
		os.Exit(1)
	}

	trayInst = tray.New(tray.Callbacks{
		OnOpenUI: openOrFocusUI,
		OnToggleWiFi: func() {
			res, err := winnet.ToggleWiFi(store.Get())
			if err != nil {
				launcher.ShowMessageBox("Wi-Fi 切换失败", err.Error(), 0x30)
			} else if res != nil {
				syncTray()
			}
		},
		OnToggleProxy: func() {
			if proxySrv.Stats().Running {
				proxySrv.Stop()
			} else if err := proxySrv.Start(); err != nil {
				launcher.ShowMessageBox("启动代理失败", err.Error(), 0x10)
			}
			syncTray()
		},
		OnLaunchApp: func(appID string) {
			launchByID(store, proxySrv, appID, syncTray)
		},
		OnCopyProxy: func() {
			script := launcher.ProxyEnvScript(store.Get())
			if err := tray.SetClipboardText(script); err != nil {
				launcher.ShowMessageBox("复制失败", err.Error(), 0x10)
				return
			}
			launcher.ShowMessageBox("已复制代理命令", "已复制到剪贴板。粘贴到当前 PowerShell 窗口后回车即可。\n这段命令只对这个窗口有效，代理地址是分流端口，不是手机 7890。", 0x40)
		},
		OnQuit: quitAll,
		GetSnapshot: func() (tray.State, string, bool, []config.CustomApp) {
			st := proxySrv.Stats()
			return tray.StateGreen, "", st.Running, store.Get().CustomApps
		},
	})

	// Keep tray state icon refreshed in background
	stopSync := make(chan struct{})
	go func() {
		t := time.NewTicker(2500 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stopSync:
				return
			case <-t.C:
				syncTray()
			}
		}
	}()

	if *flagLaunchApp != "" {
		go launchByID(store, proxySrv, *flagLaunchApp, syncTray)
	} else if !*flagMinimized {
		go func() {
			time.Sleep(150 * time.Millisecond)
			openOrFocusUI()
		}()
	}

	go func() {
		time.Sleep(300 * time.Millisecond)
		syncTray()
	}()

	if err := trayInst.Run(); err != nil {
		launcher.ShowMessageBox("托盘初始化失败", err.Error(), 0x10)
	}
	close(stopSync)
	quitAll()
}

func handleSecondaryInvocation(store *config.Store, launchAppID string, minimized bool) {
	info, err := api.ReadDaemonInfo(store.RuntimeDir())
	if err != nil || info.Addr == "" {
		return
	}
	client := &http.Client{Timeout: 5 * time.Second}
	if launchAppID != "" {
		body := fmt.Sprintf(`{"id":%q}`, launchAppID)
		req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://%s/api/apps/launch", info.Addr), strings.NewReader(body))
		req.Header.Set("X-NetSplit-Token", info.Token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return
	}
	if !minimized {
		req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://%s/api/show", info.Addr), nil)
		req.Header.Set("X-NetSplit-Token", info.Token)
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
	}
}

func focusExistingWindow(title string) bool {
	tPtr, _ := windows.UTF16PtrFromString(title)
	hwnd, _, _ := procFindWindowW.Call(0, uintptr(unsafe.Pointer(tPtr)))
	if hwnd == 0 {
		return false
	}
	const swRestore = 9
	_, _, _ = procShowWindow.Call(hwnd, swRestore)
	_, _, _ = procSetForegroundWindow.Call(hwnd)
	return true
}

func launchByID(store *config.Store, proxySrv *proxy.Server, appID string, syncTray func()) {
	if !proxySrv.Stats().Running {
		if err := proxySrv.Start(); err != nil {
			launcher.ShowMessageBox("启动代理失败", err.Error(), 0x10)
			return
		}
		if syncTray != nil {
			syncTray()
		}
	}
	cfg := store.Get()
	for _, app := range cfg.CustomApps {
		if strings.EqualFold(app.ID, appID) {
			if err := launcher.LaunchApp(app, cfg, true); err != nil {
				launcher.ShowMessageBox("启动失败", err.Error(), 0x10)
			}
			return
		}
	}
	launcher.ShowMessageBox("未找到应用", fmt.Sprintf("config.json 中未找到 ID 为 %q 的分流应用。", appID), 0x30)
}
