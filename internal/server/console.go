package server

import (
	"net/http"
	"strconv"
	"strings"
)

// consoleHTML is the management console. It is dependency-free, uses boxed
// tables only, and reads the JSON management endpoints.
const consoleHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>bili</title>
<script>
(function () {
  try {
    var theme = localStorage.getItem("bili.theme");
    if (theme === "light" || theme === "dark") document.documentElement.setAttribute("data-theme", theme);
  } catch (error) { /* ignore */ }
})();
</script>
<style>
  :root { color-scheme: light dark; --fg: #111; --bg: #fff; --line: #111; }
  @media (prefers-color-scheme: dark) {
    :root:not([data-theme="light"]) { color-scheme: dark; --fg: #e6e6e6; --bg: #111; --line: #555; }
  }
  :root[data-theme="dark"] { color-scheme: dark; --fg: #e6e6e6; --bg: #111; --line: #555; }
  :root[data-theme="light"] { color-scheme: light; --fg: #111; --bg: #fff; --line: #111; }
  body { margin: 24px; color: var(--fg); background: var(--bg); font: 13px/1.5 ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; }
  h1 { margin: 0; font-size: 18px; font-weight: normal; }
  h2 { margin: 0 0 8px; font-size: 13px; font-weight: normal; }
  .bar { display: flex; flex-wrap: wrap; align-items: center; gap: 12px; margin-bottom: 16px; }
  .bar .meta { flex: 1; min-width: 180px; }
  button { padding: 2px 8px; color: var(--fg); background: var(--bg); border: 1px solid var(--line); font: inherit; }
  main { display: grid; grid-template-columns: repeat(auto-fit, minmax(320px, 1fr)); gap: 12px; }
  .box { min-width: 0; padding: 10px; border: 1px solid var(--line); }
  .wide { grid-column: 1 / -1; }
  .metrics { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); border-top: 1px solid var(--line); border-left: 1px solid var(--line); }
  @media (max-width: 760px) { .metrics { grid-template-columns: repeat(2, minmax(0, 1fr)); } }
  .metric { padding: 8px; border-right: 1px solid var(--line); border-bottom: 1px solid var(--line); }
  .metric b { display: block; font-size: 18px; font-weight: normal; }
  .metric span { display: block; }
  .scroll { max-height: 360px; overflow: auto; }
  table { width: 100%; border-collapse: collapse; }
  th, td { padding: 3px 6px; text-align: left; vertical-align: top; border-bottom: 1px solid var(--line); }
  th { font-weight: normal; }
  tr:last-child td { border-bottom: 0; }
  pre { max-height: 320px; margin: 6px 0 0; overflow: auto; white-space: pre-wrap; word-break: break-word; }
  .logview { position: relative; height: 280px; margin-top: 6px; overflow-y: auto; overflow-x: hidden; border-top: 1px solid var(--line); }
  .logrows { position: relative; }
  .logline { position: absolute; left: 0; right: 0; height: 18px; line-height: 18px; white-space: pre; overflow: hidden; text-overflow: ellipsis; }
  .settings { display: flex; flex-wrap: wrap; align-items: center; gap: 12px; }
  .settings input { width: 12ch; padding: 2px 4px; color: var(--fg); background: var(--bg); border: 1px solid var(--line); font: inherit; }
  .settings input::-webkit-outer-spin-button, .settings input::-webkit-inner-spin-button { -webkit-appearance: none; margin: 0; }
  .settings input[type="number"] { -moz-appearance: textfield; appearance: textfield; }
  #set-path { margin: 0 0 8px; word-break: break-all; }
  a { color: var(--fg); }
</style>
</head>
<body>
<div class="bar"><h1>bili</h1><span class="meta" id="headline">-</span><button id="theme" type="button">theme: auto</button><button id="lang" type="button">Chinese</button><button id="mode" type="button" data-i18n="mode">mode</button><button id="refresh" type="button" data-i18n="refresh">refresh</button></div>
<main>
<section class="box wide"><h2 data-i18n="overview">overview</h2><div class="metrics" id="metrics">-</div></section>
<section class="box wide"><h2 data-i18n="upstreams">upstreams</h2><div id="upstreams">-</div></section>
<section class="box wide"><h2 data-i18n="emergency">emergency compression</h2><div id="emergency">-</div></section>
<section class="box wide"><h2 data-i18n="requests">requests</h2><div id="requests">-</div></section>
<section class="box wide"><h2 data-i18n="logs">logs</h2><div id="loghead">-</div><div id="logview" class="logview"><div id="logrows"></div></div></section>
<section class="box wide"><h2 data-i18n="api">api</h2><div><a href="/__bili/health">health</a> <a href="/__bili/stats">stats</a> <a href="/__bili/upstreams">upstreams</a> <a href="/__bili/logs">logs</a></div></section>
<section class="box wide"><h2 data-i18n="settings">settings</h2><div class="meta" id="set-path">-</div><div class="settings"><label><span data-i18n="agentRetention">agent retention (ms)</span> <input id="set-retention" type="number" min="1000" max="600000" step="1000" inputmode="numeric"></label><label><span data-i18n="contextTarget">target K (tokens)</span> <input id="set-target" type="number" min="1024" max="4000000" step="1024" inputmode="numeric"></label><button id="set-save" type="button" data-i18n="save">save</button><span class="meta" id="set-note"></span></div></section>
</main>
<script>
(function () {
  "use strict";

  var DICT = __BILI_I18N__;

  var saved = null;
  try { saved = localStorage.getItem("bili.lang"); } catch (error) { saved = null; }
  var LANG = saved === "zh" || saved === "en" ? saved : ((navigator.language || "").toLowerCase().indexOf("zh") === 0 ? "zh" : "en");
  var savedTheme = null;
  try { savedTheme = localStorage.getItem("bili.theme"); } catch (error) { savedTheme = null; }
  var THEME = savedTheme === "light" || savedTheme === "dark" ? savedTheme : "auto";
  var view = {health: null, stats: null, upstreams: null, logs: null, errors: {}};
  var logEntries = [], logTotal = 0, logRows = [], logViewEl = null, logRowsEl = null, logHeadEl = null;
  var LOG_ROW = 18, LOG_OVERSCAN = 6, LOG_KEEP = 2000;

  function $(id) { return document.getElementById(id); }
  function t(key) { return DICT[LANG][key] || DICT.en[key] || key; }

  function esc(value) {
    var text = String(value == null ? "" : value);
    return text.replace(/[&<>"']/g, function (ch) {
      if (ch === "&") return "&amp;";
      if (ch === "<") return "&lt;";
      if (ch === ">") return "&gt;";
      if (ch === '"') return "&quot;";
      return "&#39;";
    });
  }

  function get(path) {
    return fetch(path, {cache: "no-store", headers: {"accept": "application/json"}}).then(function (response) {
      return response.text().then(function (text) {
        if (!response.ok) throw new Error("HTTP " + response.status + " " + path);
        return text ? JSON.parse(text) : {};
      });
    });
  }

  function show(id, html) { $(id).innerHTML = html; }

  function fail(id, error) {
    var message = error && error.message ? error.message : String(error);
    $(id).innerHTML = "<div>error: " + esc(message) + "</div>";
  }

  function table(headers, rows) {
    if (!rows.length) return "<div>-</div>";
    var head = "<tr>" + headers.map(function (header) { return "<th>" + esc(header) + "</th>"; }).join("") + "</tr>";
    var body = rows.map(function (row) {
      return "<tr>" + row.map(function (cell) { return "<td>" + cell + "</td>"; }).join("") + "</tr>";
    }).join("");
    return "<table><thead>" + head + "</thead><tbody>" + body + "</tbody></table>";
  }

  function kv(rows) {
    return table([t("key"), t("value")], rows.map(function (row) { return [esc(row[0]), esc(row[1])]; }));
  }

  function num(value) {
    return typeof value === "number" && isFinite(value) ? value.toLocaleString("en-US") : "-";
  }

  function compact(value) {
    if (typeof value !== "number" || !isFinite(value)) return "-";
    var abs = Math.abs(value);
    if (abs >= 1e9) return trim(value / 1e9) + "B";
    if (abs >= 1e6) return trim(value / 1e6) + "M";
    if (abs >= 1e3) return trim(value / 1e3) + "K";
    return String(value);
  }

  function trim(value) { return value.toFixed(1).replace(/\.0$/, ""); }

  function bytes(value) {
    if (typeof value !== "number" || !isFinite(value)) return "-";
    var units = ["B", "K", "M", "G", "T"];
    var index = 0;
    while (value >= 1024 && index < units.length - 1) { value = value / 1024; index++; }
    return (index === 0 ? String(value) : value.toFixed(1)) + units[index];
  }

  function pct(value) {
    return typeof value === "number" && isFinite(value) ? value.toFixed(1) + "%" : "-";
  }

  function stamp(value) {
    if (value == null || value === "") return "-";
    var date = new Date(value);
    if (isNaN(date.getTime())) return String(value);
    function pad(number) { return number < 10 ? "0" + number : String(number); }
    return date.getFullYear() + "-" + pad(date.getMonth() + 1) + "-" + pad(date.getDate()) + " " + pad(date.getHours()) + ":" + pad(date.getMinutes()) + ":" + pad(date.getSeconds());
  }

  function metric(label, value) {
    return '<div class="metric"><b>' + esc(value) + '</b><span>' + esc(label) + '</span></div>';
  }

  function themeLabel() {
    if (THEME === "light") return t("themeLight");
    if (THEME === "dark") return t("themeDark");
    return t("themeAuto");
  }

  function applyTheme() {
    var root = document.documentElement;
    if (THEME === "auto") root.removeAttribute("data-theme");
    else root.setAttribute("data-theme", THEME);
    var button = $("theme");
    if (button) button.textContent = t("theme") + ": " + themeLabel();
  }

  function setTheme(theme) {
    THEME = theme === "light" || theme === "dark" ? theme : "auto";
    try { localStorage.setItem("bili.theme", THEME); } catch (error) { /* ignore */ }
    applyTheme();
  }

  function applyChrome() {
    document.documentElement.lang = LANG === "zh" ? "zh-CN" : "en";
    var nodes = document.querySelectorAll("[data-i18n]");
    for (var i = 0; i < nodes.length; i++) { nodes[i].textContent = t(nodes[i].getAttribute("data-i18n")); }
    $("lang").textContent = LANG === "zh" ? "English" : "\u4e2d\u6587";
    applyTheme();
  }

  function setLang(lang) {
    LANG = lang === "zh" ? "zh" : "en";
    try { localStorage.setItem("bili.lang", LANG); } catch (error) { /* ignore */ }
    applyChrome();
    renderAll();
  }

  function renderHeadline() {
    var health = view.health || {};
    $("headline").textContent = health.version || "-";
  }

  function renderStats() {
    if (view.errors.stats) { fail("metrics", view.errors.stats); return; }
    var totals = (view.stats || {}).totals || {};
    var cards = [
      [t("mode"), view.mode || "-"],
      [t("requests"), compact(totals.requests)],
      [t("input"), compact(totals.inputTokens)],
      [t("cached"), compact(totals.cachedTokens)],
      [t("output"), compact(totals.outputTokens)],
      [t("hit"), pct((view.stats || {}).metrics ? view.stats.metrics.cacheHitPct : null)],
      [t("folds"), compact(totals.folds)],
      [t("compressed"), compact(totals.compressedTokens)]
    ];
    show("metrics", cards.map(function (card) { return metric(card[0], card[1]); }).join(""));
    renderMode();
  }

  function renderMode() {
    var button = $("mode");
    if (button) button.textContent = t("mode") + ": " + (view.mode || "-");
  }

  function switchMode() {
    var next = view.mode === "agent" ? "proxy" : "agent";
    fetch("/__bili/mode", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ mode: next })
    }).then(function (response) {
      return response.json().then(function (data) {
        if (!response.ok) throw new Error(data && data.error ? data.error : "HTTP " + response.status);
        view.mode = data.mode;
        renderAll();
      });
    }).catch(function (error) {
      $("headline").textContent = String(error && error.message ? error.message : error);
    });
  }

  function fillSettings() {
    var s = view.settings || {};
    if (document.activeElement !== $("set-retention")) $("set-retention").value = s.agentRetentionMs || "";
    if (document.activeElement !== $("set-target")) $("set-target").value = s.contextTarget || "";
    $("set-path").textContent = s.path ? String(s.path) : "";
  }

  function saveSettings() {
    var body = {
      agentRetentionMs: Number($("set-retention").value),
      contextTarget: Number($("set-target").value)
    };
    fetch("/__bili/settings", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify(body)
    }).then(function (response) {
      return response.json().then(function (data) {
        if (!response.ok) throw new Error(data && data.error ? data.error : "HTTP " + response.status);
        view.settings = data;
        fillSettings();
        $("set-note").textContent = t("saved");
      });
    }).catch(function (error) {
      $("set-note").textContent = String(error && error.message ? error.message : error);
    });
  }


  function renderUpstreams() {
    if (view.errors.upstreams) { fail("upstreams", view.errors.upstreams); return; }
    var rows = ((view.upstreams || {}).upstreams || []).map(function (upstream) {
      var circuit = "-";
      if (upstream.circuit) {
        circuit = upstream.circuit.state;
        if (upstream.circuit.nextProbeInMs != null) circuit += " " + upstream.circuit.nextProbeInMs + "ms";
      }
      return [
        esc(upstream.host), esc(upstream.port == null ? "-" : upstream.port),
        esc(upstream.kind), esc(upstream.code || "-"), esc(compact(upstream.count)),
        esc(stamp(upstream.lastSeen)), esc(circuit)
      ];
    });
    show("upstreams", table([t("host"), t("port"), t("kind"), t("code"), t("count"), "seen", t("circuit")], rows));
  }

  function renderEmergency() {
    if (view.errors.stats) { fail("emergency", view.errors.stats); return; }
    var jobs = (view.stats || {}).emergency || [];
    if (!jobs.length) {
      show("emergency", "<div>" + esc(t("idle")) + "</div>");
      return;
    }
    var rows = jobs.map(function (job) {
      return [
        esc(job.scope || "-"), esc(job.key || "-"),
        esc(stamp(job.started)), esc(num(job.ageSeconds)) + "s",
        esc(compact(job.contextTokens)), esc(num(job.inflight))
      ];
    });
    show("emergency", "<div>" + esc(t("active")) + ": " + esc(num(jobs.length)) + "</div>" +
      table([t("scope"), t("key"), t("started"), t("age"), t("context"), t("inflight")], rows));
  }

  function renderRequests() {
    if (view.errors.stats) { fail("requests", view.errors.stats); return; }
    var list = view.requests || [];
    if (!list.length) {
      show("requests", "<div>" + esc(t("idle")) + "</div>");
      return;
    }
    var showState = view.mode === "agent";
    var headers = [t("scope"), t("started"), t("age")];
    if (showState) headers.push(t("status"));
    var rows = list.map(function (request) {
      var row = [
        esc(request.scope || "-"),
        esc(stamp(request.started)), esc(num(request.ageSeconds)) + "s"
      ];
      if (showState) row.push(esc(request.state === "retained" ? t("stateRetained") : (request.state === "acp" ? t("stateACP") : t("stateUpstream"))));
      return row;
    });
    show("requests", table(headers, rows));
  }

  function logAtBottom() {
    if (!logViewEl) return true;
    return logViewEl.scrollTop + logViewEl.clientHeight >= logViewEl.scrollHeight - LOG_ROW;
  }

  function mergeLogs(data) {
    var entries = data.entries || [];
    if (!entries.length) return;
    var last = logEntries.length ? logEntries[logEntries.length - 1].seq : -1;
    var first = entries[0].seq;
    var tail = entries[entries.length - 1].seq;
    if (last < 0 || first > last + 1 || tail < last) {
      logEntries = entries.slice();
    } else {
      for (var i = 0; i < entries.length; i++) {
        if (entries[i].seq > last) logEntries.push(entries[i]);
      }
      if (logEntries.length > LOG_KEEP) logEntries = logEntries.slice(logEntries.length - LOG_KEEP);
    }
    logTotal = data.total || logEntries.length;
  }

  function renderLogWindow() {
    if (!logViewEl) return;
    var n = logEntries.length;
    logRowsEl.style.height = (n * LOG_ROW) + "px";
    var viewH = logViewEl.clientHeight || 280;
    var start = Math.floor(logViewEl.scrollTop / LOG_ROW) - LOG_OVERSCAN;
    if (start < 0) start = 0;
    var end = Math.ceil((logViewEl.scrollTop + viewH) / LOG_ROW) + LOG_OVERSCAN;
    if (end > n) end = n;
    var need = end - start;
    if (need < 0) need = 0;
    while (logRows.length < need) {
      var row = document.createElement("div");
      row.className = "logline";
      logRowsEl.appendChild(row);
      logRows.push(row);
    }
    for (var i = 0; i < logRows.length; i++) {
      var node = logRows[i];
      if (i < need) {
        var index = start + i;
        node.style.display = "block";
        node.style.top = (index * LOG_ROW) + "px";
        node.textContent = logEntries[index].text;
      } else {
        node.style.display = "none";
      }
    }
  }

  function renderLogs() {
    if (!logViewEl) {
      logViewEl = $("logview");
      logRowsEl = $("logrows");
      logHeadEl = $("loghead");
      if (logViewEl) logViewEl.addEventListener("scroll", renderLogWindow);
    }
    if (view.errors.logs) {
      if (logHeadEl) logHeadEl.innerHTML = "error: " + esc(view.errors.logs.message || view.errors.logs);
      return;
    }
    var data = view.logs || {};
    var atBottom = logAtBottom();
    mergeLogs(data);
    if (logHeadEl) {
      logHeadEl.innerHTML = "<div>" + esc(num(logEntries.length)) + "/" + esc(num(logTotal)) + ' <a href="/__bili/logs?lines=80&raw=1">' + esc(t("raw")) + "</a></div>";
    }
    renderLogWindow();
    if (atBottom) logViewEl.scrollTop = logViewEl.scrollHeight;
  }

  function renderAll() {
    renderHeadline();
    renderStats();
    renderUpstreams();
    renderEmergency();
    renderRequests();
    renderLogs();
    fillSettings();
  }

  function load(path, key) {
    return get(path).then(function (data) { view[key] = data; delete view.errors[key]; })
      .catch(function (error) { view.errors[key] = error; });
  }

  function loadAll() {
    return Promise.all([
      load("/__bili/health", "health"),
      load("/__bili/stats", "stats"),
      load("/__bili/upstreams", "upstreams"),
      load("/__bili/settings", "settings")
    ]).then(renderAll);
  }

  var socket = null;
  function connectWS() {
    if (socket && socket.readyState <= 1) return;
    var proto = location.protocol === "https:" ? "wss:" : "ws:";
    socket = new WebSocket(proto + "//" + location.host + "/__bili/ws");
    socket.onmessage = function (event) {
      var data;
      try { data = JSON.parse(event.data); } catch (error) { return; }
      for (var key in data) {
        if (Object.prototype.hasOwnProperty.call(data, key)) {
          view[key] = data[key];
          delete view.errors[key];
        }
      }
      renderAll();
    };
    socket.onclose = function () { socket = null; setTimeout(connectWS, 1000); };
    socket.onerror = function () { try { socket.close(); } catch (error) { /* ignore */ } };
  }

  $("refresh").addEventListener("click", function () { loadAll(); });
  $("mode").addEventListener("click", switchMode);
  $("set-save").addEventListener("click", saveSettings);
  $("theme").addEventListener("click", function () {
    setTheme(THEME === "auto" ? "light" : (THEME === "light" ? "dark" : "auto"));
  });
  $("lang").addEventListener("click", function () { setLang(LANG === "zh" ? "en" : "zh"); });
  applyChrome();
  loadAll().then(connectWS, connectWS);
})();
</script>
</body>
</html>
`

func (s *Server) serveConsole(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self' ws: wss:; base-uri 'none'; form-action 'none'")
	page := strings.Replace(consoleHTML, "__BILI_I18N__", string(consoleI18nJSON), 1)
	w.Header().Set("Content-Length", strconv.Itoa(len(page)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write([]byte(page))
}
