"use strict";
// All text from torrents is untrusted: it is only ever inserted with textContent.

const TOKEN = window.__WT || "";
const $ = (id) => document.getElementById(id);

// Settings, clear-history and adding a torrent can wait for the torrent client to restart.
const SLOW_MS = 60000;

async function api(path, body, timeoutMs = 10000) {
  const opt = { headers: { "X-SirThor-Token": TOKEN } };
  if (timeoutMs > 0) opt.signal = AbortSignal.timeout(timeoutMs);
  if (body !== undefined) {
    opt.method = "POST";
    opt.headers["Content-Type"] = "application/json";
    opt.body = JSON.stringify(body);
  }
  let r;
  try {
    r = await fetch("/api/" + path, opt);
  } catch (e) {
    if (e && (e.name === "TimeoutError" || e.name === "AbortError")) throw new Error("The app is not responding. Try again.");
    throw e;
  }
  const j = await r.json().catch(() => ({ error: "Invalid response" }));
  if (!r.ok) throw new Error(j.error || r.statusText);
  return j;
}

function el(tag, cls, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text !== undefined) e.textContent = text;
  return e;
}

function button(label, cls, onClick) {
  const b = el("button", "btn " + (cls || ""), label);
  b.type = "button";
  b.addEventListener("click", onClick);
  return b;
}

const NBSP = " ";
const nf = new Intl.NumberFormat("en", { maximumFractionDigits: 1 });
const nfRatio = new Intl.NumberFormat("en", { minimumFractionDigits: 2, maximumFractionDigits: 2 });

function fmtBytes(n) {
  if (!n) return "0" + NBSP + "B";
  const u = ["B", "KB", "MB", "GB", "TB"];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return nf.format(n) + NBSP + u[i];
}
const fmtSpeed = (n) => fmtBytes(Math.round(n)) + "/s";
function fmtETA(s) {
  if (!s || s < 0) return "";
  if (s < 60) return s + NBSP + "s";
  if (s < 3600) return Math.floor(s / 60) + NBSP + "min";
  if (s < 86400) {
    const h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60);
    return h + NBSP + "h" + (m ? " " + m + NBSP + "min" : "");
  }
  const d = Math.floor(s / 86400), h = Math.floor((s % 86400) / 3600);
  return d + NBSP + "d" + (h ? " " + h + NBSP + "h" : "");
}

function displayName(t) {
  return t.name || "Unnamed torrent (" + String(t.infoHash || "").slice(0, 8) + ")";
}

const STATE_LABEL = {
  metadata: "Fetching metadata…", downloading: "Downloading", paused: "Paused",
  seeding: "Seeding", completed: "Completed", error: "Error", stopped: "Stopped",
  verifying: "Verifying data…",
};

function announce(msg) {
  const live = $("live");
  live.textContent = "";
  setTimeout(() => { live.textContent = msg; }, 50);
}

// ---- adding torrents ----

function showAddError(msg) {
  const p = $("add-error");
  p.textContent = msg || "";
  p.hidden = !msg;
  $("magnet").setAttribute("aria-invalid", msg ? "true" : "false");
}

async function addMagnet(v) {
  const btn = $("add-btn");
  btn.disabled = true;
  try {
    await api("add-magnet", { magnet: v }, SLOW_MS);
    $("magnet").value = "";
    showAddError("");
    refresh();
  } catch (e) { showAddError(e.message); } finally { btn.disabled = false; }
}

$("add-form").addEventListener("submit", (ev) => {
  ev.preventDefault();
  const v = $("magnet").value.trim();
  if (v) addMagnet(v);
});

function toBase64(buf) {
  const bytes = new Uint8Array(buf);
  let s = "";
  for (let i = 0; i < bytes.length; i += 0x8000) s += String.fromCharCode.apply(null, bytes.subarray(i, i + 0x8000));
  return btoa(s);
}

async function addTorrentFile(file) {
  if (file.size > 10 * 1024 * 1024) { showAddError("The .torrent file is too large."); return; }
  try {
    await api("add-torrent", { data: toBase64(await file.arrayBuffer()) }, SLOW_MS);
    showAddError("");
    refresh();
  } catch (e) { showAddError(e.message); }
}

$("open-torrent").addEventListener("click", () => $("torrent-file").click());
$("torrent-file").addEventListener("change", (ev) => {
  const f = ev.target.files[0];
  ev.target.value = "";
  if (f) addTorrentFile(f);
});

let dragDepth = 0;
function dragHasPayload(e) {
  const types = e.dataTransfer ? Array.from(e.dataTransfer.types || []) : [];
  return types.includes("Files") || types.includes("text/plain") || types.includes("text/uri-list");
}
document.addEventListener("dragenter", (e) => {
  if (!dragHasPayload(e)) return;
  e.preventDefault();
  dragDepth++;
  $("drop").hidden = false;
});
document.addEventListener("dragleave", () => { if (--dragDepth <= 0) { dragDepth = 0; $("drop").hidden = true; } });
document.addEventListener("dragover", (e) => { if (dragHasPayload(e)) e.preventDefault(); });
document.addEventListener("drop", (e) => {
  if (!dragHasPayload(e)) return;
  e.preventDefault();
  dragDepth = 0;
  $("drop").hidden = true;
  let handled = false;
  for (const f of e.dataTransfer.files) {
    if (f.name.toLowerCase().endsWith(".torrent")) { addTorrentFile(f); handled = true; } else if (!handled) showAddError("Only .torrent files");
  }
  if (handled) return;
  const text = (e.dataTransfer.getData("text/plain") || e.dataTransfer.getData("text/uri-list") || "").trim();
  if (text.startsWith("magnet:")) addMagnet(text);
});

// Links never navigate the window away from the app.
document.addEventListener("click", (e) => { if (e.target.closest("a")) e.preventDefault(); }, true);
window.open = () => null;

// ---- list ----

const cards = new Map();   // infoHash -> card
const expanded = new Set();
let removeTarget = null;

function sync(c, key, val, apply) {
  if (c.v[key] === val) return;
  c.v[key] = val;
  apply(val);
}

function buildCard(t) {
  const root = el("article", "card");
  const head = el("div", "card-head");
  const name = el("div", "name");
  name.translate = false;
  const state = el("span", "state");
  head.append(name, state);
  const bar = el("div", "bar");
  bar.setAttribute("role", "progressbar");
  bar.setAttribute("aria-valuemin", "0");
  bar.setAttribute("aria-valuemax", "100");
  bar.setAttribute("aria-valuenow", "0");
  const fill = el("i");
  bar.append(fill);
  const meta = el("div", "meta");
  const spans = {};
  for (const k of ["done", "down", "up", "peers", "eta", "ratio"]) {
    spans[k] = el("span");
    spans[k].hidden = true;
    meta.append(spans[k]);
  }
  const err = el("p", "err");
  const actions = el("div", "actions-row");
  const pause = button("Pause", "small", async () => {
    const cur = cards.get(t.infoHash).last;
    try { await api("pause", { infoHash: t.infoHash, paused: cur.state !== "paused" }); refresh(); } catch (e) { alertInline(e.message); }
  });
  const filesBtn = button("Files", "small", () => {
    if (expanded.has(t.infoHash)) expanded.delete(t.infoHash); else expanded.add(t.infoHash);
    const c = cards.get(t.infoHash);
    update(c, c.last);
  });
  const remove = button("Remove", "small danger", () => {
    removeTarget = t.infoHash;
    $("remove-name").textContent = displayName(cards.get(t.infoHash).last);
    $("remove-files").checked = false;
    syncRemoveDialog();
    $("remove").showModal();
    $("remove-no").focus();
  });
  actions.append(pause, filesBtn, remove);
  const files = el("div", "files");
  root.append(head, bar, meta, err, actions, files);
  return { root, name, state, fill, bar, spans, err, pause, filesBtn, remove, files, filesSig: "", fileRows: new Map(), last: t, v: {}, prevState: undefined };
}

function setSpan(c, key, text) {
  sync(c, "m-" + key, text, (v) => { c.spans[key].textContent = v; c.spans[key].hidden = !v; });
}

function update(c, t) {
  c.last = t;
  const name = displayName(t);
  sync(c, "name", name, (v) => {
    c.name.textContent = v;
    c.name.title = v;
    c.bar.setAttribute("aria-label", "Progress of " + v);
    c.remove.setAttribute("aria-label", "Remove: " + v);
  });
  sync(c, "state", t.state, (v) => {
    c.state.textContent = STATE_LABEL[v] || v;
    c.state.className = "state " + v;
  });
  if (c.prevState !== undefined && c.prevState !== t.state) {
    if (t.state === "error") announce("Error: " + name);
    else if ((t.state === "seeding" || t.state === "completed") && c.prevState === "downloading") announce("Download complete: " + name);
  }
  c.prevState = t.state;

  const pct = t.size > 0 ? Math.min(100, (t.done / t.size) * 100) : 0;
  sync(c, "pct", pct.toFixed(1), () => {
    c.fill.style.transform = "scaleX(" + (pct / 100) + ")";
    c.bar.setAttribute("aria-valuenow", String(Math.round(pct)));
  });
  sync(c, "done", t.state === "seeding" || t.state === "completed", (v) => c.root.classList.toggle("done", v));

  setSpan(c, "done", t.hasInfo ? fmtBytes(t.done) + " of " + fmtBytes(t.size) + " (" + nf.format(pct) + "%)" : "");
  const live = t.state === "downloading" || t.state === "seeding" || t.state === "metadata";
  setSpan(c, "down", live ? "↓ " + fmtSpeed(t.down) : "");
  setSpan(c, "up", live ? "↑ " + fmtSpeed(t.up) : "");
  setSpan(c, "peers", live ? t.peers + (t.peers === 1 ? " peer (" : " peers (") + t.seeds + (t.seeds === 1 ? " seed)" : " seeds)") : "");
  setSpan(c, "eta", t.eta ? fmtETA(t.eta) + " left" : "");
  setSpan(c, "ratio", t.hasInfo ? "ratio " + nfRatio.format(t.ratio) : "");

  sync(c, "err", t.error || "", (v) => { c.err.textContent = v; c.err.hidden = !v; });
  const pauseTxt = t.state === "paused" ? "Resume" : "Pause";
  sync(c, "pause", pauseTxt + "|" + name, () => {
    c.pause.textContent = pauseTxt;
    c.pause.setAttribute("aria-label", pauseTxt + ": " + name);
  });
  sync(c, "pauseDis", t.state === "error" && !t.hasInfo, (v) => { c.pause.disabled = v; });
  sync(c, "filesDis", !t.hasInfo, (v) => { c.filesBtn.disabled = v; });
  const isOpen = expanded.has(t.infoHash);
  const filesTxt = isOpen ? "Hide files" : "Files (" + (t.files ? t.files.length : 0) + ")";
  sync(c, "filesBtn", filesTxt + "|" + name, () => {
    c.filesBtn.textContent = filesTxt;
    c.filesBtn.setAttribute("aria-label", filesTxt + ": " + name);
    c.filesBtn.setAttribute("aria-expanded", String(isOpen));
  });
  renderFiles(c, t);
}

function buildFileRow(t, f) {
  const r = { f, sizeText: "", selected: null, doneShown: null };
  r.row = el("div", "file");
  r.cb = el("input");
  r.cb.type = "checkbox";
  r.cb.setAttribute("aria-label", "Download " + f.path);
  r.cb.addEventListener("change", async () => {
    try { await api("select", { infoHash: t.infoHash, index: r.f.index, selected: r.cb.checked }); } catch (e) { alertInline(e.message); }
  });
  const name = el("div", "fname");
  name.translate = false;
  if (f.dangerous) name.append(el("span", "danger-tag", "DANGEROUS"));
  name.append(document.createTextNode(f.path));
  name.title = f.dangerous
    ? "Dangerous file (executable, or read by File Explorer as soon as you open the folder): open it only if you trust the source. " + f.path
    : f.path;
  r.size = el("div", "fsize");
  const act = el("div", "fact");
  if (f.media === "inline" && !f.dangerous) {
    const g = button("Play", "small", () => play(r.f));
    g.setAttribute("aria-label", "Play: " + f.path);
    act.append(g);
  }
  if (f.media && !f.dangerous) {
    const v = button("VLC", "small", async () => {
      try { await api("vlc", { infoHash: t.infoHash, index: r.f.index }); } catch (e) { alertInline(e.message); }
    });
    v.setAttribute("aria-label", "Open with VLC: " + f.path);
    act.append(v);
  }
  r.show = button("Show", "small", async () => {
    try { await api("show", { infoHash: t.infoHash, index: r.f.index }); } catch (e) { alertInline(e.message); }
  });
  r.show.setAttribute("aria-label", "Show in folder: " + f.path);
  r.show.hidden = true;
  act.append(r.show);
  r.row.append(r.cb, name, r.size, act);
  return r;
}

function renderFiles(c, t) {
  const open = expanded.has(t.infoHash) && t.files && t.files.length;
  c.files.hidden = !open;
  if (!open) return;
  const sig = t.files.map((f) => f.index).join(",");
  if (sig !== c.filesSig) {
    c.filesSig = sig;
    c.fileRows = new Map();
    for (const f of t.files) c.fileRows.set(f.index, buildFileRow(t, f));
    c.files.replaceChildren(...Array.from(c.fileRows.values(), (r) => r.row));
  }
  for (const f of t.files) {
    const r = c.fileRows.get(f.index);
    r.f = f;
    const pct = f.size ? Math.floor((f.done / f.size) * 100) : 100;
    const sizeText = fmtBytes(f.size) + " · " + pct + "%";
    if (r.sizeText !== sizeText) { r.sizeText = sizeText; r.size.textContent = sizeText; }
    if (r.cb.checked !== f.selected) r.cb.checked = f.selected;
    const hasDone = f.done > 0;
    if (r.doneShown !== hasDone) { r.doneShown = hasDone; r.show.hidden = !hasDone; }
  }
}

function play(f) {
  const v = $("video");
  $("player-error").hidden = true;
  $("player-title").textContent = f.path;
  v.src = f.stream;
  $("player").showModal();
  v.play().catch(() => {});
}
$("video").addEventListener("error", () => {
  if (!$("video").getAttribute("src")) return;
  const p = $("player-error");
  p.textContent = "This file cannot be played in the built-in player. Try opening it with VLC.";
  p.hidden = false;
});
$("player").addEventListener("close", () => {
  const v = $("video");
  v.pause();
  v.removeAttribute("src");
  v.load();
  $("player-error").hidden = true;
});

function alertInline(msg) {
  const b = $("banner");
  $("banner-text").textContent = msg;
  b.className = "banner bad";
  b.setAttribute("role", "alert");
  b.hidden = false;
  clearTimeout(alertInline.t);
  alertInline.t = setTimeout(() => { b.hidden = true; lastBanner = ""; alertInline.t = 0; }, 12000);
}

$("banner-close").addEventListener("click", () => {
  // An error shown over a status message: the message comes back with the next refresh.
  if (alertInline.t) lastBanner = "";
  clearTimeout(alertInline.t);
  alertInline.t = 0;
  $("banner").hidden = true;
});

function syncRemoveDialog() {
  const del = $("remove-files").checked;
  const yes = $("remove-yes");
  yes.textContent = del ? "Remove and delete files" : "Remove";
  yes.classList.toggle("solid", del);
  $("remove-warn").hidden = !del;
}
$("remove-files").addEventListener("change", syncRemoveDialog);

$("remove-yes").addEventListener("click", async () => {
  const ih = removeTarget;
  $("remove").close();
  if (!ih) return;
  try { await api("remove", { infoHash: ih, deleteFiles: $("remove-files").checked }); refresh(); } catch (e) { alertInline(e.message); }
});

// ---- status ----

let lastBanner = "";
let pendingKey = "";
function renderStatus(s) {
  const net = $("net");
  let text, cls;
  if (s.state === "running" && s.vpnIp) {
    text = "VPN active · " + s.vpn + " · " + s.vpnIp;
    cls = "chip good";
  } else if (s.state === "running") {
    text = "No VPN: your IP is visible to peers";
    cls = "chip warn";
  } else if (s.state === "vpn-missing") {
    text = "VPN missing: downloads stopped";
    cls = "chip bad";
  } else if (s.state === "error") {
    text = "Error";
    cls = "chip bad";
  } else {
    text = "Stopped";
    cls = "chip";
  }
  if (s.incognito) text += " · incognito";
  if (net.textContent !== text) net.textContent = text;
  if (net.className !== cls) net.className = cls;

  const b = $("banner");
  // Both: a stop reason must not hide a warning such as an unreadable torrent list.
  const msg = [s.message, s.warning].filter(Boolean).join(" ");
  if (msg !== lastBanner && !alertInline.t) {
    const bad = s.message && (s.state === "error" || s.state === "vpn-missing");
    $("banner-text").textContent = msg;
    b.className = "banner " + (bad ? "bad" : "warn");
    b.setAttribute("role", bad ? "alert" : "status");
    b.hidden = !msg;
  }
  lastBanner = msg;

  const key = s.pending.map((p) => p.id).join("|");
  if (key === pendingKey) return;
  pendingKey = key;
  $("pending").replaceChildren(...s.pending.map((p) => {
    const box = el("div", "pending");
    const what = el("div", "what");
    const hash = el("span", "mono", p.hash);
    hash.translate = false;
    what.append(el("strong", "", "A magnet link wants to add a torrent"), el("br"),
      el("span", "", (p.name || "(unnamed)") + " "), hash);
    box.append(what,
      button("Add", "primary small", async () => { await api("pending", { id: p.id, accept: true }, SLOW_MS).catch((e) => alertInline(e.message)); refresh(); }),
      button("Ignore", "small", async () => { await api("pending", { id: p.id, accept: false }).catch(() => {}); refresh(); }));
    return box;
  }));
}

function setEmpty(mode) {
  const title = $("empty-title"), text = $("empty-text"), retry = $("empty-retry");
  $("empty").hidden = mode === "hidden";
  retry.hidden = mode !== "error";
  if (mode === "loading") { title.textContent = "Loading…"; text.textContent = ""; }
  else if (mode === "error") { title.textContent = "Cannot reach the app"; text.textContent = "No response was received."; }
  else if (mode === "empty") {
    title.textContent = "No torrents";
    text.textContent = "Paste a magnet link above, open a .torrent file or drag one into the window.";
  }
}
$("empty-retry").addEventListener("click", () => { setEmpty("loading"); refresh(); });

let loaded = false;
function renderList(list) {
  const seen = new Set();
  const root = $("list");
  list.forEach((t, i) => {
    seen.add(t.infoHash);
    let c = cards.get(t.infoHash);
    if (!c) { c = buildCard(t); cards.set(t.infoHash, c); }
    if (root.children[i] !== c.root) root.insertBefore(c.root, root.children[i] || null);
    update(c, t);
  });
  for (const [ih, c] of cards) if (!seen.has(ih)) { c.root.remove(); cards.delete(ih); expanded.delete(ih); }
  setEmpty(list.length > 0 ? "hidden" : "empty");
}

let busy = false;
let failures = 0;
let incogTorrents = 0;
async function refresh() {
  if (busy) return;
  busy = true;
  try {
    const s = await api("state", undefined, 4000);
    loaded = true;
    failures = 0;
    incogTorrents = s.incognitoTorrents || 0;
    renderStatus(s);
    renderList(s.torrents);
  } catch (e) {
    // One slow answer (the client restarting) is not an unreachable app.
    if (++failures < 3) return;
    $("net").textContent = "App not reachable";
    $("net").className = "chip bad";
    if (!loaded) setEmpty("error");
  } finally { busy = false; }
}

// ---- settings ----

let settings = null;

async function openSettings() {
  showSettingsError("");
  $("s-clear-confirm").hidden = true;
  $("s-incog-confirm").hidden = true;
  try {
    const [s, adapters] = await Promise.all([api("settings"), api("adapters")]);
    settings = s;
    $("s-dir").value = s.downloadDir;
    $("s-down").value = s.downKBps;
    $("s-up").value = s.upKBps;
    $("s-seed").value = s.seedMode;
    $("s-enc").value = s.encryption;
    $("s-dht").checked = s.dht;
    $("s-lan").checked = s.allowLanPeers;
    $("s-incog").checked = s.incognito;
    $("s-reqvpn").checked = s.requireVpn;
    $("s-port").value = s.listenPort;
    $("s-block").value = s.blocklistFile;
    const sel = $("s-vpn");
    const opts = [new Option("None", "")];
    const names = new Set();
    adapters.sort((a, b) => Number(b.likeVpn) - Number(a.likeVpn));
    for (const a of adapters) {
      names.add(a.name);
      const label = a.name + " · " + a.address + (a.likeVpn ? " · VPN?" : "") + (a.up ? "" : " · not connected");
      opts.push(new Option(label, a.name));
    }
    if (s.vpnAdapter && !names.has(s.vpnAdapter)) opts.push(new Option(s.vpnAdapter + " · not found", s.vpnAdapter));
    sel.replaceChildren(...opts);
    sel.value = s.vpnAdapter;
    $("s-magnet").textContent = s.magnetHandler ? "Stop opening magnet links with this app" : "Open magnet links with this app";
    $("s-magnet-state").textContent = s.magnetHandler ? "On: each link asks for confirmation before it is added." : "";
    $("s-vlc").textContent = s.vlc ? "VLC found: MKV and AVI videos open in VLC." : "VLC not found: for MKV, AVI and similar files, install it from videolan.org.";
    $("settings").showModal();
  } catch (e) { alertInline(e.message); }
}

$("open-settings").addEventListener("click", openSettings);
$("s-close").addEventListener("click", () => $("settings").close());
$("s-pick").addEventListener("click", async () => {
  try { const r = await api("pick-folder", {}, 0); if (r.path) $("s-dir").value = r.path; } catch (e) { showSettingsError(e.message); }
});

const NUM_FIELDS = ["s-down", "s-up", "s-port"];

function showSettingsError(msg) {
  const p = $("settings-error");
  p.textContent = msg || "";
  p.hidden = !msg;
  if (!msg) for (const id of NUM_FIELDS) $(id).setAttribute("aria-invalid", "false");
}

function validateSettings() {
  const port = $("s-port");
  const pv = port.value === "" ? NaN : Number(port.value);
  port.setCustomValidity(pv !== 0 && pv < 1024 && pv >= 0 ? "Use 0 or a port from 1024 to 65535." : "");
  for (const id of NUM_FIELDS) {
    const i = $(id);
    if (i.checkValidity()) continue;
    i.setAttribute("aria-invalid", "true");
    const label = i.labels && i.labels[0] ? i.labels[0].textContent : "Value";
    showSettingsError(label + ": " + i.validationMessage);
    i.setAttribute("aria-invalid", "true");
    i.focus();
    i.reportValidity();
    return false;
  }
  return true;
}

function readSettingsForm() {
  return {
    downloadDir: $("s-dir").value,
    vpnAdapter: $("s-vpn").value,
    requireVpn: $("s-reqvpn").checked,
    encryption: $("s-enc").value,
    dht: $("s-dht").checked,
    seedMode: $("s-seed").value,
    allowLanPeers: $("s-lan").checked,
    blocklistFile: $("s-block").value.trim(),
    incognito: $("s-incog").checked,
    downKBps: $("s-down").valueAsNumber,
    upKBps: $("s-up").valueAsNumber,
    listenPort: $("s-port").valueAsNumber,
  };
}

async function saveSettings() {
  const save = $("s-save");
  save.disabled = true;
  try { await api("settings", readSettingsForm(), SLOW_MS); $("settings").close(); refresh(); } catch (e) { showSettingsError(e.message); } finally { save.disabled = false; }
}

$("settings-form").addEventListener("submit", (ev) => {
  ev.preventDefault();
  showSettingsError("");
  $("s-incog-confirm").hidden = true;
  if (!validateSettings()) return;
  // Leaving incognito drops the torrents added in it: ask first.
  if (settings && settings.incognito && !$("s-incog").checked && incogTorrents > 0) {
    $("s-incog-text").textContent = incogTorrents === 1
      ? "1 torrent added in incognito mode will be removed from the list. Its downloaded files stay on the disk."
      : incogTorrents + " torrents added in incognito mode will be removed from the list. Their downloaded files stay on the disk.";
    $("s-incog-confirm").hidden = false;
    $("s-incog-no").focus();
    return;
  }
  saveSettings();
});
$("s-incog-yes").addEventListener("click", () => { $("s-incog-confirm").hidden = true; if (validateSettings()) saveSettings(); });
$("s-incog-no").addEventListener("click", () => { $("s-incog-confirm").hidden = true; $("s-incog").focus(); });
$("s-incog").addEventListener("change", () => { $("s-incog-confirm").hidden = true; });

$("s-magnet").addEventListener("click", async () => {
  try {
    await api("magnet-handler", { enabled: !(settings && settings.magnetHandler) });
    settings = await api("settings");
    $("s-magnet").textContent = settings.magnetHandler ? "Stop opening magnet links with this app" : "Open magnet links with this app";
    $("s-magnet-state").textContent = settings.magnetHandler ? "On: each link asks for confirmation before it is added." : "Off.";
  } catch (e) { showSettingsError(e.message); }
});
$("s-clear").addEventListener("click", () => { $("s-clear-confirm").hidden = false; $("s-clear-no").focus(); });
$("s-clear-no").addEventListener("click", () => { $("s-clear-confirm").hidden = true; $("s-clear").focus(); });
$("s-clear-yes").addEventListener("click", async () => {
  $("s-clear-confirm").hidden = true;
  try { await api("clear-history", {}, SLOW_MS); $("settings").close(); refresh(); } catch (e) { showSettingsError(e.message); }
});

// ---- refresh loop ----

let timer = 0;
async function tick() {
  await refresh();
  timer = setTimeout(tick, document.hidden ? 8000 : 1000);
}
document.addEventListener("visibilitychange", () => {
  if (document.hidden) return;
  clearTimeout(timer);
  tick();
});
tick();

// ---- public IP (eye icon) ----

const SVG_NS = "http://www.w3.org/2000/svg";
function eyeIcon(open) {
  const svg = document.createElementNS(SVG_NS, "svg");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("fill", "none");
  svg.setAttribute("stroke", "currentColor");
  svg.setAttribute("stroke-width", "2");
  svg.setAttribute("stroke-linecap", "round");
  svg.setAttribute("aria-hidden", "true");
  const paths = open
    ? ["M2 12s3.6-7 10-7 10 7 10 7-3.6 7-10 7S2 12 2 12Z", "M12 9a3 3 0 1 0 0 6 3 3 0 0 0 0-6Z"]
    : ["M3 3l18 18", "M10.6 5.1A10.4 10.4 0 0 1 12 5c6.4 0 10 7 10 7a17.6 17.6 0 0 1-3.2 4.1",
       "M6.6 6.6C3.8 8.4 2 12 2 12s3.6 7 10 7a9.7 9.7 0 0 0 5.4-1.6", "M9.9 9.9a3 3 0 0 0 4.2 4.2"];
  for (const d of paths) {
    const p = document.createElementNS(SVG_NS, "path");
    p.setAttribute("d", d);
    svg.append(p);
  }
  return svg;
}

let ipShown = false;
function setEye() {
  const b = $("eye");
  const old = b.querySelector("svg");
  const icon = eyeIcon(!ipShown);
  if (old) old.replaceWith(icon); else b.prepend(icon);
  b.setAttribute("aria-pressed", String(ipShown));
}
setEye();

$("eye").addEventListener("click", async () => {
  const box = $("myip");
  if (ipShown) {
    ipShown = false;
    box.hidden = true;
    box.textContent = "";
    setEye();
    return;
  }
  ipShown = true;
  setEye();
  box.hidden = false;
  box.className = "ip mono";
  box.textContent = "Checking…";
  try {
    const r = await api("public-ip", {}, 20000);
    if (!ipShown) return;
    const viaVPN = $("net").classList.contains("good");
    box.textContent = (viaVPN ? "IP seen by peers (VPN): " : "Your visible IP: ") + r.ip;
    box.className = "ip mono " + (viaVPN ? "good" : "warn");
  } catch (e) {
    if (!ipShown) return;
    box.textContent = e.message;
    box.className = "ip bad";
  }
});
