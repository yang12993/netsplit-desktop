const params = new URLSearchParams(window.location.search);
const API_TOKEN = params.get("token") || "";

let currentConfig = null;
let currentAdapters = [];
let logSeq = 0;
let logRev = 0;
let allLogs = [];
let logFilter = "all";
let currentExternalMode = "wifi_hotspot";
let pollTimer = null;

async function api(path, options = {}) {
  const headers = Object.assign(
    { "X-NetSplit-Token": API_TOKEN },
    options.body ? { "Content-Type": "application/json" } : {},
    options.headers || {}
  );
  const res = await fetch(path, Object.assign({}, options, { headers }));
  const data = await res.json();
  if (!res.ok || data.ok === false) {
    throw new Error(data.error || `请求失败 (${res.status})`);
  }
  return data;
}

function toast(msg, type = "") {
  const el = document.createElement("div");
  el.className = `toast ${type}`;
  el.textContent = msg;
  document.getElementById("toast-container").appendChild(el);
  setTimeout(() => el.remove(), 3200);
}

function esc(s) {
  return String(s ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;");
}

// ============================================
// Navigation (Floating Capsule Sidebar)
// ============================================
document.querySelectorAll(".side-nav .nav-item[data-tab]").forEach((btn) => {
  btn.addEventListener("click", () => {
    document.querySelectorAll(".side-nav .nav-item[data-tab]").forEach((b) => b.classList.remove("active"));
    document.querySelectorAll(".tab-panel").forEach((p) => p.classList.remove("active"));
    btn.classList.add("active");
    document.getElementById(`tab-${btn.dataset.tab}`).classList.add("active");
  });
});

// ============================================
// Appearance: 3-state Theme + Cockpit Color Packs + Win11 Titlebar
// ============================================
const systemDarkQuery = window.matchMedia ? window.matchMedia("(prefers-color-scheme: dark)") : null;
let selectedThemeMode = "system";
let selectedThemeColor = "default";

function resolveIsDark(mode) {
  if (mode === "dark") return true;
  if (mode === "light") return false;
  return systemDarkQuery ? systemDarkQuery.matches : true;
}

function applyAppearance(themeMode, themeColor) {
  selectedThemeMode = ["system", "light", "dark"].includes(themeMode) ? themeMode : "system";
  selectedThemeColor = ["default", "nord", "tokyo-night", "catppuccin", "gruvbox", "everforest"].includes(themeColor)
    ? themeColor
    : "default";

  const isDark = resolveIsDark(selectedThemeMode);
  const root = document.documentElement;
  root.setAttribute("data-theme", isDark ? "dark" : "light");
  if (selectedThemeColor === "default") {
    root.removeAttribute("data-theme-color");
  } else {
    root.setAttribute("data-theme-color", selectedThemeColor);
  }

  document.querySelectorAll("#theme-mode-seg .theme-mode-btn").forEach((b) => {
    b.classList.toggle("active", b.dataset.themeVal === selectedThemeMode);
  });
  document.querySelectorAll("#theme-color-grid .color-pack-btn").forEach((b) => {
    b.classList.toggle("active", b.dataset.colorVal === selectedThemeColor);
  });

  if (typeof window.netsplitSetDarkTitlebar === "function") {
    window.netsplitSetDarkTitlebar(isDark).catch(() => {});
  }
}

if (systemDarkQuery && systemDarkQuery.addEventListener) {
  systemDarkQuery.addEventListener("change", () => {
    if (selectedThemeMode === "system") {
      applyAppearance("system", selectedThemeColor);
    }
  });
}

async function persistAppearance(themeMode, themeColor) {
  applyAppearance(themeMode, themeColor);
  if (!currentConfig) return;
  currentConfig.ui = Object.assign({}, currentConfig.ui || {}, {
    theme: selectedThemeMode,
    theme_color: selectedThemeColor,
  });
  try {
    await api("/api/config", { method: "POST", body: JSON.stringify({ ui: currentConfig.ui }) });
  } catch (e) {
    toast(e.message, "error");
  }
}

const appearancePopover = document.getElementById("appearance-popover");
const appearanceBtn = document.getElementById("btn-appearance-toggle");

appearanceBtn.addEventListener("click", (ev) => {
  ev.stopPropagation();
  appearancePopover.classList.toggle("hidden");
});

appearancePopover.addEventListener("click", (ev) => {
  ev.stopPropagation();
});

document.addEventListener("click", () => {
  appearancePopover.classList.add("hidden");
});

document.addEventListener("keydown", (ev) => {
  if (ev.key === "Escape") {
    appearancePopover.classList.add("hidden");
  }
});

document.querySelectorAll("#theme-mode-seg .theme-mode-btn").forEach((btn) => {
  btn.addEventListener("click", () => persistAppearance(btn.dataset.themeVal, selectedThemeColor));
});

document.querySelectorAll("#theme-color-grid .color-pack-btn").forEach((btn) => {
  btn.addEventListener("click", () => persistAppearance(selectedThemeMode, btn.dataset.colorVal));
});

// ============================================
// Segmented Control for External Mode
// ============================================
function setExternalModeUI(mode) {
  currentExternalMode = mode || "wifi_hotspot";
  document.querySelectorAll("#external-mode-seg button").forEach((b) => {
    b.classList.toggle("active", b.dataset.mode === currentExternalMode);
  });
  document.getElementById("ext-opt-wifi").classList.toggle("hidden", currentExternalMode !== "wifi_hotspot");
  document.getElementById("ext-opt-usb").classList.toggle("hidden", currentExternalMode !== "usb_tether");
  document.getElementById("ext-opt-upstream").classList.toggle("hidden", currentExternalMode !== "upstream_proxy");
}

document.querySelectorAll("#external-mode-seg button").forEach((btn) => {
  btn.addEventListener("click", () => setExternalModeUI(btn.dataset.mode));
});

// ============================================
// Refresh Status & Adapters
// ============================================
let configPopulated = false;

async function refreshStatus() {
  try {
    const data = await api("/api/status");
    const st = data.stats;
    const wlan = data.wlan;
    currentAdapters = data.adapters || [];

    if (!currentConfig) {
      currentConfig = data.config;
      applyAppearance(currentConfig.ui?.theme || "system", currentConfig.ui?.theme_color || "default");
    }

    const dot = document.getElementById("sidebar-dot");
    const sidebarTip = document.getElementById("sidebar-proxy-tooltip");
    const headerProxyPill = document.getElementById("header-proxy-pill");
    const headerStatusPill = document.getElementById("header-status-pill");
    const btnProxy = document.getElementById("btn-proxy-toggle");

    const listenAddr = st.listen_addr || `${data.config.proxy.host}:${data.config.proxy.port}`;
    headerProxyPill.textContent = listenAddr;

    if (st.running) {
      const extUp = st.external_source && st.external_source !== "未连接";
      dot.className = "dot " + (extUp ? "green" : "orange");
      sidebarTip.textContent = extUp
        ? `分流代理运行中 · ${listenAddr}（点击停止）`
        : `运行中(外网未连) · ${listenAddr}（点击停止）`;
      headerStatusPill.textContent = extUp ? "分流运行中" : "等待外网";
      headerStatusPill.className = "pill " + (extUp ? "pill-success" : "pill-warning");
      btnProxy.textContent = "停止分流代理";
      btnProxy.className = "btn btn-danger";
    } else {
      dot.className = "dot gray";
      sidebarTip.textContent = `分流代理已停止 · ${listenAddr}（点击启动）`;
      headerStatusPill.textContent = "代理已停止";
      headerStatusPill.className = "pill pill-secondary";
      btnProxy.textContent = "启动分流代理";
      btnProxy.className = "btn btn-primary";
    }

    // Stats
    document.getElementById("stat-hotspot").textContent = st.total_hotspot;
    document.getElementById("stat-company").textContent = st.total_company;
    document.getElementById("stat-blocked").textContent = st.total_blocked;
    document.getElementById("stat-active-hotspot").textContent = st.active_hotspot;
    document.getElementById("stat-active-company").textContent = st.active_company;

    // Metric warning
    const warnEl = document.getElementById("metric-warning-banner");
    if (st.metric_warning) {
      warnEl.textContent = st.metric_warning;
      warnEl.classList.remove("hidden");
    } else {
      warnEl.classList.add("hidden");
    }

    // Source status
    document.getElementById("company-source-text").textContent = st.company_source || "未连接";
    document.getElementById("external-source-text").textContent = st.external_source || "未连接";
    document.getElementById("wlan-live-box").textContent = wlan.is_connected
      ? `${wlan.ssid} (${wlan.signal || "已连接"})`
      : "未连接";
    renderAdbStatus(st.adb_status, data.config.egress);

    const btnWifi = document.getElementById("btn-wifi-toggle");
    btnWifi.disabled = !!data.wifi_busy;
    document.getElementById("wifi-toggle-text").textContent = data.wifi_busy
      ? "正在切换 Wi-Fi..."
      : "切换 Wi-Fi (office ↔ R)";

    document.getElementById("chk-autostart").checked = !!data.autostart;

    // Adapters table
    const tbody = document.getElementById("adapters-tbody");
    tbody.innerHTML = currentAdapters
      .map(
        (a) => `<tr>
          <td><strong>${esc(a.alias)}</strong><div class="hint-text">${esc(a.description)}</div></td>
          <td><span class="badge ${a.kind === "usb" ? "badge-amber" : a.kind === "wifi" ? "badge-blue" : "badge-gray"}">${esc(a.kind)}</span></td>
          <td><span class="badge ${a.is_up ? "badge-green" : "badge-gray"}">${a.is_up ? "已连接" : "断开"}</span></td>
          <td class="mono">${esc(a.ipv4 || "-")}</td>
          <td class="mono">${esc((a.dns_servers || []).join(", ") || "-")}</td>
          <td class="mono">${a.metric}</td>
        </tr>`
      )
      .join("");

    if (!configPopulated) {
      configPopulated = true;
      syncConfigForms(data.config);
      renderRules(data.config.routing);
      renderApps(data.config.custom_apps || []);
    } else {
      syncAdapterSelects(data.config, true);
    }
  } catch (e) {
    console.error(e);
  }
}

let lastEthOptionsSig = "";
let lastUsbOptionsSig = "";

function syncAdapterSelects(cfg, preserveSelection) {
  const ethSel = document.getElementById("cfg-company-eth");
  const curEth = preserveSelection ? ethSel.value : cfg.egress.company_ethernet_alias || "以太网";
  const ethNames = new Set();
  if (curEth) ethNames.add(curEth);
  if (cfg.egress.company_ethernet_alias) ethNames.add(cfg.egress.company_ethernet_alias);
  currentAdapters.forEach((a) => {
    if (a.kind === "ethernet" || a.alias.includes("以太网")) ethNames.add(a.alias);
  });
  const ethList = Array.from(ethNames);
  const ethSig = ethList.join("|") + "::" + curEth;
  if (document.activeElement !== ethSel && ethSig !== lastEthOptionsSig) {
    lastEthOptionsSig = ethSig;
    ethSel.innerHTML = ethList
      .map((n) => `<option value="${esc(n)}" ${n === curEth ? "selected" : ""}>${esc(n)}</option>`)
      .join("");
    ethSel.value = curEth;
  }

  const usbSel = document.getElementById("cfg-usb-alias");
  const curUsb = preserveSelection ? usbSel.value : cfg.egress.usb_adapter_alias || "";
  const sortedAdapters = [...currentAdapters].sort((a, b) => {
    const score = (x) => (x.kind === "usb" ? 4 : 0) + (x.is_up ? 2 : 0) + (x.ipv4 ? 1 : 0);
    return score(b) - score(a);
  });
  const usbSig =
    sortedAdapters.map((a) => `${a.alias}:${a.description}:${a.kind}:${a.is_up}:${a.ipv4}`).join("|") +
    "::" +
    curUsb;
  if (document.activeElement !== usbSel && usbSig !== lastUsbOptionsSig) {
    lastUsbOptionsSig = usbSig;
    const opts = [`<option value="">自动识别 (Remote NDIS / UsbNcm 手机共享网卡)</option>`];
    let hasCurUsb = curUsb === "";
    sortedAdapters.forEach((a) => {
      if (a.alias === curUsb) hasCurUsb = true;
      const statusTag = a.is_up && a.ipv4 ? `已连接 ${a.ipv4}` : a.is_up ? "已连接" : "断开";
      const kindTag = a.kind === "usb" ? "USB · " : "";
      opts.push(
        `<option value="${esc(a.alias)}" ${a.alias === curUsb ? "selected" : ""}>${esc(a.alias)} — ${esc(a.description)} (${kindTag}${statusTag})</option>`
      );
    });
    if (!hasCurUsb) {
      opts.push(`<option value="${esc(curUsb)}" selected>${esc(curUsb)} (当前未插入)</option>`);
    }
    usbSel.innerHTML = opts.join("");
    usbSel.value = curUsb;
  }
}

function renderAdbStatus(adbSt, egressCfg) {
  const badge = document.getElementById("adb-status-badge");
  const text = document.getElementById("adb-status-text");
  if (!badge || !text) return;

  const autoOn = !!(egressCfg && egressCfg.adb_auto_forward);
  if (!autoOn && !adbSt) {
    badge.className = "badge badge-gray";
    badge.textContent = "未启用";
    text.textContent = "勾选后插拔数据线自动执行 adb forward";
    return;
  }
  if (!adbSt) {
    badge.className = "badge badge-amber";
    badge.textContent = "检测中";
    text.textContent = "正在检测手机 USB 调试连接...";
    return;
  }
  if (adbSt.forwarded) {
    badge.className = "badge badge-green";
    badge.textContent = "已转发";
    text.textContent = adbSt.message || `${adbSt.device_id} (tcp:${adbSt.local_port} → ${adbSt.remote_port})`;
  } else {
    badge.className = "badge badge-amber";
    const msg = adbSt.message || "";
    if (msg.includes("Clash")) {
      badge.textContent = "Clash 未响应";
    } else {
      badge.textContent = adbSt.available ? "等待手机" : "未装 ADB";
    }
    text.textContent = msg || "未检测到已连接 USB 调试的手机";
  }
}

function syncConfigForms(cfg) {
  currentConfig = cfg;
  document.getElementById("cfg-company-mode").value = cfg.egress.company_mode || "auto";
  document.getElementById("cfg-company-ssid").value = cfg.egress.company_wifi_ssid || "office";
  document.getElementById("cfg-wlan-iface").value = cfg.egress.wlan_interface || "WLAN";
  document.getElementById("cfg-upstream-url").value = cfg.egress.upstream_proxy_url || "http://127.0.0.1:7890";
  document.getElementById("chk-adb-auto").checked = !!cfg.egress.adb_auto_forward;
  document.getElementById("cfg-adb-local-port").value = cfg.egress.adb_local_port || 7890;
  document.getElementById("cfg-adb-remote-port").value = cfg.egress.adb_remote_port || 7890;

  document.getElementById("chk-auto-reconnect").checked = !!cfg.proxy.auto_reconnect_hotspot;
  document.getElementById("chk-require-ssid").checked = !!cfg.proxy.require_hotspot_ssid;
  setExternalModeUI(cfg.egress.external_mode || "wifi_hotspot");

  lastEthOptionsSig = "";
  lastUsbOptionsSig = "";
  syncAdapterSelects(cfg, false);
}

// ============================================
// Top & Sidebar Proxy Controls
// ============================================
async function toggleProxyAction() {
  try {
    const r = await api("/api/proxy/toggle", { method: "POST" });
    toast(r.stats.running ? "分流代理已启动" : "分流代理已停止", "success");
    refreshStatus();
  } catch (e) {
    toast(e.message, "error");
  }
}

document.getElementById("btn-proxy-toggle").addEventListener("click", toggleProxyAction);
document.getElementById("btn-sidebar-proxy").addEventListener("click", toggleProxyAction);

document.getElementById("btn-wifi-toggle").addEventListener("click", async () => {
  const btn = document.getElementById("btn-wifi-toggle");
  btn.disabled = true;
  document.getElementById("wifi-toggle-text").textContent = "正在切换 Wi-Fi...";
  try {
    const r = await api("/api/wifi/toggle", { method: "POST" });
    toast(r.result.message || "Wi-Fi 切换成功", "success");
  } catch (e) {
    toast(e.message, "error");
  } finally {
    refreshStatus();
  }
});

async function saveEgressAndProxy() {
  if (!currentConfig) return;
  const localPort = parseInt(document.getElementById("cfg-adb-local-port").value, 10) || 7890;
  const remotePort = parseInt(document.getElementById("cfg-adb-remote-port").value, 10) || 7890;
  const payload = {
    egress: {
      company_mode: document.getElementById("cfg-company-mode").value,
      company_ethernet_alias: document.getElementById("cfg-company-eth").value,
      company_wifi_ssid: document.getElementById("cfg-company-ssid").value.trim() || "office",
      external_mode: currentExternalMode,
      wlan_interface: document.getElementById("cfg-wlan-iface").value.trim() || "WLAN",
      usb_adapter_alias: document.getElementById("cfg-usb-alias").value,
      upstream_proxy_url: document.getElementById("cfg-upstream-url").value.trim() || `http://127.0.0.1:${localPort}`,
      adb_auto_forward: document.getElementById("chk-adb-auto").checked,
      adb_local_port: localPort,
      adb_remote_port: remotePort,
      adb_exe_path: (currentConfig.egress && currentConfig.egress.adb_exe_path) || "",
    },
    proxy: Object.assign({}, currentConfig.proxy, {
      auto_reconnect_hotspot: document.getElementById("chk-auto-reconnect").checked,
      require_hotspot_ssid: document.getElementById("chk-require-ssid").checked,
    }),
  };
  try {
    const r = await api("/api/config", { method: "POST", body: JSON.stringify(payload) });
    currentConfig = r.config;
    toast("出口设置已保存并立即生效", "success");
    refreshStatus();
  } catch (e) {
    toast(e.message, "error");
  }
}

document.getElementById("btn-save-egress").addEventListener("click", saveEgressAndProxy);
document.getElementById("chk-auto-reconnect").addEventListener("change", saveEgressAndProxy);
document.getElementById("chk-require-ssid").addEventListener("change", saveEgressAndProxy);
document.getElementById("chk-adb-auto").addEventListener("change", saveEgressAndProxy);

document.getElementById("btn-adb-forward").addEventListener("click", async () => {
  const btn = document.getElementById("btn-adb-forward");
  btn.disabled = true;
  btn.textContent = "重连中...";
  try {
    const r = await api("/api/adb/forward", { method: "POST" });
    const st = r.adb_status;
    renderAdbStatus(st, currentConfig && currentConfig.egress);
    toast(st && st.message ? st.message : "ADB 转发已刷新", st && st.forwarded ? "success" : "error");
    refreshStatus();
  } catch (e) {
    toast(e.message, "error");
  } finally {
    btn.disabled = false;
    btn.textContent = "立即重连转发";
  }
});

document.getElementById("chk-autostart").addEventListener("change", async (ev) => {
  try {
    await api("/api/autostart", {
      method: "POST",
      body: JSON.stringify({ enabled: ev.target.checked }),
    });
    toast(ev.target.checked ? "已开启开机自启（静默托盘模式）" : "已关闭开机自启", "success");
  } catch (e) {
    ev.target.checked = !ev.target.checked;
    toast(e.message, "error");
  }
});

// ============================================
// Rules Page
// ============================================
function renderRules(routing) {
  if (!routing) return;
  const hotspotList = routing.hotspot_domains || [];
  const companyList = routing.strict_company_domains || [];
  document.getElementById("hotspot-count").textContent = hotspotList.length;
  document.getElementById("company-count").textContent = companyList.length;
  document.getElementById("nav-rules-count").textContent = hotspotList.length + companyList.length;

  const hFilter = document.getElementById("search-hotspot").value.trim().toLowerCase();
  const cFilter = document.getElementById("search-company").value.trim().toLowerCase();

  document.getElementById("hotspot-tags").innerHTML = hotspotList
    .filter((d) => !hFilter || d.toLowerCase().includes(hFilter))
    .map(
      (d) => `<span class="dom-tag">${esc(d)}<button type="button" title="移出白名单" onclick="removeRule('hotspot','${esc(d)}')">×</button></span>`
    )
    .join("");

  document.getElementById("company-tags").innerHTML = companyList
    .filter((d) => !cFilter || d.toLowerCase().includes(cFilter))
    .map(
      (d) => `<span class="dom-tag">${esc(d)}<button type="button" title="移出隔离域" onclick="removeRule('company','${esc(d)}')">×</button></span>`
    )
    .join("");
}

window.removeRule = async function (list, domain) {
  try {
    const r = await api("/api/rules/remove", { method: "POST", body: JSON.stringify({ list, domain }) });
    currentConfig.routing = r.routing;
    renderRules(r.routing);
    toast(`已移除 ${domain}`, "success");
  } catch (e) {
    toast(e.message, "error");
  }
};

async function addRule(list, inputId) {
  const input = document.getElementById(inputId);
  const val = input.value.trim();
  if (!val) return;
  try {
    const r = await api("/api/rules/add", { method: "POST", body: JSON.stringify({ list, domain: val }) });
    input.value = "";
    currentConfig.routing = r.routing;
    renderRules(r.routing);
    toast(`已添加 ${r.domain}（秒级热生效）`, "success");
  } catch (e) {
    toast(e.message, "error");
  }
}

document.getElementById("btn-add-hotspot").addEventListener("click", () => addRule("hotspot", "add-hotspot-input"));
document.getElementById("add-hotspot-input").addEventListener("keydown", (e) => {
  if (e.key === "Enter") addRule("hotspot", "add-hotspot-input");
});
document.getElementById("btn-add-company").addEventListener("click", () => addRule("company", "add-company-input"));
document.getElementById("add-company-input").addEventListener("keydown", (e) => {
  if (e.key === "Enter") addRule("company", "add-company-input");
});
document.getElementById("search-hotspot").addEventListener("input", () => renderRules(currentConfig?.routing));
document.getElementById("search-company").addEventListener("input", () => renderRules(currentConfig?.routing));

// Route Tester
async function testRoute() {
  const raw = document.getElementById("route-test-input").value.trim();
  if (!raw) return;
  const box = document.getElementById("route-test-result");
  try {
    const r = await api(`/api/route/test?target=${encodeURIComponent(raw)}`);
    const d = r.decision;
    let badge = `<span class="badge badge-green">走公司网 (${esc(d.reason)})</span>`;
    if (d.egress === "hotspot") {
      badge = `<span class="badge badge-blue">走外网 VPN (${esc(d.reason)})</span>`;
    } else if (d.egress === "loopback") {
      badge = `<span class="badge badge-gray">本地回环直连</span>`;
    } else if (d.strict) {
      badge = `<span class="badge badge-amber">严格公司隔离 (${esc(d.reason)} · 绝不走外网)</span>`;
    }
    box.innerHTML = `<span class="mono"><strong>${esc(r.host)}</strong></span> → ${badge}`;
    box.classList.remove("hidden");
  } catch (e) {
    toast(e.message, "error");
  }
}
document.getElementById("btn-route-test").addEventListener("click", testRoute);
document.getElementById("route-test-input").addEventListener("keydown", (e) => {
  if (e.key === "Enter") testRoute();
});

// Batch Import Modal
document.getElementById("btn-batch-hotspot").addEventListener("click", () => {
  document.getElementById("batch-textarea").value = "";
  document.getElementById("modal-batch").classList.remove("hidden");
});
document.getElementById("btn-batch-submit").addEventListener("click", async () => {
  const text = document.getElementById("batch-textarea").value;
  if (!text.trim()) return;
  try {
    const r = await api("/api/rules/batch", { method: "POST", body: JSON.stringify({ list: "hotspot", text }) });
    currentConfig.routing = r.routing;
    renderRules(r.routing);
    document.getElementById("modal-batch").classList.add("hidden");
    const msg = `成功导入 ${r.added.length} 个` + (r.errors.length ? `，跳过 ${r.errors.length} 个` : "");
    toast(msg, "success");
  } catch (e) {
    toast(e.message, "error");
  }
});

// ============================================
// Live Logs
// ============================================
async function pollLogs() {
  if (document.getElementById("chk-logs-pause").checked) return;
  try {
    const r = await api(`/api/logs?since=${logSeq}&rev=${logRev}`);
    if (r.events && r.events.length > 0) {
      for (const ev of r.events) {
        const idx = allLogs.findIndex((item) => item.seq === ev.seq);
        if (idx >= 0) allLogs[idx] = ev;
        else allLogs.push(ev);
      }
      if (allLogs.length > 400) allLogs = allLogs.slice(-400);
      logSeq = r.latest_seq;
      if (r.latest_rev !== undefined) logRev = r.latest_rev;
      renderLogs();
    } else if (r.latest_seq !== undefined) {
      logSeq = r.latest_seq;
      if (r.latest_rev !== undefined) logRev = r.latest_rev;
    }
    document.getElementById("nav-logs-count").textContent = allLogs.length;
  } catch (e) {
    // ignore transient poll error
  }
}

function isCompanyFail(ev) {
  if (ev.reason !== "default-company") return false;
  if (ev.egress !== "company" && ev.egress !== "error") return false;
  const result = ev.result || "";
  if (result === "连接失败" || result === "连接被重置" || result === "超时") return true;
  return (ev.status_code || 0) >= 400;
}

function renderLogs() {
  let cntHotspot = 0,
    cntCompany = 0,
    cntBlocked = 0,
    cntCompanyFail = 0;
  for (const ev of allLogs) {
    if (ev.egress === "hotspot") cntHotspot++;
    else if (ev.egress === "company") cntCompany++;
    else if (ev.egress === "blocked" || ev.egress === "error") cntBlocked++;
    if (isCompanyFail(ev)) cntCompanyFail++;
  }
  document.getElementById("log-cnt-all").textContent = allLogs.length;
  document.getElementById("log-cnt-hotspot").textContent = cntHotspot;
  document.getElementById("log-cnt-company").textContent = cntCompany;
  document.getElementById("log-cnt-blocked").textContent = cntBlocked;
  document.getElementById("log-cnt-company-fail").textContent = cntCompanyFail;

  const q = document.getElementById("log-search").value.trim().toLowerCase();
  const filtered = allLogs.filter((ev) => {
    if (logFilter === "hotspot" && ev.egress !== "hotspot") return false;
    if (logFilter === "company" && ev.egress !== "company") return false;
    if (logFilter === "blocked" && ev.egress !== "blocked" && ev.egress !== "error") return false;
    if (logFilter === "company-fail" && !isCompanyFail(ev)) return false;
    if (q) {
      const hay = `${ev.host} ${ev.reason} ${ev.target_ip} ${ev.adapter} ${ev.detail || ""}`.toLowerCase();
      if (!hay.includes(q)) return false;
    }
    return true;
  });

  const rows = filtered
    .slice()
    .reverse()
    .map((ev) => {
      let cls = "badge-green",
        label = "公司网";
      if (ev.egress === "hotspot") {
        cls = "badge-blue";
        label = "外网 VPN";
      } else if (ev.egress === "blocked") {
        cls = "badge-red";
        label = "已拦截";
      } else if (ev.egress === "error") {
        cls = "badge-amber";
        label = "失败";
      }
      const canAddHotspot = ev.egress === "company" && ev.reason === "default-company";
      return `<tr>
        <td class="mono">${esc(ev.timestamp)}</td>
        <td><span class="badge badge-gray">${esc(ev.protocol)}</span></td>
        <td class="mono"><strong>${esc(ev.host)}</strong>:${ev.port}</td>
        <td><span class="badge ${cls}">${label}</span></td>
        <td class="mono">${esc(ev.result || "连接中")}</td>
        <td class="mono">${esc(ev.reason)}</td>
        <td class="mono">${esc(ev.target_ip || ev.detail || ev.adapter)}</td>
        <td>${
          canAddHotspot
            ? `<button type="button" class="btn btn-primary btn-xs" onclick="quickAddHotspot('${esc(ev.host)}')">+ 走热点</button>`
            : `<span class="hint-text">${esc(ev.adapter)}</span>`
        }</td>
      </tr>`;
    })
    .join("");
  document.getElementById("logs-tbody").innerHTML =
    rows || `<tr><td colspan="8" class="empty-cell">暂无匹配日志记录（仅通过 127.0.0.1:17890 且未被客户端 NO_PROXY 绕过的请求会显示在此）</td></tr>`;
}

window.quickAddHotspot = async function (host) {
  try {
    const r = await api("/api/rules/add", { method: "POST", body: JSON.stringify({ list: "hotspot", domain: host }) });
    if (currentConfig) {
      currentConfig.routing = r.routing;
      renderRules(r.routing);
    }
    toast(`已将 ${r.domain} 加入外网白名单，刷新页面即走热点`, "success");
  } catch (e) {
    toast(e.message, "error");
  }
};

document.querySelectorAll("#log-filter-pills .filter-tab").forEach((b) => {
  b.addEventListener("click", () => {
    document.querySelectorAll("#log-filter-pills .filter-tab").forEach((x) => x.classList.remove("active"));
    b.classList.add("active");
    logFilter = b.dataset.filter;
    renderLogs();
  });
});
document.getElementById("log-search").addEventListener("input", renderLogs);
document.getElementById("btn-logs-clear").addEventListener("click", async () => {
  await api("/api/logs/clear", { method: "POST" });
  allLogs = [];
  logSeq = 0;
  logRev = 0;
  renderLogs();
});

// ============================================
// Apps Page
// ============================================
const MODE_LABELS = {
  both: "环境变量 + 启动参数双注入",
  chromium: "Chromium 启动参数",
  env: "环境变量 (HTTP_PROXY)",
};

function renderApps(apps) {
  const grid = document.getElementById("apps-grid");
  grid.innerHTML = apps
    .map(
      (a) => `<div class="app-card">
        <div class="app-card-top">
          <div class="app-name-row">
            <span class="app-icon-badge" aria-hidden="true">
              <svg viewBox="0 0 24 24" width="17" height="17" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
                <rect x="4" y="4" width="16" height="16" rx="3" />
                <path d="m10 9 5 3-5 3V9z" />
              </svg>
            </span>
            <div class="app-name">${esc(a.name)}</div>
          </div>
          <span class="badge badge-blue">${esc(MODE_LABELS[a.mode] || a.mode)}</span>
        </div>
        <div class="app-path">${esc(a.exe_path)}</div>
        <div class="app-meta">
          ${a.isolated_profile ? '<span class="badge badge-green">独立 Profile</span>' : ""}
          ${a.extra_args ? `<span class="badge badge-gray">参数: ${esc(a.extra_args)}</span>` : ""}
        </div>
        <div class="app-actions">
          <button type="button" class="btn btn-primary btn-sm" onclick="launchApp('${esc(a.id)}')">启动</button>
          <button type="button" class="btn btn-secondary btn-sm" onclick="createAppShortcut('${esc(a.id)}')">建桌面快捷方式</button>
          <button type="button" class="btn btn-secondary btn-sm" onclick="openEditApp('${esc(a.id)}')">编辑</button>
          <button type="button" class="btn btn-secondary btn-sm" onclick="deleteApp('${esc(a.id)}')">删除</button>
        </div>
      </div>`
    )
    .join("");
}

window.launchApp = async function (id) {
  try {
    await api("/api/apps/launch", { method: "POST", body: JSON.stringify({ id }) });
    toast("已发起分流启动", "success");
    refreshStatus();
  } catch (e) {
    toast(e.message, "error");
  }
};

window.createAppShortcut = async function (id) {
  try {
    const r = await api("/api/apps/shortcut", { method: "POST", body: JSON.stringify({ id }) });
    toast(`已创建桌面快捷方式：${r.path}`, "success");
  } catch (e) {
    toast(e.message, "error");
  }
};

window.deleteApp = async function (id) {
  try {
    const r = await api(`/api/apps?id=${encodeURIComponent(id)}`, { method: "DELETE" });
    currentConfig.custom_apps = r.apps;
    renderApps(r.apps);
    toast("已删除分流应用", "success");
  } catch (e) {
    toast(e.message, "error");
  }
};

window.openEditApp = function (id) {
  const app = (currentConfig?.custom_apps || []).find((a) => a.id === id);
  if (!app) return;
  document.getElementById("modal-app-title").textContent = "编辑分流软件";
  document.getElementById("app-edit-id").value = app.id;
  document.getElementById("app-name").value = app.name;
  document.getElementById("app-exe-path").value = app.exe_path;
  document.getElementById("app-mode").value = app.mode || "both";
  document.getElementById("app-extra-args").value = app.extra_args || "";
  document.getElementById("app-isolated-profile").checked = !!app.isolated_profile;
  document.getElementById("modal-app").classList.remove("hidden");
};

document.getElementById("btn-new-app").addEventListener("click", () => {
  document.getElementById("modal-app-title").textContent = "新增分流软件";
  document.getElementById("app-edit-id").value = "";
  document.getElementById("app-name").value = "";
  document.getElementById("app-exe-path").value = "";
  document.getElementById("app-mode").value = "both";
  document.getElementById("app-extra-args").value = "";
  document.getElementById("app-isolated-profile").checked = false;
  document.getElementById("modal-app").classList.remove("hidden");
});

document.getElementById("btn-browse-exe").addEventListener("click", async () => {
  try {
    const r = await api("/api/apps/browse");
    if (r.path) {
      document.getElementById("app-exe-path").value = r.path;
      if (!document.getElementById("app-name").value.trim()) {
        const base = r.path.split(/[\\/]/).pop().replace(/\.exe$/i, "");
        document.getElementById("app-name").value = `${base} (分流)`;
      }
    }
  } catch (e) {
    toast(e.message, "error");
  }
});

document.getElementById("btn-app-save").addEventListener("click", async () => {
  const payload = {
    id: document.getElementById("app-edit-id").value.trim(),
    name: document.getElementById("app-name").value.trim(),
    exe_path: document.getElementById("app-exe-path").value.trim(),
    mode: document.getElementById("app-mode").value,
    extra_args: document.getElementById("app-extra-args").value.trim(),
    isolated_profile: document.getElementById("app-isolated-profile").checked,
  };
  try {
    const r = await api("/api/apps", { method: "POST", body: JSON.stringify(payload) });
    currentConfig.custom_apps = r.apps;
    renderApps(r.apps);
    document.getElementById("modal-app").classList.add("hidden");
    toast("分流软件已保存", "success");
  } catch (e) {
    toast(e.message, "error");
  }
});

document.querySelectorAll("[data-close]").forEach((btn) => {
  btn.addEventListener("click", () => {
    document.getElementById(btn.dataset.close).classList.add("hidden");
  });
});

// Boot & polling
applyAppearance("system", "default");
refreshStatus();
pollLogs();
pollTimer = setInterval(() => {
  if (!document.hidden) {
    refreshStatus();
    pollLogs();
  }
}, 2000);
