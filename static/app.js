/* TigerDoc — LAN-only Docker Dashboard (essentials) */
(function () {
  "use strict";

  const $ = (id) => document.getElementById(id);
  const REFRESH_MS = 5000;
  const MAX_LOG_LINES = 6000;
  const MAX_LOG_CHARS = 400000;

  const state = {
    rows: [],
    filter: "",
    stateFilter: "all",
    projectFilter: "",
    myAppsFilter: false,
    sort: { key: "name", dir: "asc" },
    density: "comfortable",
    showImage: true,
    showPorts: true,
    selectedId: null,
    selectedRow: null,
    initialLoaded: false,
    busy: false,
    engine: null,
    refreshTimer: null,
    inFlight: null,
    lastRenderKey: "",
    lastError: "",
    drawer: {
      open: false,
      tab: "overview",
      fullscreen: false,
      ws: null,
      generation: 0,
      reconnectTimer: null,
      status: "idle",
      buf: "",
      entries: [],
      trimmed: 0,
      follow: true,
      tail: "500",
      timestamps: false,
      wrap: true,
      filter: "",
      matchCount: 0,
      nearBottom: true,
    },
  };

  const modalFocus = { active: null, returnTo: null };

  function readPref(key, fallback) {
    try {
      const raw = localStorage.getItem(key);
      return raw == null ? fallback : JSON.parse(raw);
    } catch (_) { return fallback; }
  }
  function writePref(key, value) {
    try { localStorage.setItem(key, JSON.stringify(value)); } catch (_) {}
  }
  function announce(message) {
    const node = $("liveAnnouncer");
    if (!node || !message) return;
    node.textContent = "";
    requestAnimationFrame(() => { node.textContent = String(message); });
  }

  /* ---------- helpers ---------- */

  function icon(name, cls) {
    const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
    svg.setAttribute("class", "icon" + (cls ? " " + cls : ""));
    const use = document.createElementNS("http://www.w3.org/2000/svg", "use");
    use.setAttribute("href", "#i-" + name);
    svg.appendChild(use);
    return svg;
  }

  function el(tag, cls, text) {
    const node = document.createElement(tag);
    if (cls) node.className = cls;
    if (text != null) node.textContent = String(text);
    return node;
  }

  function btn(cls, label, title, onClick, iconName) {
    const b = el("button", cls);
    b.type = "button";
    if (title) b.title = title;
    if (iconName) b.appendChild(icon(iconName));
    if (label) b.appendChild(el("span", null, label));
    if (onClick) b.addEventListener("click", onClick);
    return b;
  }

  function plural(n, word) {
    return n + " " + word + (n === 1 ? "" : "s");
  }

  function stateGroup(s) {
    const v = String(s || "").toLowerCase();
    if (v === "running" || v === "restarting") return "running";
    if (v === "paused") return "paused";
    if (v === "created") return "stopped";
    if (["exited", "dead", "removing"].includes(v)) return "stopped";
    return "other";
  }

  function isFailedExit(c) {
    return !!(c && String(c.state || "").toLowerCase() === "exited" && /Exited\s*\(\s*[1-9]\d*\s*\)/i.test(String(c.status || "")));
  }

  function badgeClass(c) {
    const s = String(c.state || "unknown").toLowerCase();
    let cls = "badge " + (["running", "paused", "restarting", "exited", "created", "dead", "removing"].includes(s) ? s : "exited");
    if (s === "exited" && isFailedExit(c)) cls += " failed";
    return cls;
  }

  function projectOf(c) {
    const labels = c.labels || {};
    return labels["com.docker.compose.project"] || "";
  }

  function copyText(text, okMsg) {
    if (!text) return;
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(() => toast(okMsg, "success")).catch(() => toast("Could not copy to clipboard", "err"));
    } else {
      const ta = el("textarea");
      ta.value = text;
      ta.style.position = "fixed";
      ta.style.opacity = "0";
      document.body.appendChild(ta);
      ta.select();
      let ok = false;
      try { ok = document.execCommand("copy"); } catch (_) {}
      ta.remove();
      toast(ok ? okMsg : "Could not copy to clipboard", ok ? "success" : "err");
    }
  }

  function formatTime(ms) {
    const d = new Date(ms);
    return d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });
  }

  function setConn(status) {
    const dotClass = status === "live" ? "ok" : status === "err" ? "err" : "connecting";
    for (const id of ["connDot", "topConnDot"]) {
      $(id).className = "dot " + dotClass;
    }
  }

  /* ---------- toasts & status banner ---------- */

  function toast(message, kind) {
    const region = $("toast");
    const t = el("div", "toast" + (kind === "err" ? " err" : kind === "success" ? " success" : ""));
    const iconName = kind === "err" ? "alert" : kind === "success" ? "check-circle" : "info";
    t.appendChild(icon(iconName));
    t.appendChild(el("span", "toast-msg", message));
    const close = btn("toast-close", null, "Dismiss", () => t.remove(), "x");
    t.appendChild(close);
    region.appendChild(t);
    announce(message);
    setTimeout(() => { if (t.isConnected) t.remove(); }, kind === "err" ? 8000 : 4500);
    while (region.children.length > 4) region.firstElementChild.remove();
  }

  function showStatus(title, text, retry) {
    $("statusTitle").textContent = title;
    $("statusText").textContent = text;
    $("statusRetry").classList.toggle("hidden", !retry);
    $("statusLine").classList.remove("hidden");
  }

  function hideStatus() {
    $("statusLine").classList.add("hidden");
  }

  /* ---------- API ---------- */

  async function api(path, options) {
    const res = await fetch(path, Object.assign({ headers: { Accept: "application/json" } }, options || {}));
    let data = null;
    const ct = res.headers.get("content-type") || "";
    if (ct.includes("application/json")) {
      try { data = await res.json(); } catch (_) {}
    } else {
      try { data = await res.text(); } catch (_) {}
    }
    if (!res.ok) {
      const msg = (data && (data.error || data.message)) || (typeof data === "string" && data.trim()) || ("HTTP " + res.status);
      const e = new Error(String(msg));
      e.status = res.status;
      throw e;
    }
    return data;
  }

  async function loadContainers() {
    if (state.inFlight) {
      try { await state.inFlight; } catch (_) {}
    }
    state.inFlight = (async () => {
      const [rows, info] = await Promise.all([
        api("/api/containers"),
        state.engine ? Promise.resolve(state.engine) : api("/api/system").catch(() => null),
      ]);
      state.rows = Array.isArray(rows) ? rows : [];
      if (info) applyEngine(info);
      state.initialLoaded = true;
      state.lastError = "";
      setConn("live");
      hideStatus();
      syncSelectedRow();
      render();
    })();
    try {
      await state.inFlight;
    } catch (err) {
      state.lastError = err.message || "Engine unreachable";
      setConn("err");
      $("lastUpdated").textContent = "Connection lost";
      $("lastUpdated").classList.add("stale");
      showStatus("Docker engine unreachable", state.lastError + ". Retrying automatically every 5 seconds.", true);
      if (!state.initialLoaded) {
        $("loading").classList.add("hidden");
        $("tableWrap").classList.add("hidden");
        $("empty").classList.remove("hidden");
        $("emptyTitle").textContent = "Cannot reach Docker";
        $("emptyText").textContent = state.lastError;
        $("emptyClearBtn").classList.add("hidden");
      }
    } finally {
      state.inFlight = null;
    }
  }

  function applyEngine(info) {
    state.engine = info;
    const host = info.hostname || "local";
    $("sideEngineHost").textContent = host;
    $("topHostname").textContent = host;
  }

  async function runAction(id, action) {
    const c = state.rows.find((r) => r.id === id);
    const label = c ? c.name : id;
    if (state.busyId && state.busyId !== id) return;
    state.busyId = id;
    state.busyAction = action;
    render();
    try {
      await api("/api/containers/" + encodeURIComponent(id) + "/" + action, { method: "POST" });
      toast(action.charAt(0).toUpperCase() + action.slice(1) + " started for " + label, "success");
      await loadContainers();
    } catch (err) {
      toast(action.charAt(0).toUpperCase() + action.slice(1) + " failed: " + err.message, "err");
    } finally {
      state.busyId = null;
      state.busyAction = null;
      render();
    }
  }

  /* ---------- filters & rendering ---------- */

  function isMyApp(c) {
    return (c && c.labels || {})["tigerdoc.managed"] === "1";
  }

  function matches(c) {
    if (state.projectFilter && projectOf(c) !== state.projectFilter) return false;
    if (state.myAppsFilter && !isMyApp(c)) return false;
    const g = stateGroup(c.state);
    if (state.stateFilter !== "all" && g !== state.stateFilter) return false;
    const q = state.filter.trim().toLowerCase();
    if (!q) return true;
    const hay = [
      c.name, c.id, c.image, c.command, c.status, projectOf(c),
      ...(c.ports || []).map(String),
    ].filter(Boolean).join(" ").toLowerCase();
    return q.split(/\s+/).every((term) => hay.includes(term));
  }

  function visibleRows() {
    const rows = state.rows.filter(matches);
    const { key, dir } = state.sort;
    const mult = dir === "asc" ? 1 : -1;
    const valueOf = (c) => {
      if (key === "ports") return (c.ports || []).join(" ");
      if (key === "state") return stateGroup(c.state) + " " + String(c.state || "");
      return String(c[key] || "");
    };
    return rows.sort((a, b) => {
      const cmp = valueOf(a).localeCompare(valueOf(b), undefined, { numeric: true, sensitivity: "base" });
      return cmp ? cmp * mult : String(a.id || "").localeCompare(String(b.id || ""));
    });
  }

  function counts() {
    const out = { all: state.rows.length, running: 0, paused: 0, stopped: 0, apps: 0 };
    for (const c of state.rows) {
      const g = stateGroup(c.state);
      if (g in out) out[g]++;
      if (isMyApp(c)) out.apps++;
    }
    return out;
  }

  function render() {
    const c = counts();
    for (const key of ["all", "running", "paused", "stopped"]) {
      $("sideCount" + key.charAt(0).toUpperCase() + key.slice(1)).textContent = String(c[key]);
      const segCount = document.querySelector('[data-count-for="' + key + '"]');
      if (segCount) segCount.textContent = String(c[key]);
      const stat = $("stat" + key.charAt(0).toUpperCase() + key.slice(1));
      if (stat) stat.textContent = String(c[key]);
    }
    $("statApps").textContent = String(c.apps);
    document.querySelectorAll("[data-state-filter]").forEach((b) => {
      const active = b.dataset.stateFilter === state.stateFilter && !state.projectFilter;
      b.classList.toggle("active", active);
    });
    document.querySelectorAll("[data-state]").forEach((b) => {
      const active = b.dataset.state === state.stateFilter && !state.myAppsFilter;
      b.classList.toggle("active", active);
      b.setAttribute("aria-pressed", String(active));
    });
    document.querySelectorAll("[data-stat]").forEach((b) => {
      const active = b.dataset.stat === "apps" ? state.myAppsFilter : !state.myAppsFilter && state.stateFilter === b.dataset.stat;
      b.classList.toggle("active", active);
      b.setAttribute("aria-pressed", String(active));
    });
    $("pageTitle").textContent = state.projectFilter ? state.projectFilter : "Containers";
    $("lastUpdated").textContent = state.lastError ? "Connection lost" : "Updated " + formatTime(Date.now());
    $("lastUpdated").classList.toggle("stale", !!state.lastError);
    $("fleetRefresh").textContent = state.lastError ? "Retrying…" : "Auto-refresh 5s";

    renderSortIndicators();
    renderViewControls();
    renderComposeNav();
    renderSearch();
    renderTable();
    if (state.drawer.open) renderDrawer();
  }

  function renderSortIndicators() {
    document.querySelectorAll("[data-sort]").forEach((b) => {
      const active = b.dataset.sort === state.sort.key;
      const th = b.closest("th");
      if (th) {
        if (active) th.setAttribute("aria-sort", state.sort.dir === "asc" ? "ascending" : "descending");
        else th.removeAttribute("aria-sort");
      }
      const arrow = b.querySelector(".sort-arrow");
      if (arrow) arrow.textContent = active ? (state.sort.dir === "asc" ? "↑" : "↓") : "";
      b.title = active ? "Sorted by " + state.sort.key + " (" + state.sort.dir + ")" : "Sort by " + b.dataset.sort;
    });
  }

  function renderViewControls() {
    const table = $("containers");
    table.classList.toggle("compact", state.density === "compact");
    table.classList.toggle("hide-img", !state.showImage);
    table.classList.toggle("hide-ports", !state.showPorts);
    $("densityBtn").setAttribute("aria-pressed", String(state.density === "compact"));
    $("densityBtn").title = state.density === "compact" ? "Switch to comfortable rows" : "Toggle compact rows";
    $("showImageBtn").setAttribute("aria-pressed", String(state.showImage));
    $("showPortsBtn").setAttribute("aria-pressed", String(state.showPorts));
  }

  function renderComposeNav() {
    const projects = new Map();
    for (const c of state.rows) {
      const p = projectOf(c);
      if (p) projects.set(p, (projects.get(p) || 0) + 1);
    }
    $("composeNavSection").classList.toggle("hidden", projects.size === 0);
    const list = $("composeNavList");
    list.innerHTML = "";
    for (const [name, n] of [...projects.entries()].sort((a, b) => a[0].localeCompare(b[0]))) {
      let b = el("button", "nav-filter" + (state.projectFilter === name ? " active" : ""));
      b.type = "button";
      b.title = name + " (" + plural(n, "container") + ")";
      b.appendChild(icon("group"));
      b.appendChild(el("span", "compose-name", name));
      b.appendChild(el("span", "nav-count", String(n)));
      b.addEventListener("click", () => {
        state.projectFilter = state.projectFilter === name ? "" : name;
        state.stateFilter = "all";
        closeSidebar();
        render();
      });
      list.appendChild(b);
    }
  }

  function renderSearch() {
    $("searchClear").classList.toggle("hidden", !state.filter);
  }


  /* ==================== ADD-APP FEATURE (easy to reverse) ====================
     Simple one-screen setup: import files (zip / files / server folder) or use
     an existing Docker image. To remove: delete this block + add-app/delete/runtime
     markup in index.html + add-app CSS in style.css + apps.go + add-app handlers
     in server.go/docker.go + the add-app wiring lines in bind(). */
  const ADD_APP_DEFAULTS = { nodejs: 3000, python: 8000, static: 8080 };
  const ADD_APP_RUNTIME_HINTS = {
    auto: "Detected from your files; dependencies install automatically on start.",
    nodejs: "Uses node:26-alpine. package.json dependencies install on start; server.js / app.js / npm start detected automatically.",
    python: "Uses python:3.15-alpine. requirements.txt installs on start; app.py / main.py detected automatically.",
    static: "Uses nginx:alpine and serves your HTML files read-only.",
  };
  const ADD_APP_IMAGE_HINTS = [
    ["nginx", 8080, 80], ["caddy", 8080, 80], ["apache", 8080, 80], ["httpd", 8080, 80],
    ["traefik", 8080, 80], ["node", 3000, 3000], ["python", 8000, 8000],
    ["postgres", 5432, 5432], ["mysql", 3306, 3306], ["mariadb", 3306, 3306],
    ["redis", 6379, 6379], ["grafana", 3000, 3000], ["portainer", 9000, 9000],
  ];
  const addAppState = { mode: "import", files: [], localImages: [], autoPort: true };

  function validPort(n) { return Number.isInteger(n) && n >= 1 && n <= 65535; }
  function fileRelativePath(f) { return f.webkitRelativePath || f.name; }
  function setAddAppError(msg) {
    const el = $("addAppError");
    if (!el) return;
    el.textContent = msg || "";
    el.classList.toggle("hidden", !msg);
    if (msg) announce(msg);
  }
  function splitCommand(str) {
    const out = []; let cur = "", quote = null;
    for (let i = 0; i < str.length; i++) {
      const ch = str[i];
      if (quote) { if (ch === quote) { quote = null; continue; } if (ch === "\\" && quote === '"' && i + 1 < str.length) { cur += str[++i]; continue; } cur += ch; continue; }
      if (ch === '"' || ch === "'") { quote = ch; continue; }
      if (/\s/.test(ch)) { if (cur) { out.push(cur); cur = ""; } continue; }
      cur += ch;
    }
    if (cur) out.push(cur);
    return out;
  }
  function suggestedAppName(raw) {
    return String(raw || "").replace(/\.zip$/i, "").replace(/[^a-zA-Z0-9_.-]/g, "-").replace(/^[^a-zA-Z0-9]+/, "").slice(0, 64);
  }
  function setAddAppMode(mode) {
    addAppState.mode = mode;
    addAppState.autoPort = true;
    $("addAppPort").value = "";
    $("addAppContainerPort").value = "";
    document.querySelectorAll("[data-addapp-mode]").forEach((tab) => {
      const active = tab.dataset.addappMode === mode;
      tab.classList.toggle("active", active);
      tab.setAttribute("aria-selected", active ? "true" : "false");
    });
    $("addAppImportPanel").classList.toggle("hidden", mode !== "import");
    $("addAppImagePanel").classList.toggle("hidden", mode !== "image");
    $("addAppNote").textContent = mode === "import"
      ? "Files stay on the server and are mounted into the container. Missing images pull automatically."
      : "Missing images pull automatically.";
    setAddAppError("");
    updateAddAppUI();
  }
  function defaultImportPort() {
    const runtime = $("addAppRuntime").value;
    if (ADD_APP_DEFAULTS[runtime]) return ADD_APP_DEFAULTS[runtime];
    const names = addAppState.files.map(fileRelativePath).join("\n").toLowerCase();
    if (names.includes("package.json")) return 3000;
    if (names.includes("requirements.txt") || names.includes(".py")) return 8000;
    if (names.includes(".html")) return 8080;
    return null;
  }
  function suggestImportPort() {
    if (!addAppState.autoPort) return;
    const def = defaultImportPort();
    if (def) $("addAppPort").value = def;
  }
  function suggestImagePort() {
    if (!addAppState.autoPort) return;
    const image = $("addAppImage").value.trim().toLowerCase();
    if (!image) return;
    for (const [key, hostPort, containerPort] of ADD_APP_IMAGE_HINTS) {
      if (image.includes(key)) {
        $("addAppPort").value = hostPort;
        $("addAppContainerPort").value = containerPort;
        return;
      }
    }
  }
  function updateAddAppFiles(files) {
    addAppState.files = Array.from(files || []);
    const label = $("addAppFileLabel");
    const list = $("addAppFileList");
    if (!addAppState.files.length) label.textContent = "Choose a .zip or app files";
    else if (addAppState.files.length === 1) label.textContent = "Selected: " + addAppState.files[0].name;
    else label.textContent = "Selected: " + addAppState.files.length + " files";
    if (list) {
      list.innerHTML = "";
      addAppState.files.forEach((f, idx) => {
        const chip = el("span", "file-chip");
        chip.appendChild(el("span", null, fileRelativePath(f)));
        const remove = btn("file-remove", null, "Remove " + f.name, () => {
          updateAddAppFiles(addAppState.files.filter((_, i) => i !== idx));
        }, "x");
        chip.appendChild(remove);
        list.appendChild(chip);
      });
      list.classList.toggle("hidden", !addAppState.files.length);
    }
    if (addAppState.files.length && !$("addAppName").value.trim()) {
      const guessed = suggestedAppName(fileRelativePath(addAppState.files[0]).split("/")[0]);
      if (guessed) {
        $("addAppName").value = guessed;
        if (addAppState.autoPort) suggestImportPort();
      }
    }
    updateAddAppUI();
  }
  function updateAddAppRuntimeHint() {
    const rt = $("addAppRuntime").value;
    $("addAppRuntimeHint").textContent = ADD_APP_RUNTIME_HINTS[rt] || ADD_APP_RUNTIME_HINTS.auto;
  }
  function updateAddAppUI() {
    updateAddAppRuntimeHint();
  }
  async function loadAddAppImages() {
    try {
      const rows = await api("/api/images");
      const tags = [];
      for (const img of rows || []) {
        for (const tag of img.repoTags || []) {
          if (tag && !tags.includes(tag)) tags.push(tag);
        }
      }
      addAppState.localImages = tags;
      const list = $("addAppImageList");
      list.innerHTML = "";
      for (const tag of tags) {
        const opt = document.createElement("option");
        opt.value = tag;
        list.appendChild(opt);
      }
      const chips = $("addAppImageChips");
      chips.innerHTML = "";
      for (const tag of tags.slice(0, 8)) {
        const b = el("button", "image-chip", tag);
        b.type = "button";
        b.addEventListener("click", () => {
          $("addAppImage").value = tag;
          addAppState.autoPort = true;
          $("addAppPort").value = "";
          $("addAppContainerPort").value = "";
          suggestImagePort();
          updateAddAppUI();
        });
        chips.appendChild(b);
      }
      chips.classList.toggle("hidden", !tags.length);
    } catch (_) { /* picker is optional */ }
  }
  function collectAddAppImagePayload() {
    const image = $("addAppImage").value.trim();
    if (!image) throw new Error("Choose or type a Docker image.");
    const name = $("addAppName").value.trim();
    const hostPort = $("addAppPort").value.trim();
    const containerPort = $("addAppContainerPort").value.trim();
    const payload = { image, start: $("addAppStart").checked, restartPolicy: $("addAppRestart").value };
    if (name) payload.name = name;
    if (hostPort || containerPort) {
      if (!hostPort) throw new Error("Enter a port on this server, or clear the container port.");
      const hp = Number(hostPort), cp = containerPort ? Number(containerPort) : hp;
      if (!validPort(hp) || !validPort(cp)) throw new Error("Ports must be numbers between 1 and 65535.");
      payload.ports = [{ hostPort: hp, containerPort: cp, proto: "tcp" }];
    }
    const commandRaw = $("addAppCommand").value.trim();
    if (commandRaw) payload.cmd = splitCommand(commandRaw);
    const env = $("addAppEnv").value.split(/\r?\n/).map(s => s.trim()).filter(Boolean);
    if (env.length) {
      for (const e of env) { if (!e.includes("=") || e.startsWith("=")) throw new Error("Invalid env var: " + e + " (expected KEY=VALUE)"); }
      payload.env = env;
    }
    return payload;
  }
  function openAddApp() {
    const modal = $("addAppModal"), back = $("addAppBackdrop");
    if (!modal || !back) return;
    $("addAppForm").reset();
    addAppState.files = [];
    updateAddAppFiles([]);
    $("addAppImage").value = "";
    $("addAppHostPath").value = "";
    $("addAppRestart").value = "unless-stopped";
    $("addAppStart").checked = true;
    $("addAppRuntime").value = "auto";
    addAppState.autoPort = true;
    setAddAppMode("import");
    back.classList.remove("hidden");
    openModal(modal, $("addAppClose"));
    loadAddAppImages();
  }
  function closeAddApp() {
    $("addAppBackdrop")?.classList.add("hidden");
    closeModal($("addAppModal"));
    setAddAppError("");
    if ($("addAppSubmit")) { $("addAppSubmit").disabled = false; $("addAppSubmit").textContent = "Add app"; }
  }
  async function submitAddApp(e) {
    e.preventDefault();
    setAddAppError("");
    const submit = $("addAppSubmit");
    submit.disabled = true;
    submit.textContent = "Adding app...";
    try {
      let data;
      if (addAppState.mode === "import") {
        const fd = new FormData();
        const hostPath = $("addAppHostPath").value.trim();
        fd.append("source", hostPath ? "path" : "upload");
        if (hostPath) {
          fd.append("hostPath", hostPath);
          if (!$("addAppName").value.trim()) {
            const guessed = suggestedAppName(hostPath.split(/[\\/]/).filter(Boolean).pop());
            if (guessed) $("addAppName").value = guessed;
          }
        } else {
          if (!addAppState.files.length) throw new Error("Choose a .zip or app files, or enter a server folder path.");
          fd.append("paths", JSON.stringify(addAppState.files.map(fileRelativePath)));
          for (const f of addAppState.files) fd.append("files", f, f.name);
        }
        fd.append("name", $("addAppName").value.trim());
        fd.append("runtime", $("addAppRuntime").value);
        if ($("addAppPort").value.trim()) fd.append("port", $("addAppPort").value.trim());
        if ($("addAppContainerPort").value.trim()) fd.append("containerPort", $("addAppContainerPort").value.trim());
        fd.append("restartPolicy", $("addAppRestart").value);
        fd.append("start", $("addAppStart").checked ? "true" : "false");
        const commandRaw = $("addAppCommand").value.trim();
        if (commandRaw) fd.append("cmd", JSON.stringify(splitCommand(commandRaw)));
        if ($("addAppEnv").value.trim()) fd.append("env", $("addAppEnv").value);
        data = await api("/api/apps/import", { method: "POST", body: fd });
      } else {
        data = await api("/api/containers/create", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(collectAddAppImagePayload()),
        });
      }
      const label = (data && (data.name || data.id)) || "app";
      toast((data && data.started ? "App started: " : "App created: ") + label, "success");
      closeAddApp();
      await loadContainers();
      if (data && data.id) openDrawer(String(data.id).slice(0, 12), "overview");
    } catch (err) {
      setAddAppError(err.message || "Could not add app");
    } finally {
      submit.disabled = false;
      submit.textContent = "Add app";
    }
  }
  /* ================== END ADD-APP FEATURE ================== */

  /* ==================== DELETE & RUNTIME CONTROLS ====================
     Delete a container (optionally its imported app files) and manage the
     Node.js/Python runtime of apps added through TigerDoc. */
  const deleteAppState = { id: null, name: "", appDir: "", managed: false };
  const runtimeState = { loadedFor: "", baseline: null };

  function setDeleteAppError(msg) {
    const el = $("deleteAppError");
    el.textContent = msg || "";
    el.classList.toggle("hidden", !msg);
    if (msg) announce(msg);
  }
  function openDeleteApp(c) {
    if (!c) return;
    const labels = c.labels || {};
    deleteAppState.id = c.id;
    deleteAppState.name = c.name;
    deleteAppState.appDir = labels["tigerdoc.appdir"] || "";
    deleteAppState.managed = labels["tigerdoc.managed"] === "1";
    const target = $("deleteAppTarget");
    target.innerHTML = "";
    target.appendChild(icon("trash"));
    target.appendChild(el("strong", null, c.name + " (" + String(c.id).slice(0, 12) + ")"));
    const canDeleteFiles = deleteAppState.managed && !!deleteAppState.appDir;
    $("deleteAppPath").textContent = "App folder: " + deleteAppState.appDir;
    $("deleteAppPath").classList.toggle("hidden", !canDeleteFiles);
    $("deleteAppFilesRow").classList.toggle("hidden", !canDeleteFiles);
    $("deleteAppFiles").checked = false;
    $("deleteAppForce").checked = false;
    $("deleteAppNote").textContent = canDeleteFiles ? "Container only; app files are kept." : "Container only; no app files attached.";
    setDeleteAppError("");
    $("deleteAppBackdrop").classList.remove("hidden");
    openModal($("deleteAppModal"), $("deleteAppCancel"));
  }
  function closeDeleteApp() {
    $("deleteAppBackdrop")?.classList.add("hidden");
    closeModal($("deleteAppModal"));
    setDeleteAppError("");
  }
  async function confirmDeleteApp() {
    const btn = $("deleteAppConfirm");
    btn.disabled = true;
    btn.textContent = "Deleting...";
    const name = deleteAppState.name;
    try {
      const data = await api("/api/apps/delete", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          id: deleteAppState.id,
          force: $("deleteAppForce").checked,
          deleteFiles: $("deleteAppFiles").checked,
        }),
      });
      closeDeleteApp();
      if (state.drawer.open) closeDrawer();
      toast((data && data.filesDeleted ? "App and files deleted: " : "Container deleted: ") + name, "success");
      await loadContainers();
    } catch (err) {
      setDeleteAppError(err.message || "Could not delete app");
    } finally {
      btn.disabled = false;
      btn.textContent = "Delete app";
    }
  }

  function runtimeVisibleFor(c) {
    if (!c) return false;
    const labels = c.labels || {};
    return labels["tigerdoc.managed"] === "1" && (labels["tigerdoc.runtime"] === "nodejs" || labels["tigerdoc.runtime"] === "python");
  }
  function setRuntimeError(msg) {
    const el = $("runtimeError");
    el.textContent = msg || "";
    el.classList.toggle("hidden", !msg);
    if (msg) announce(msg);
  }
  function commandToString(cmd) {
    return (Array.isArray(cmd) ? cmd : []).map((a) => /\s|['"]/.test(a) ? "'" + String(a).replace(/'/g, "'\\''") + "'" : String(a)).join(" ");
  }
  function friendlyRuntimeLabel(tag) {
    const node = /^node:(\d+)/.exec(tag);
    if (node) return "Node " + node[1] + " LTS";
    const py = /^python:(\d+(?:\.\d+)?)/.exec(tag);
    if (py) return "Python " + py[1];
    return tag;
  }
  function runtimeSelectedImage() {
    const ver = $("runtimeVersion").value;
    return ver === "__custom__" ? $("runtimeCustomImage").value.trim() : ver;
  }
  function runtimeEnvError() {
    const env = $("runtimeEnv").value.split(/\r?\n/).map((s) => s.trim()).filter(Boolean);
    for (const e of env) {
      if (!e.includes("=") || e.startsWith("=")) return "Invalid env var: " + e + " (expected KEY=VALUE)";
    }
    return "";
  }
  function renderRuntimeSummary() {
    const host = $("runtimeSummary");
    if (!host) return;
    const b = runtimeState.baseline || {};
    const envCount = (b.env || []).length;
    const rows = [
      ["Current", b.image || "—"],
      ["Command", commandToString(b.cmd) || "auto"],
      ["Env", envCount ? plural(envCount, "var") : "none"],
    ];
    host.innerHTML = "";
    for (const [k, v] of rows) {
      const row = el("div", "runtime-row");
      row.appendChild(el("span", "runtime-key", k));
      row.appendChild(el("span", "runtime-val", v));
      host.appendChild(row);
    }
  }
  function updateRuntimeDirty() {
    const dirtyEl = $("runtimeDirty");
    if (!dirtyEl) return;
    const b = runtimeState.baseline;
    if (!b) { dirtyEl.classList.add("hidden"); return; }
    const env = $("runtimeEnv").value.split(/\r?\n/).map((s) => s.trim()).filter(Boolean);
    const dirty = runtimeSelectedImage() !== b.image
      || $("runtimeCommand").value.trim() !== commandToString(b.cmd)
      || env.join("\n") !== (b.env || []).join("\n");
    dirtyEl.classList.toggle("hidden", !dirty);
  }
  async function loadRuntimeInfo(c, force) {
    if (!c) return;
    const key = c.id + ":" + c.image;
    if (!force && runtimeState.loadedFor === key) return;
    setRuntimeError("");
    try {
      const info = await api("/api/apps/" + encodeURIComponent(c.id) + "/runtime");
      runtimeState.loadedFor = key;
      runtimeState.baseline = { image: info.image || "", cmd: info.cmd || [], env: info.env || [] };
      const title = info.runtime === "nodejs" ? "Node.js" : info.runtime === "python" ? "Python" : "Runtime";
      $("runtimeTitle").textContent = title + " settings";
      $("runtimeMeta").textContent = info.appDir || "";
      const sel = $("runtimeVersion");
      sel.innerHTML = "";
      for (const v of info.versions || []) {
        const o = el("option", null, friendlyRuntimeLabel(v));
        o.value = v;
        o.title = v;
        sel.appendChild(o);
      }
      const custom = el("option", null, "Custom image…");
      custom.value = "__custom__";
      sel.appendChild(custom);
      if ((info.versions || []).includes(info.image)) {
        sel.value = info.image;
        $("runtimeCustomImage").value = "";
      } else {
        sel.value = "__custom__";
        $("runtimeCustomImage").value = info.image || "";
      }
      $("runtimeCustomImageRow").classList.toggle("hidden", sel.value !== "__custom__");
      $("runtimeCommand").value = commandToString(info.cmd);
      $("runtimeEnv").value = (info.env || []).join("\n");
      $("runtimeReinstall").checked = false;
      renderRuntimeSummary();
      updateRuntimeDirty();
    } catch (err) {
      setRuntimeError(err.message || "Could not load runtime settings");
    }
  }
  function collectRuntimePayload(reinstallOverride) {
    const image = runtimeSelectedImage();
    if (!image) throw new Error("Choose a runtime image.");
    const cmdRaw = $("runtimeCommand").value.trim();
    const cmd = cmdRaw ? splitCommand(cmdRaw) : [];
    const env = $("runtimeEnv").value.split(/\r?\n/).map((s) => s.trim()).filter(Boolean);
    const envErr = runtimeEnvError();
    if (envErr) throw new Error(envErr);
    const payload = { image, env, reinstall: reinstallOverride != null ? reinstallOverride : $("runtimeReinstall").checked, start: true };
    if (cmd.length) payload.cmd = cmd;
    return payload;
  }
  async function saveRuntime(reinstallOverride) {
    const c = state.selectedRow;
    if (!c) return;
    const save = $("runtimeSave"), btn2 = $("runtimeReinstallBtn");
    save.disabled = btn2.disabled = true;
    setRuntimeError("");
    try {
      const payload = collectRuntimePayload(reinstallOverride);
      const data = await api("/api/apps/" + encodeURIComponent(c.id) + "/runtime", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      runtimeState.loadedFor = "";
      runtimeState.baseline = null;
      updateRuntimeDirty();
      toast(payload.reinstall ? "Dependencies reinstalled and app restarted" : "Runtime updated: " + payload.image, "success");
      await loadContainers();
      const newId = (data && data.id) ? String(data.id).slice(0, 12) : c.id;
      openDrawer(newId, "runtime");
    } catch (err) {
      setRuntimeError(err.message || "Could not update runtime");
    } finally {
      save.disabled = btn2.disabled = false;
    }
  }
  /* ================== END DELETE & RUNTIME CONTROLS ================== */
  function renderTable() {
    const rows = visibleRows();
    $("count").textContent = plural(rows.length, "container") + (rows.length !== state.rows.length ? " of " + state.rows.length : "");
    $("loading").classList.toggle("hidden", state.initialLoaded);
    $("tableWrap").classList.toggle("hidden", !state.initialLoaded || rows.length === 0);
    $("empty").classList.toggle("hidden", !state.initialLoaded || rows.length > 0);
    if (!state.initialLoaded || rows.length === 0) {
      const filtering = !!(state.filter.trim() || state.stateFilter !== "all" || state.projectFilter || state.myAppsFilter);
      $("emptyTitle").textContent = state.lastError ? "Cannot reach Docker" : filtering ? "No matching containers" : "No containers on this engine";
      $("emptyText").textContent = state.lastError
        ? state.lastError
        : filtering
          ? "Try a different search term or clear the active filters."
          : "Start a container with Docker or Compose and it will appear here automatically.";
      $("emptyClearBtn").classList.toggle("hidden", !filtering);
    }

    const key = JSON.stringify({
      filter: state.filter, sf: state.stateFilter, pf: state.projectFilter,
      myApps: state.myAppsFilter, sort: state.sort, density: state.density,
      cols: [state.showImage, state.showPorts],
      busy: state.busyId + ":" + state.busyAction, sel: state.selectedId,
      rows: rows.map((r) => [r.id, r.state, r.status, r.name, r.image, r.ports, r.labels]),
    });
    if (state.lastRenderKey === key) return;
    state.lastRenderKey = key;

    const active = document.activeElement;
    const focusKey = active && active.dataset && active.dataset.focusKey;
    const tbody = $("rows");
    tbody.innerHTML = "";
    for (const c of rows) tbody.appendChild(buildRow(c));
    if (focusKey) {
      const next = tbody.querySelector('[data-focus-key="' + CSS.escape(focusKey) + '"]');
      if (next) next.focus({ preventScroll: true });
    }
  }

  function buildRow(c) {
    const tr = el("tr", "container-row");
    tr.dataset.id = c.id;
    tr.dataset.focusKey = "row:" + c.id;
    tr.tabIndex = 0;
    tr.setAttribute("aria-label", c.name + ", " + c.state);
    if (state.selectedId === c.id) tr.classList.add("selected");
    tr.addEventListener("click", (e) => {
      if (e.target.closest("button, a")) return;
      openDrawer(c.id);
    });
    tr.addEventListener("keydown", (e) => {
      if (e.target !== tr || (e.key !== "Enter" && e.key !== " ")) return;
      e.preventDefault();
      openDrawer(c.id);
    });

    /* Name */
    const nameTd = el("td", "cell-name");
    const nameCell = el("div", "name-cell");
    const avatar = el("span", "container-avatar");
    avatar.appendChild(icon("box"));
    nameCell.appendChild(avatar);
    const nameMain = el("div", "name-main");
    const nameBtn = btn("name-link", c.name, "Open " + c.name, (e) => { e.stopPropagation(); openDrawer(c.id); });
    nameBtn.dataset.focusKey = "name:" + c.id;
    nameMain.appendChild(nameBtn);
    const nameSub = el("div", "name-sub");
    const idBtn = btn("id-copy", c.id.slice(0, 12), "Copy container ID", (e) => { e.stopPropagation(); copyText(c.id, "Container ID copied"); });
    idBtn.appendChild(icon("copy"));
    idBtn.dataset.focusKey = "id:" + c.id;
    nameSub.appendChild(idBtn);
    const project = projectOf(c);
    if (project) nameSub.appendChild(el("span", "project-chip", project));
    nameMain.appendChild(nameSub);
    nameCell.appendChild(nameMain);
    nameTd.appendChild(nameCell);
    tr.appendChild(nameTd);

    /* State */
    const stateTd = el("td", "cell-state");
    stateTd.appendChild(el("span", badgeClass(c), c.state));
    if (c.status) {
      const sub = el("span", "state-cell-sub" + (isFailedExit(c) ? " exit-error" : ""), c.status);
      sub.title = c.status;
      stateTd.appendChild(sub);
    }
    tr.appendChild(stateTd);

    /* Image */
    const imgTd = el("td", "cell-img");
    const img = el("div", "image-name", c.image || "—");
    img.title = c.image || "";
    imgTd.appendChild(img);
    tr.appendChild(imgTd);

    /* Ports */
    const portsTd = el("td", "cell-ports");
    const wrap = el("div", "ports-cell");
    const ports = Array.isArray(c.ports) ? c.ports : [];
    const shown = ports.slice(0, 3);
    for (const p of shown) wrap.appendChild(buildPortChip(p));
    if (ports.length > 3) wrap.appendChild(el("span", "port-more", "+" + (ports.length - 3) + " more"));
    if (!ports.length) wrap.appendChild(el("span", "muted-text", "—"));
    portsTd.appendChild(wrap);
    tr.appendChild(portsTd);

    /* Actions */
    const actionsTd = el("td", "cell-actions");
    const actions = el("div", "row-actions");
    const s = String(c.state || "").toLowerCase();
    const busy = state.busyId === c.id;
    const act = (name, label, title, iconName, cls) => {
      const b = btn("action-btn action-" + name + (cls ? " " + cls : ""), label, title, (e) => {
        e.stopPropagation();
        runAction(c.id, name);
      }, iconName);
      b.disabled = busy;
      if (busy && state.busyAction === name) b.classList.add("spin");
      b.dataset.focusKey = "act:" + name + ":" + c.id;
      return b;
    };
    if (s === "running" || s === "paused" || s === "restarting") {
      actions.appendChild(act("stop", null, "Stop", "stop"));
      actions.appendChild(act("restart", null, "Restart", "restart"));
      if (s === "running") actions.appendChild(act("pause", null, "Pause", "pause"));
      else actions.appendChild(act("unpause", null, "Resume", "play"));
    } else {
      actions.appendChild(act("start", null, "Start", "play", "action-start"));
    }
    const logsBtn = btn("action-btn action-logs", "Logs", "Container details & logs", (e) => { e.stopPropagation(); openDrawer(c.id, "logs"); }, "terminal");
    logsBtn.dataset.focusKey = "logs:" + c.id;
    actions.appendChild(logsBtn);
    actionsTd.appendChild(actions);
    tr.appendChild(actionsTd);
    return tr;
  }

  function parsePort(raw) {
    const s = String(raw || "");
    const parts = s.split("->");
    const right = parts[parts.length - 1] || "";
    const slash = right.indexOf("/");
    const privatePort = slash >= 0 ? right.slice(0, slash) : right;
    const type = slash >= 0 ? right.slice(slash + 1) : "";
    let ip = "", publicPort = "";
    if (parts.length > 1) {
      const left = parts[0];
      const colon = left.lastIndexOf(":");
      if (colon >= 0) {
        ip = left.slice(0, colon).replace(/^\[|\]$/g, "");
        publicPort = left.slice(colon + 1);
      } else {
        publicPort = left;
      }
    }
    return { ip, publicPort, privatePort, type };
  }

  function portOpenUrl(p) {
    if (!p.publicPort || (p.type && p.type.toLowerCase() !== "tcp")) return "";
    let host = p.ip;
    if (!host || host === "0.0.0.0" || host === "::" || host === "[::]") {
      host = (state.engine && state.engine.hostname) || "";
    }
    if (!host || host === "local") host = location.hostname;
    if (!host) return "";
    if (host.includes(":") && !host.startsWith("[")) host = "[" + host + "]";
    return "http://" + host + ":" + p.publicPort;
  }

  function buildPortChip(raw) {
    const p = parsePort(raw);
    const row = el("span", "port-row");
    if (p.publicPort) {
      row.appendChild(el("span", "port-chip port-public", p.publicPort));
      row.appendChild(el("span", "port-arrow", "→"));
    }
    row.appendChild(el("span", "port-chip", p.privatePort || "—"));
    if (p.type) row.appendChild(el("span", "port-proto", "/" + p.type.toLowerCase()));
    const url = portOpenUrl(p);
    if (url) {
      const open = el("a", "port-open");
      open.href = url;
      open.target = "_blank";
      open.rel = "noopener noreferrer";
      open.title = "Open " + url;
      open.appendChild(icon("arrow-up-right"));
      open.addEventListener("click", (e) => e.stopPropagation());
      row.appendChild(open);
    }
    return row;
  }

  /* ---------- sidebar ---------- */

  function openSidebar() {
    $("sidebar").classList.add("is-open");
    $("sidebarBackdrop").classList.remove("hidden");
    $("menuBtn").setAttribute("aria-expanded", "true");
    document.body.classList.add("sidebar-open");
    $("sidebarClose").focus();
  }

  function closeSidebar() {
    $("sidebar").classList.remove("is-open");
    $("sidebarBackdrop").classList.add("hidden");
    $("menuBtn").setAttribute("aria-expanded", "false");
    document.body.classList.remove("sidebar-open");
  }

  /* ---------- theme ---------- */

  function applyTheme(light) {
    document.documentElement.classList.toggle("theme-light", light);
    document.documentElement.style.colorScheme = light ? "light" : "dark";
    $("themeIconUse").setAttribute("href", light ? "#i-moon" : "#i-sun");
    $("themeToggle").title = light ? "Switch to dark theme" : "Switch to light theme";
  }

  function toggleTheme() {
    const light = !document.documentElement.classList.contains("theme-light");
    try { localStorage.setItem("dashboard-theme", light ? "light" : "dark"); } catch (_) {}
    applyTheme(light);
  }

  /* ---------- drawer ---------- */

  function syncSelectedRow() {
    if (!state.selectedId) return;
    const c = state.rows.find((r) => r.id === state.selectedId);
    state.selectedRow = c || null;
    if (!c && state.drawer.open) $("drawerMissingNotice").classList.remove("hidden");
    else $("drawerMissingNotice").classList.add("hidden");
  }

  function openDrawer(id, tab) {
    const c = state.rows.find((r) => r.id === id);
    if (!c && !state.drawer.open) return;
    state.selectedId = id;
    state.selectedRow = c || null;
    state.drawer.open = true;
    state.drawer.tab = tab || state.drawer.tab || "overview";
    if (location.hash !== "#container=" + id) history.replaceState(null, "", "#container=" + id);
    $("drawerMissingNotice").classList.toggle("hidden", !!c);
    $("drawerBackdrop").classList.remove("hidden");
    $("logModal").classList.remove("hidden");
    document.body.classList.add("drawer-open");
    requestAnimationFrame(() => {
      $("drawerBackdrop").classList.add("is-open");
      $("logModal").classList.add("is-open");
    });
    renderDrawer();
    if (state.drawer.tab === "logs") startLogStream();
    else stopLogStream();
    if (state.drawer.tab === "runtime") loadRuntimeInfo(state.selectedRow);
    $("logClose").focus();
  }

  function closeDrawer() {
    if (!state.drawer.open) return;
    if (!$("deleteAppModal").classList.contains("hidden")) closeDeleteApp();
    state.drawer.open = false;
    state.selectedId = null;
    state.selectedRow = null;
    stopLogStream();
    if (location.hash.startsWith("#container=")) history.replaceState(null, "", location.pathname + location.search);
    $("drawerBackdrop").classList.remove("is-open");
    $("logModal").classList.remove("is-open");
    document.body.classList.remove("drawer-open");
    setTimeout(() => {
      if (!state.drawer.open) {
        $("drawerBackdrop").classList.add("hidden");
        $("logModal").classList.add("hidden");
      }
    }, 220);
    state.lastRenderKey = "";
    render();
  }

  function setDrawerTab(tab) {
    state.drawer.tab = tab;
    renderDrawer();
    if (tab === "logs") startLogStream();
    else stopLogStream();
    if (tab === "runtime" && state.selectedRow) loadRuntimeInfo(state.selectedRow);
  }

  function renderDrawer() {
    const c = state.selectedRow;
    if (!c) {
      $("logTitle").textContent = "Container";
      $("drawerStateBadge").textContent = "missing";
      $("drawerStateBadge").className = "badge exited";
      $("drawerStatusLine").textContent = "";
      $("drawerShortId").textContent = (state.selectedId || "—").slice(0, 12);
      $("drawerImage").textContent = "—";
      $("drawerOpenLink").classList.add("hidden");
      $("drawerProject").classList.add("hidden");
      $("drawerLifecycle").innerHTML = "";
      $("overviewContent").textContent = "This container is no longer listed on the Docker engine.";
      return;
    }
    $("logTitle").textContent = c.name;
    $("drawerStateBadge").textContent = c.state;
    $("drawerStateBadge").className = badgeClass(c);
    $("drawerStatusLine").textContent = c.status || "";
    $("drawerShortId").textContent = c.id.slice(0, 12);
    $("drawerImage").textContent = c.image || "—";
    const portUrls = (c.ports || []).map((p) => portOpenUrl(parsePort(p))).filter(Boolean);
    const openLink = $("drawerOpenLink");
    if (portUrls.length) {
      openLink.href = portUrls[0];
      openLink.title = "Open " + portUrls[0];
      openLink.classList.remove("hidden");
    } else {
      openLink.classList.add("hidden");
    }
    const project = projectOf(c);
    $("drawerProject").textContent = project;
    $("drawerProject").classList.toggle("hidden", !project);
    renderDrawerLifecycle(c);
    renderOverview(c);

    const canRuntime = runtimeVisibleFor(c);
    $("runtimeTab").classList.toggle("hidden", !canRuntime);
    if (!canRuntime && state.drawer.tab === "runtime") state.drawer.tab = "overview";
    $("runtimeTab").textContent = (c.labels || {})["tigerdoc.runtime"] === "python" ? "Python" : "Node.js";
    $("runtimeMeta").textContent = (c.labels || {})["tigerdoc.appdir"] || "";
    renderRuntimeSummary();
    updateRuntimeDirty();

    $("overviewTab").classList.toggle("active", state.drawer.tab === "overview");
    $("overviewTab").setAttribute("aria-selected", String(state.drawer.tab === "overview"));
    $("runtimeTab").classList.toggle("active", state.drawer.tab === "runtime");
    $("runtimeTab").setAttribute("aria-selected", String(state.drawer.tab === "runtime"));
    $("logsTab").classList.toggle("active", state.drawer.tab === "logs");
    $("logsTab").setAttribute("aria-selected", String(state.drawer.tab === "logs"));
    $("overviewPanel").classList.toggle("hidden", state.drawer.tab !== "overview");
    $("runtimePanel").classList.toggle("hidden", state.drawer.tab !== "runtime");
    $("logsPanel").classList.toggle("hidden", state.drawer.tab !== "logs");
    $("drawerExpandBtn").innerHTML = "";
    $("drawerExpandBtn").appendChild(icon(state.drawer.fullscreen ? "minimize" : "maximize"));
    $("logModal").classList.toggle("drawer-fullscreen", state.drawer.fullscreen);
    updateLogControls();
  }

  function renderDrawerLifecycle(c) {
    const host = $("drawerLifecycle");
    host.innerHTML = "";
    const s = String(c.state || "").toLowerCase();
    const busy = state.busyId === c.id;
    const makeBtn = (action, label, iconName, cls) => {
      const b = btn("btn btn-sm " + (cls || ""), label, label, () => runAction(c.id, action), iconName);
      b.disabled = busy;
      if (busy && state.busyAction === action) b.querySelector(".icon").classList.add("spin");
      return b;
    };
    if (s === "running" || s === "paused" || s === "restarting") {
      host.appendChild(makeBtn("stop", "Stop", "stop"));
      host.appendChild(makeBtn("restart", "Restart", "restart"));
      host.appendChild(s === "running" ? makeBtn("pause", "Pause", "pause") : makeBtn("unpause", "Resume", "play"));
    } else {
      host.appendChild(makeBtn("start", "Start", "play"));
    }
    const del = btn("btn btn-sm btn-danger", "Delete", "Delete app (and optionally its files)", () => openDeleteApp(c), "trash");
    del.disabled = busy;
    host.appendChild(del);
    host.appendChild(el("span", "drawer-state-note", c.status || s));
  }

  function renderOverview(c) {
    const host = $("overviewContent");
    host.innerHTML = "";

    const infoCard = el("div", "ov-card");
    infoCard.appendChild(el("div", "ov-card-head", "Container"));
    const infoBody = el("div", "ov-card-body");
    const table = el("table", "kv-table");
    const kv = (k, v, copyable) => {
      const tr = el("tr");
      tr.appendChild(el("td", "k", k));
      const td = el("td", "v");
      const text = v == null || v === "" ? "—" : String(v);
      if (copyable && text !== "—") {
        const wrap = el("span", "kv-value-wrap");
        wrap.appendChild(el("span", null, text));
        wrap.appendChild(btn("kv-copy", null, "Copy " + k, () => copyText(text, k + " copied"), "copy"));
        td.appendChild(wrap);
      } else {
        td.textContent = text;
      }
      tr.appendChild(td);
      table.appendChild(tr);
    };
    kv("ID", c.id);
    kv("State", c.state + (c.status ? " (" + c.status + ")" : ""));
    kv("Image", c.image, true);
    kv("Command", c.command, true);
    kv("Created", c.created);
    infoBody.appendChild(table);
    infoCard.appendChild(infoBody);
    host.appendChild(infoCard);

    const ports = Array.isArray(c.ports) ? c.ports : [];
    if (ports.length) {
      const portCard = el("div", "ov-card");
      portCard.appendChild(el("div", "ov-card-head", "Ports"));
      const portBody = el("div", "ov-card-body");
      for (const raw of ports) {
        const p = parsePort(raw);
        const row = el("div", "ov-port-row");
        row.appendChild(buildPortChip(raw));
        const meta = [p.ip, p.type && p.type.toUpperCase()].filter(Boolean).join(" · ");
        if (meta) row.appendChild(el("div", "ov-port-meta", meta));
        portBody.appendChild(row);
      }
      portCard.appendChild(portBody);
      host.appendChild(portCard);
    }

    const labels = c.labels || {};
    const keys = Object.keys(labels).sort();
    if (keys.length) {
      const labelCard = el("div", "ov-card");
      labelCard.appendChild(el("div", "ov-card-head", "Labels (" + keys.length + ")"));
      const labelBody = el("div", "ov-card-body");
      for (const k of keys) {
        const row = el("div", "label-row");
        row.appendChild(el("div", "label-key", k));
        row.appendChild(el("div", "label-val", String(labels[k])));
        labelBody.appendChild(row);
      }
      labelCard.appendChild(labelBody);
      host.appendChild(labelCard);
    }
  }

  /* ---------- ANSI-safe log rendering ---------- */

  const ANSI_RE = /\x1b\[([0-9;]*)m/g;

  function ansiSegmentClass(code) {
    if (!code) return "";
    const parts = code.split(";").map((x) => parseInt(x, 10) || 0);
    const classes = [];
    for (let i = 0; i < parts.length; i++) {
      const n = parts[i];
      if (n === 1) classes.push("ansi-bold");
      else if (n === 2) classes.push("ansi-dim");
      else if (n === 3) classes.push("ansi-italic");
      else if (n === 4) classes.push("ansi-underline");
      else if (n === 0) return "";
      else if (n >= 30 && n <= 37) classes.push("ansi-fg-" + n);
      else if (n >= 90 && n <= 97) classes.push("ansi-fg-" + n);
      else if (n >= 40 && n <= 47) classes.push("ansi-bg-" + n);
      else if (n === 38 || n === 48) {
        const mode = parts[i + 1];
        if (mode === 5 && parts[i + 2] != null) {
          i += 2;
          classes.push(ansi256Class(n, parts[i]));
        } else if (mode === 2 && parts[i + 2] != null && parts[i + 3] != null && parts[i + 4] != null) {
          i += 4;
          const hex = [parts[i - 2], parts[i - 1], parts[i]].map((v) => Math.min(255, Math.max(0, v)).toString(16).padStart(2, "0")).join("");
          classes.push(ansiColorClass(n, "#" + hex));
        }
      }
    }
    return classes.join(" ");
  }

  function ansi256Class(base, idx) {
    let color;
    if (idx < 8) color = ["#4b5263", "#f87171", "#4ade80", "#facc15", "#60a5fa", "#c084fc", "#22d3ee", "#e5e7eb"][idx];
    else if (idx < 16) color = ["#6b7280", "#fca5a5", "#86efac", "#fde047", "#93c5fd", "#d8b4fe", "#67e8f9", "#ffffff"][idx - 8];
    else if (idx < 232) {
      const k = idx - 16;
      const level = (v) => (v === 0 ? 0 : 55 + v * 40);
      color = "#" + [Math.floor(k / 36), Math.floor(k / 6) % 6, k % 6].map((v) => level(v).toString(16).padStart(2, "0")).join("");
    } else {
      const v = 8 + (idx - 232) * 10;
      color = "#" + v.toString(16).padStart(2, "0").repeat(3);
    }
    return ansiColorClass(base, color);
  }

  const ansiStyles = new Map();
  function ansiColorClass(base, color) {
    const key = base + ":" + color;
    let cls = ansiStyles.get(key);
    if (!cls) {
      cls = "ansi-custom-" + ansiStyles.size;
      const prop = base === 38 ? "color" : "background-color";
      const style = document.createElement("style");
      style.textContent = "." + cls + " { " + prop + ": " + color + " !important; }";
      document.head.appendChild(style);
      ansiStyles.set(key, cls);
    }
    return cls;
  }

  function appendAnsiText(parent, text, baseClass) {
    let pos = 0;
    let cls = "";
    ANSI_RE.lastIndex = 0;
    let m;
    while ((m = ANSI_RE.exec(text)) !== null) {
      if (m.index > pos) parent.appendChild(el("span", cls || baseClass || null, text.slice(pos, m.index)));
      cls = ansiSegmentClass(m[1]);
      pos = ANSI_RE.lastIndex;
    }
    if (pos < text.length) parent.appendChild(el("span", cls || baseClass || null, text.slice(pos)));
  }

  function buildLogLine(entry) {
    const looksErr = entry.kind === "err"
      || (entry.kind === "log" && /\b(error|failed|fatal|exception)\b/i.test(entry.text));
    const line = el("span", "line" + (entry.kind === "sys" ? " sys" : looksErr ? " err" : ""));
    let text = entry.text;
    if (state.drawer.timestamps && entry.kind === "log" && /^\d{4}-\d{2}-\d{2}T/.test(text)) {
      const sp = text.indexOf(" ");
      if (sp > 0) {
        line.appendChild(el("span", "log-ts", text.slice(0, sp)));
        text = text.slice(sp);
      }
    }
    appendAnsiText(line, text);
    return line;
  }

  function updateLogEmptyOverlay() {
    const L = state.drawer;
    $("logEmptyOverlay").classList.toggle("hidden", L.entries.length > 0 || L.status === "error");
  }

  function updateLogFooter() {
    const L = state.drawer;
    const q = L.filter.trim().toLowerCase();
    $("logLineCount").textContent = plural(L.entries.length, "line");
    $("logTrimNotice").textContent = L.trimmed ? "(" + L.trimmed + " older lines trimmed)" : "";
    const match = $("logMatchCount");
    match.textContent = q ? L.matchCount + "/" + L.entries.length : "";
    match.classList.toggle("hidden", !q);
    $("logJump").classList.toggle("hidden", L.nearBottom || !L.entries.length);
    const live = !!L.ws && L.ws.readyState === WebSocket.OPEN;
    $("tabLiveDot").classList.toggle("hidden", !(live && L.follow));
    const pill = $("logStatusPill");
    pill.className = "log-status" + (L.status === "live" ? " live" : L.status === "error" ? " error" : "");
    $("liveDot").className = "dot " + (L.status === "live" ? "ok" : L.status === "error" ? "err" : "connecting");
    $("logStatusText").textContent =
      L.status === "live" ? (L.follow ? "Live" : "Connected (paused)") :
      L.status === "error" ? "Disconnected · click to retry" :
      L.status === "done" ? "Stream ended" : "Connecting…";
    updateLogEmptyOverlay();
  }

  function applyLogFilter() {
    const L = state.drawer;
    const q = L.filter.trim().toLowerCase();
    let hits = 0;
    for (const line of $("logOutput").children) {
      const hit = !q || line.textContent.toLowerCase().includes(q);
      line.classList.toggle("filter-hit", !!q && hit);
      line.classList.toggle("filter-out", !hit);
      if (hit) hits++;
    }
    L.matchCount = hits;
    updateLogFooter();
    if (L.follow && L.nearBottom) $("logScroll").scrollTop = $("logScroll").scrollHeight;
  }

  function updateLogControls() {
    $("logTail").value = state.drawer.tail;
    $("logFollow").checked = state.drawer.follow;
    $("logTs").checked = state.drawer.timestamps;
    $("logWrap").checked = state.drawer.wrap;
    $("logOutput").classList.toggle("no-wrap", !state.drawer.wrap);
  }

  function resetLogBuffer() {
    const L = state.drawer;
    L.buf = "";
    L.entries = [];
    L.trimmed = 0;
    L.matchCount = 0;
    $("logOutput").innerHTML = "";
    updateLogFooter();
  }

  function logKey() {
    const L = state.drawer;
    return [state.selectedId, L.tail, L.timestamps].join(":");
  }

  function appendLogEntry(text, kind) {
    const L = state.drawer;
    const out = $("logOutput");
    const dropOldest = () => {
      if (!out.firstChild) return;
      if (out.firstChild.classList.contains("filter-hit")) L.matchCount--;
      out.removeChild(out.firstChild);
      L.entries.shift();
      L.trimmed++;
    };
    while (L.entries.length >= MAX_LOG_LINES) dropOldest();
    const entry = { text: String(text), kind: kind || "log" };
    L.entries.push(entry);
    const line = buildLogLine(entry);
    const q = L.filter.trim().toLowerCase();
    const hit = !q || entry.text.toLowerCase().includes(q);
    if (q) {
      line.classList.toggle("filter-hit", hit);
      line.classList.toggle("filter-out", !hit);
      if (hit) L.matchCount++;
    }
    out.appendChild(line);
    while (out.textContent.length > MAX_LOG_CHARS && out.firstChild) dropOldest();
    if (L.follow && L.nearBottom) {
      const sc = $("logScroll");
      sc.scrollTop = sc.scrollHeight;
    }
    updateLogFooter();
  }

  function flushPartialLog() {
    const L = state.drawer;
    if (!L.buf) return;
    appendLogEntry(L.buf.replace(/\r$/, ""), "log");
    L.buf = "";
  }

  function handleLogFrame(data, generation) {
    const L = state.drawer;
    if (!state.drawer.open || generation !== L.generation) return;
    if (typeof data !== "string") return;
    if (data.startsWith("error: ")) {
      flushPartialLog();
      appendLogEntry(data, "err");
      L.status = "error";
      updateLogFooter();
      return;
    }
    if (data.endsWith("\n")) {
      L.buf += data.slice(0, -1);
      appendLogEntry(L.buf.replace(/\r$/, ""), "log");
      L.buf = "";
    } else {
      L.buf += data;
    }
  }

  function stopLogStream() {
    const L = state.drawer;
    L.generation++;
    if (L.reconnectTimer) { clearTimeout(L.reconnectTimer); L.reconnectTimer = null; }
    if (L.ws) {
      try { L.ws.onopen = L.ws.onmessage = L.ws.onerror = L.ws.onclose = null; L.ws.close(); } catch (_) {}
      L.ws = null;
    }
    L.status = "idle";
    updateLogFooter();
  }

  function startLogStream() {
    const L = state.drawer;
    if (!state.drawer.open || !state.selectedId) return;
    stopLogStream();
    const generation = L.generation;
    const previousKey = L.lastKey;
    const key = logKey();
    if (key !== previousKey) {
      resetLogBuffer();
      L.lastKey = key;
    }
    L.status = "connecting";
    updateLogFooter();
    const proto = location.protocol === "https:" ? "wss:" : "ws:";
    const params = new URLSearchParams({ id: state.selectedId, tail: L.tail });
    if (L.follow) params.set("follow", "1");
    if (L.timestamps) params.set("timestamps", "1");
    const ws = new WebSocket(proto + "//" + location.host + "/ws/logs?" + params.toString());
    L.ws = ws;
    ws.onopen = () => {
      if (generation !== L.generation) return;
      L.status = "live";
      updateLogFooter();
    };
    ws.onmessage = (ev) => handleLogFrame(ev.data, generation);
    ws.onerror = () => {
      if (generation !== L.generation) return;
      flushPartialLog();
      L.status = "error";
      updateLogFooter();
    };
    ws.onclose = (ev) => {
      if (generation !== L.generation) return;
      flushPartialLog();
      if (L.status !== "error") L.status = ev.wasClean ? "done" : "error";
      updateLogFooter();
      if (!ev.wasClean) scheduleLogReconnect(generation);
    };
  }

  function scheduleLogReconnect(generation) {
    const L = state.drawer;
    if (L.reconnectTimer || generation !== L.generation || !state.drawer.open || state.drawer.tab !== "logs") return;
    L.reconnectTimer = setTimeout(() => {
      L.reconnectTimer = null;
      if (generation === L.generation && state.drawer.open && state.drawer.tab === "logs") startLogStream();
    }, 2500);
  }

  function getDrawerFocusables() {
    return focusablesIn($("logModal"));
  }

  function focusablesIn(root) {
    if (!root) return [];
    return Array.from(root.querySelectorAll("button, input, select, textarea, a[href], summary, [tabindex]")).filter((el) => {
      if (el.disabled || el.closest(".hidden")) return false;
      if (el.tabIndex < 0) return false;
      if (el.getAttribute("aria-hidden") === "true") return false;
      const style = getComputedStyle(el);
      if (style.display === "none" || style.visibility === "hidden") return false;
      const r = el.getBoundingClientRect();
      return r.width > 0 || r.height > 0 || el === document.activeElement;
    });
  }

  function trapFocus(e, root) {
    if (!root || root.classList.contains("hidden")) return;
    const focusables = focusablesIn(root);
    if (!focusables.length) { e.preventDefault(); root.focus(); return; }
    const first = focusables[0];
    const last = focusables[focusables.length - 1];
    const active = document.activeElement;
    const outside = !active || active === document.body || active === root || !root.contains(active);
    if (e.shiftKey && (active === first || outside)) {
      e.preventDefault();
      last.focus();
    } else if (!e.shiftKey && (active === last || outside)) {
      e.preventDefault();
      first.focus();
    }
  }

  function trapDrawerFocus(e) {
    trapFocus(e, $("logModal"));
  }

  function openModal(modal, focusTarget) {
    if (!modal) return;
    modalFocus.returnTo = document.activeElement;
    modalFocus.active = modal;
    modal.classList.remove("hidden");
    document.body.classList.add("modal-open");
    (focusTarget || focusablesIn(modal)[0] || modal).focus();
  }

  function closeModal(modal) {
    if (!modal) return;
    modal.classList.add("hidden");
    const otherOpen = ["addAppModal", "deleteAppModal"].some((id) => {
      const m = $(id);
      return m && m !== modal && !m.classList.contains("hidden");
    });
    if (!otherOpen) document.body.classList.remove("modal-open");
    if (modalFocus.active === modal) {
      modalFocus.active = null;
      const back = modalFocus.returnTo;
      modalFocus.returnTo = null;
      if (back && back !== document.body && back.isConnected && !back.closest(".hidden")) back.focus();
      else if (state.drawer.open) $("logClose").focus();
      else $("addAppBtn").focus();
    }
  }

  function isTypingTarget(el) {
    if (!el) return false;
    const tag = el.tagName;
    return tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || el.isContentEditable;
  }

  /* ---------- events ---------- */

  function clearFilters() {
    state.filter = "";
    state.stateFilter = "all";
    state.projectFilter = "";
    state.myAppsFilter = false;
    $("search").value = "";
    render();
  }

  function loadViewPrefs() {
    const sort = readPref("dashboard-sort", { key: "name", dir: "asc" });
    if (sort && ["name", "state", "image", "ports"].includes(sort.key)) {
      state.sort = { key: sort.key, dir: sort.dir === "desc" ? "desc" : "asc" };
    }
    state.density = readPref("dashboard-density", "comfortable") === "compact" ? "compact" : "comfortable";
    const cols = readPref("dashboard-cols", { image: true, ports: true });
    if (cols && typeof cols === "object") {
      state.showImage = cols.image !== false;
      state.showPorts = cols.ports !== false;
    }
  }

  function bind() {
    $("brandLink").addEventListener("click", (e) => { e.preventDefault(); clearFilters(); closeSidebar(); });
    $("menuBtn").addEventListener("click", openSidebar);
    $("sidebarClose").addEventListener("click", closeSidebar);
    $("sidebarBackdrop").addEventListener("click", closeSidebar);
    $("themeToggle").addEventListener("click", toggleTheme);
    $("refreshBtn").addEventListener("click", () => {
      const b = $("refreshBtn");
      const use = b.querySelector("use");
      use.setAttribute("href", "#i-refresh");
      b.querySelector(".icon").classList.add("spin");
      loadContainers().finally(() => b.querySelector(".icon").classList.remove("spin"));
    });
    $("statusRetry").addEventListener("click", () => loadContainers());
    $("statusDismiss").addEventListener("click", hideStatus);

    document.querySelectorAll("[data-state-filter]").forEach((b) => {
      b.addEventListener("click", () => {
        state.stateFilter = b.dataset.stateFilter;
        state.projectFilter = "";
        closeSidebar();
        render();
      });
    });
    document.querySelectorAll("[data-state]").forEach((b) => {
      b.addEventListener("click", () => {
        state.stateFilter = b.dataset.state;
        state.projectFilter = "";
        state.myAppsFilter = false;
        render();
      });
    });
    document.querySelectorAll("[data-stat]").forEach((b) => {
      b.addEventListener("click", () => {
        if (b.dataset.stat === "apps") state.myAppsFilter = !state.myAppsFilter;
        else { state.stateFilter = b.dataset.stat; state.myAppsFilter = false; }
        state.projectFilter = "";
        closeSidebar();
        render();
      });
    });
    document.querySelectorAll("[data-sort]").forEach((b) => {
      b.addEventListener("click", () => {
        const key = b.dataset.sort;
        state.sort = { key, dir: state.sort.key === key && state.sort.dir === "asc" ? "desc" : "asc" };
        writePref("dashboard-sort", state.sort);
        render();
      });
    });
    $("densityBtn").addEventListener("click", () => {
      state.density = state.density === "compact" ? "comfortable" : "compact";
      writePref("dashboard-density", state.density);
      render();
    });
    $("showImageBtn").addEventListener("click", () => {
      state.showImage = !state.showImage;
      writePref("dashboard-cols", { image: state.showImage, ports: state.showPorts });
      render();
    });
    $("showPortsBtn").addEventListener("click", () => {
      state.showPorts = !state.showPorts;
      writePref("dashboard-cols", { image: state.showImage, ports: state.showPorts });
      render();
    });
    $("search").addEventListener("input", (e) => { state.filter = e.target.value; render(); });
    $("searchClear").addEventListener("click", () => { state.filter = ""; $("search").value = ""; $("search").focus(); render(); });
    $("emptyClearBtn").addEventListener("click", clearFilters);

    $("logClose").addEventListener("click", closeDrawer);
    $("drawerBackdrop").addEventListener("click", closeDrawer);

    // add-app / delete / runtime wiring (easy to reverse)
    $("addAppBtn")?.addEventListener("click", openAddApp);
    $("addAppClose")?.addEventListener("click", closeAddApp);
    $("addAppCancel")?.addEventListener("click", closeAddApp);
    $("addAppBackdrop")?.addEventListener("click", closeAddApp);
    $("addAppForm")?.addEventListener("submit", submitAddApp);
    document.querySelectorAll("[data-addapp-mode]").forEach((tab) => {
      tab.addEventListener("click", () => setAddAppMode(tab.dataset.addappMode));
    });
    $("addAppFiles")?.addEventListener("change", (e) => updateAddAppFiles(e.target.files));
    $("addAppRuntime")?.addEventListener("change", () => { suggestImportPort(); updateAddAppUI(); });
    $("addAppHostPath")?.addEventListener("input", (e) => {
      if (!$("addAppName").value.trim()) {
        const guessed = suggestedAppName(e.target.value.trim().split(/[\\/]/).filter(Boolean).pop());
        if (guessed) $("addAppName").value = guessed;
      }
      updateAddAppUI();
    });
    $("addAppImage")?.addEventListener("input", () => { suggestImagePort(); updateAddAppUI(); });
    $("addAppPort")?.addEventListener("input", () => { addAppState.autoPort = false; updateAddAppUI(); });
    ["addAppName", "addAppContainerPort", "addAppRestart", "addAppStart", "addAppCommand", "addAppEnv"].forEach((id) => {
      $(id)?.addEventListener("input", updateAddAppUI);
      $(id)?.addEventListener("change", updateAddAppUI);
    });
    const dropzone = $("addAppDropzone");
    if (dropzone) {
      dropzone.addEventListener("dragover", (e) => { e.preventDefault(); dropzone.classList.add("drag-over"); });
      dropzone.addEventListener("dragleave", () => dropzone.classList.remove("drag-over"));
      dropzone.addEventListener("drop", (e) => {
        e.preventDefault();
        dropzone.classList.remove("drag-over");
        updateAddAppFiles(e.dataTransfer && e.dataTransfer.files);
      });
    }
    $("deleteAppClose")?.addEventListener("click", closeDeleteApp);
    $("deleteAppCancel")?.addEventListener("click", closeDeleteApp);
    $("deleteAppBackdrop")?.addEventListener("click", closeDeleteApp);
    $("deleteAppConfirm")?.addEventListener("click", confirmDeleteApp);
    $("deleteAppFiles")?.addEventListener("change", (e) => {
      $("deleteAppNote").textContent = e.target.checked
        ? "Container and app files will be deleted."
        : "Container only; app files are kept.";
    });
    $("runtimeTab")?.addEventListener("click", () => setDrawerTab("runtime"));
    $("runtimeReload")?.addEventListener("click", () => loadRuntimeInfo(state.selectedRow, true));
    $("runtimeSave")?.addEventListener("click", () => saveRuntime());
    $("runtimeReinstallBtn")?.addEventListener("click", () => saveRuntime(true));
    ["runtimeVersion", "runtimeCommand", "runtimeEnv", "runtimeCustomImage", "runtimeReinstall"].forEach((id) => {
      $(id)?.addEventListener("input", updateRuntimeDirty);
      $(id)?.addEventListener("change", () => {
        updateRuntimeDirty();
        if (id === "runtimeEnv") setRuntimeError(runtimeEnvError());
      });
    });
    $("runtimeEnv")?.addEventListener("blur", () => setRuntimeError(runtimeEnvError()));
    $("runtimeVersion")?.addEventListener("change", (e) => {
      $("runtimeCustomImageRow").classList.toggle("hidden", e.target.value !== "__custom__");
      if (e.target.value !== "__custom__") $("runtimeCustomImage").value = "";
    });
    $("drawerExpandBtn").addEventListener("click", () => {
      state.drawer.fullscreen = !state.drawer.fullscreen;
      renderDrawer();
    });
    $("drawerIdCopy").addEventListener("click", () => copyText(state.selectedId, "Container ID copied"));
    $("drawerImageCopy").addEventListener("click", () => copyText(state.selectedRow && state.selectedRow.image, "Image copied"));
    $("overviewTab").addEventListener("click", () => setDrawerTab("overview"));
    $("logsTab").addEventListener("click", () => setDrawerTab("logs"));
    $("logStatusPill").addEventListener("click", () => { if (state.drawer.status !== "live") startLogStream(); });
    $("logTail").addEventListener("change", (e) => { state.drawer.tail = e.target.value; startLogStream(); });
    $("logFollow").addEventListener("change", (e) => {
      state.drawer.follow = e.target.checked;
      if (state.drawer.follow && state.drawer.ws && state.drawer.ws.readyState === WebSocket.OPEN) {
        startLogStream();
      } else {
        updateLogFooter();
      }
    });
    $("logTs").addEventListener("change", (e) => { state.drawer.timestamps = e.target.checked; startLogStream(); });
    $("logWrap").addEventListener("change", (e) => {
      state.drawer.wrap = e.target.checked;
      $("logOutput").classList.toggle("no-wrap", !state.drawer.wrap);
      if (state.drawer.follow) $("logScroll").scrollTop = $("logScroll").scrollHeight;
    });
    $("logCopy").addEventListener("click", () => {
      copyText(state.drawer.entries.map((e) => e.text).join("\n"), "Logs copied");
    });
    $("logClear").addEventListener("click", () => {
      resetLogBuffer();
      announce("Logs cleared");
    });
    $("logFilter").addEventListener("input", (e) => {
      state.drawer.filter = e.target.value;
      applyLogFilter();
    });
    $("logJump").addEventListener("click", () => {
      const sc = $("logScroll");
      sc.scrollTop = sc.scrollHeight;
      state.drawer.nearBottom = true;
      updateLogFooter();
    });
    $("logScroll").addEventListener("scroll", () => {
      const sc = $("logScroll");
      state.drawer.nearBottom = sc.scrollHeight - sc.scrollTop - sc.clientHeight < 40;
      updateLogFooter();
    });

    document.addEventListener("keydown", (e) => {
      if (e.key === "Escape") {
        const deleteModal = $("deleteAppModal");
        if (deleteModal && !deleteModal.classList.contains("hidden")) { e.preventDefault(); closeDeleteApp(); return; }
        const addAppModal = $("addAppModal");
        if (addAppModal && !addAppModal.classList.contains("hidden")) { e.preventDefault(); closeAddApp(); return; }
        if (state.drawer.open) { e.preventDefault(); closeDrawer(); }
        else if ($("sidebar").classList.contains("is-open")) { e.preventDefault(); closeSidebar(); }
        else if (state.filter) { e.preventDefault(); state.filter = ""; $("search").value = ""; render(); }
        return;
      }
      if (e.key === "Tab" && modalFocus.active) { trapFocus(e, modalFocus.active); return; }
      if (e.key === "Tab" && state.drawer.open && $("deleteAppModal").classList.contains("hidden")) { trapDrawerFocus(e); return; }
      if (isTypingTarget(e.target) || e.ctrlKey || e.metaKey || e.altKey) return;
      if (e.key === "/") { e.preventDefault(); $("search").focus(); $("search").select(); }
      else if (e.key === "r" || e.key === "R") { e.preventDefault(); loadContainers(); }
    });

    window.addEventListener("hashchange", syncHash);
  }

  function syncHash() {
    const m = /^#container=([^&]+)/.exec(location.hash);
    const id = m ? decodeURIComponent(m[1]) : null;
    if (id && (state.drawer.open ? state.selectedId !== id : true)) openDrawer(id);
    else if (!id && state.drawer.open) closeDrawer();
  }

  function init() {
    applyTheme(document.documentElement.classList.contains("theme-light"));
    loadViewPrefs();
    bind();
    loadContainers().finally(() => {
      syncHash();
      state.refreshTimer = setInterval(() => {
        if (document.visibilityState === "visible" && !state.drawer.open) loadContainers();
      }, REFRESH_MS);
    });
  }

  init();
})();
