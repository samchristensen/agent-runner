"use strict";

const $ = (s, el = document) => el.querySelector(s);
const phone = window.matchMedia("(max-width: 760px)");
const state = { threads: [], vms: { enabled: false, vms: [] }, current: null, thread: null, messages: [], replyTo: null, filter: "", deferHome: false, config: { launcher: false }, pending: [], planOpen: null };
const coarse = matchMedia("(pointer: coarse)").matches; // phones: Enter makes a newline

// ---------- api ----------
async function api(path, opts = {}) {
  const res = await fetch(path, {
    ...opts,
    headers: { "Content-Type": "application/json", Accept: "application/json", ...(opts.headers || {}) },
  });
  if (res.status === 401) { location.reload(); throw new Error("signed out"); }
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || res.statusText);
  return data;
}
const sendHuman = (threadId, body, replyTo, extra = {}) =>
  api(`/api/threads/${threadId}/messages`, { method: "POST", body: JSON.stringify({ author: "human", kind: "say", body, ...(replyTo ? { reply_to: replyTo } : {}), ...extra }) });
// Files go to the hub's object store first; the message then refers to them.
async function uploadFile(threadId, file) {
  const res = await fetch(`/api/threads/${threadId}/attachments?author=human&name=${encodeURIComponent(file.name || "pasted.png")}`, {
    method: "POST", body: file, headers: { "Content-Type": file.type || "application/octet-stream", Accept: "application/json" },
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || res.statusText);
  return data.attachment;
}

// ---------- text ----------
const esc = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);

// A small Markdown subset: fenced code, lists, inline code, bold, links,
// bare URLs, paragraphs. Everything is escaped first, so agent text can
// never inject HTML.
function md(src) {
  return String(src ?? "").split(/```/).map((b, i) => {
    if (i % 2 === 1) return `<pre><code>${esc(b.replace(/^[\w+-]*\n/, "").replace(/\n$/, ""))}</code></pre>`;
    return b.split(/\n{2,}/).filter((p) => p.trim()).map(block).join("");
  }).join("");
}
function block(p) {
  // Runs of list lines become lists; other lines stay a paragraph.
  const out = [];
  let para = [], items = [], ordered = false;
  const flushPara = () => { if (para.length) out.push(`<p>${inline(para.join("\n"))}</p>`); para = []; };
  const flushList = () => {
    if (items.length) out.push(`<${ordered ? "ol" : "ul"}>${items.map((i) => `<li>${inline(i)}</li>`).join("")}</${ordered ? "ol" : "ul"}>`);
    items = [];
  };
  for (const line of p.trim().split("\n")) {
    const m = line.match(/^\s*([-*•]|\d+[.)]) (.*)$/);
    if (m) {
      const o = /\d/.test(m[1]);
      if (items.length && o !== ordered) flushList();
      flushPara(); ordered = o; items.push(m[2]);
    } else { flushList(); para.push(line); }
  }
  flushPara(); flushList();
  return out.join("");
}
function inline(text) {
  const codes = [];
  let s = esc(text).replace(/`([^`\n]+)`/g, (_, c) => { codes.push(c); return `\u0000${codes.length - 1}\u0000`; });
  s = s.replace(/\[([^\]]+)\]\((https?:\/\/[^\s)]+)\)/g, (_, t, u) => `<a href="${u}" target="_blank" rel="noopener">${t}</a>`);
  s = s.replace(/(^|[\s(])(https?:\/\/[^\s<)]+)/g, (_, pre, u) => `${pre}<a href="${u}" target="_blank" rel="noopener">${u}</a>`);
  s = s.replace(/\*\*([^*]+)\*\*/g, "<b>$1</b>");
  s = s.replace(/\n/g, "<br>");
  return s.replace(/\u0000(\d+)\u0000/g, (_, i) => `<code>${codes[i]}</code>`);
}
const plain = (s) => String(s ?? "").replace(/```[\s\S]*?```/g, "[code]").replace(/[`*]/g, "").replace(/\[([^\]]+)\]\([^)]+\)/g, "$1");

function ago(ms, suffix = true) {
  const d = Math.max(0, (Date.now() - ms) / 1000);
  let v;
  if (d < 45) return suffix ? "just now" : "<1m";
  if (d < 3600) v = `${Math.round(d / 60)}m`;
  else if (d < 86400) v = `${Math.floor(d / 3600)}h`;
  else v = `${Math.floor(d / 86400)}d`;
  return suffix ? `${v} ago` : v;
}
const fullTime = (ms) => new Date(ms).toLocaleString();
// The commit the hub is running, linked to GitHub (from /api/config "build").
function buildLink(cls) {
  const b = state.config.build;
  if (!b || !b.version) return "";
  const title = [b.commit && `Commit ${b.commit}`, b.commit_time && `committed ${fullTime(Date.parse(b.commit_time))}`,
    b.dirty && "built with uncommitted changes", `running since ${fullTime(Date.parse(b.started_at))}`].filter(Boolean).join("\n");
  const label = `⎇ ${esc(b.version)}`;
  return b.url ? `<a class="${cls}" href="${esc(b.url)}" target="_blank" rel="noopener" title="${esc(title)}">${label} ↗</a>`
    : `<span class="${cls}" title="${esc(title)}">${label}</span>`;
}
const prNumber = (url) => (url.match(/\/pull\/(\d+)/) || [])[1];
const STATUS = {
  running: "Running", waiting: "Needs you", idle: "Listening", done: "Done", failed: "Failed",
};
const pill = (s) => `<span class="pill st-${s}"><span class="dot st-${s}"></span>${STATUS[s] || s}</span>`;
const chips = (arts) => arts.length ? `<div class="chips">${arts.map((a) =>
  `<a class="chip ${a.kind}" href="${esc(a.url)}" target="_blank" rel="noopener" onclick="event.stopPropagation()">${a.kind === "pr" ? "⇄ PR" + (prNumber(a.url) ? " #" + prNumber(a.url) : "") : "↗"} ${esc(a.label || (a.kind === "pr" ? "" : a.url.replace(/^https?:\/\//, "")))}</a>`).join("")}</div>` : "";
const agentShort = (a) => esc(a.split("@")[0]);
const HARNESS = { opencode: "OpenCode", pi: "Pi" }; // Pi: older threads
const isImage = (a) => /^image\/(png|jpeg|gif|webp)$/.test(a.content_type);
const size = (n) => n >= 1 << 20 ? `${(n / (1 << 20)).toFixed(1)} MB` : n >= 1024 ? `${Math.round(n / 1024)} KB` : `${n} B`;
const attURL = (a) => `/api/attachments/${a.id}`;
function attachmentsHTML(m) {
  const as = (m.attachments || []).filter(() => m.kind !== "diff" && m.kind !== "log");
  if (!as.length) return "";
  const imgs = as.filter(isImage), files = as.filter((a) => !isImage(a));
  return (imgs.length ? `<div class="thumbs">${imgs.map((a) => `<button type="button" class="thumb" data-lightbox="${a.id}" title="${esc(a.name)}"><img loading="lazy" src="${attURL(a)}" alt="${esc(a.name)}"></button>`).join("")}</div>` : "")
    + (files.length ? `<div class="chips files">${files.map((a) => `<a class="chip" href="${attURL(a)}?download=1">📎 ${esc(a.name)} <span class="muted">${size(a.size)}</span></a>`).join("")}</div>` : "");
}
// diff and log content lives in the object store; it loads when opened.
function blobHTML(m) {
  const a = (m.attachments || [])[0];
  if (!a) return md(m.body);
  return `<details class="blob ${m.kind}" data-blob="${a.id}"><summary>${m.kind === "diff" ? "± " : "▤ "}${esc(m.body)} <span class="muted">${size(a.size)}</span></summary><div class="blob-body">Loading…</div>
    <a class="blob-dl" href="${attURL(a)}?download=1">Download ${esc(a.name)}</a></details>`;
}
function renderDiff(text) {
  return `<pre class="diff">${text.split("\n").map((l) => {
    const c = l.startsWith("+++") || l.startsWith("---") || l.startsWith("diff ") || l.startsWith("index ") ? "meta"
      : l.startsWith("@@") ? "hunk" : l.startsWith("+") ? "add" : l.startsWith("-") ? "del" : "";
    return `<span class="${c}">${esc(l) || " "}</span>`;
  }).join("\n")}</pre>`;
}
function choicesHTML(m, compact) {
  const cs = m.data?.choices;
  if (!cs?.length || m.answered) return "";
  return `<div class="choices ${compact ? "compact" : ""}">${cs.map((c, i) =>
    `<button type="button" class="choice ${m.data.recommend === i + 1 ? "rec" : ""}" data-choice="${i + 1}" data-q="${m.id}" data-thread="${m.thread_id}">${esc(c)}${m.data.recommend === i + 1 ? ` <span class="rec-tag">recommended</span>` : ""}</button>`).join("")}</div>`;
}
const progressBar = (p) => p && p.total ? `<div class="progress" title="${p.done}/${p.total}${p.label ? " " + esc(p.label) : ""}"><div style="width:${Math.round(100 * p.done / p.total)}%"></div></div>` : "";
const planCount = (plan) => plan?.length ? `${plan.filter((p) => p.done).length}/${plan.length}` : "";
function nowLine(t, cls = "") {
  if (!t.now) return "";
  return `<div class="now ${cls}"><span class="dot st-running"></span><span class="now-txt">${esc(t.now)}</span><span class="when">${ago(t.now_at)}</span></div>`;
}

// ---------- grouping ----------
function groups(ts) {
  return {
    needs: ts.filter((t) => t.open_questions > 0),
    idle: ts.filter((t) => t.open_questions === 0 && t.status === "idle"),
    running: ts.filter((t) => t.open_questions === 0 && (t.status === "running" || t.status === "waiting")),
    finished: ts.filter((t) => t.open_questions === 0 && (t.status === "done" || t.status === "failed")),
  };
}

// ---------- sidebar ----------
function renderSidebar() {
  const f = state.filter.toLowerCase();
  const ts = state.threads.filter((t) => !f || [t.agent, t.title, t.repo, t.last_message, t.summary].join(" ").toLowerCase().includes(f));
  const g = groups(ts);
  const item = (t) => `
    <a class="titem ${t.id === state.current ? "active" : ""}" href="#/t/${t.id}">
      <div class="row1"><span class="dot st-${t.open_questions ? "waiting" : t.status}"></span>
        <span class="ttl">${esc(t.title || t.repo || "Untitled")}</span>
        ${t.open_questions ? `<span class="count">${t.open_questions}</span>` : `<span class="when" title="${fullTime(t.updated_at)}">${ago(t.updated_at, false)}</span>`}
      </div>
      <div class="row2">${agentShort(t.agent)} · ${esc(plain(t.open_question || (t.status === "running" && t.now) || t.summary || t.last_message) || t.host)}</div>
    </a>`;
  const sec = (name, xs) => xs.length ? `<div class="group"><span>${name}</span><span>${xs.length}</span></div>${xs.map(item).join("")}` : "";
  // Finished threads stay out of the way until wanted (or searched for).
  const finOpen = !!f || !!state.sideFinishedOpen || g.finished.some((t) => t.id === state.current);
  const finished = g.finished.length ? `<details class="sgroup" data-fold="sideFinishedOpen" ${finOpen ? "open" : ""}><summary><span><span class="chev">▸</span>Finished</span><span>${g.finished.length}</span></summary>${g.finished.map(item).join("")}</details>` : "";
  $("#threads").innerHTML = sec("Needs you", g.needs) + sec("Running", g.running) + sec("Listening", g.idle) + finished
    || `<div class="group"><span>No threads yet</span></div>`;
  const attention = g.needs.length;
  document.title = attention ? `(${attention}) hub` : "hub";
}

// ---------- home ----------
function renderHome() {
  const home = $("#home");
  if (home.contains(document.activeElement) && document.activeElement.tagName === "TEXTAREA") {
    state.deferHome = true; // don't wipe a half-typed answer
    return;
  }
  state.deferHome = false;
  const g = groups(state.threads);
  const meta = (t) => `<div class="card-meta"><span class="m-hide">🤖 ${HARNESS[t.agent_kind] || agentShort(t.agent)}</span>${t.repo ? `<span>📦 ${esc(t.repo.split("/").pop())}</span>` : ""}${t.host ? `<span>🖥 ${esc(t.host)}${t.worker_state === "paused" ? " · paused" : t.worker_state === "creating" ? " · starting" : ""}</span>` : ""}<span title="${fullTime(t.updated_at)}">⏱ ${ago(t.updated_at)}</span></div>`;

  const needCard = (t) => `
    <div class="card attn" data-thread="${t.id}">
      <div class="card-top"><span class="dot st-waiting"></span><a class="card-title" href="#/t/${t.id}">${esc(t.title || "Untitled")}</a>${t.open_questions > 1 ? `<span class="count">${t.open_questions}</span>` : ""}</div>
      ${meta(t)}
      <div class="question">${md(t.open_question)}</div>
      ${choicesHTML({ id: t.open_question_id, thread_id: t.id, data: t.open_question_data, answered: false }, true)}
      <form class="quick" data-thread="${t.id}" data-reply="${t.open_question_id}">
        <textarea rows="1" placeholder="Answer…" enterkeyhint="send"></textarea><button class="btn">Send</button>
      </form>
    </div>`;
  const idleCard = (t) => `
    <div class="card attn idle" data-thread="${t.id}">
      <div class="card-top"><span class="dot st-idle"></span><a class="card-title" href="#/t/${t.id}">${esc(t.title || "Untitled")}</a></div>
      ${meta(t)}
      <div class="card-body">${esc(plain(t.last_message || t.summary))}</div>
      <form class="quick" data-thread="${t.id}">
        <textarea rows="1" placeholder="Reply to continue…" enterkeyhint="send"></textarea><button class="btn">Send</button>
      </form>
    </div>`;
  const runCard = (t) => {
    const nextStep = (t.plan || []).find((p) => !p.done);
    return `
    <div class="card clickable" data-href="#/t/${t.id}">
      <div class="card-top"><span class="dot st-running"></span><span class="card-title">${esc(t.title || "Untitled")}</span></div>
      ${meta(t)}
      ${nowLine(t)}
      ${t.progress ? `<div class="card-progress">${progressBar(t.progress)}<span>${t.progress.done}/${t.progress.total}${t.progress.label ? " " + esc(t.progress.label) : ""}</span></div>` : ""}
      <div class="card-body">${esc(plain(t.last_message) || (t.now ? "" : "Starting…"))}</div>
      ${t.plan?.length ? `<div class="card-meta plan-line"><span>☑ Plan ${planCount(t.plan)}</span>${nextStep ? `<span class="ell">▸ ${esc(nextStep.text)}</span>` : `<span class="ell">all steps done</span>`}</div>` : ""}
      ${chips(t.artifacts)}
      <div class="card-meta m-hide"><span>Started ${ago(t.created_at)}</span></div>
    </div>`;
  };
  const finRow = (t) => `
    <a class="frow" href="#/t/${t.id}">
      <span class="dot st-${t.status}"></span><span class="ft">${esc(t.title || "Untitled")}</span>
      <span class="fs">${esc(plain(t.summary || t.last_message))}</span>
      ${t.artifacts.some((a) => a.kind === "pr") ? `<span class="chip pr">⇄ PR</span>` : ""}
      <span class="when">${ago(t.updated_at, false)}</span>
    </a>`;

  const vms = state.vms.vms || [];
  const vmUp = vms.filter((v) => v.status === "running").length, vmLinger = vms.filter((v) => v.lingering).length;
  const tile = (n, label, cls, href, sub = "") => `<a class="tile ${cls}" href="${href}"><span class="tile-n">${n}</span><span class="tile-l">${label}</span>${sub ? `<span class="tile-s">${sub}</span>` : ""}</a>`;
  const tiles = [
    tile(g.needs.length, "Need you", g.needs.length ? "st-waiting hot" : "st-waiting", "#sec-needs"),
    tile(g.running.length, "Running", "st-running", "#sec-running"),
    tile(g.idle.length, "Listening", "st-idle", "#sec-idle"),
    state.vms.enabled ? tile(vmUp, vmUp === 1 ? "VM up" : "VMs up", vmLinger ? "st-failed hot" : "st-done", "#sec-vms",
      vmLinger ? `${vmLinger} idle` : vms.length > vmUp ? `${vms.length - vmUp} paused` : "")
      : tile(g.finished.length, "Finished", "st-done", "#sec-finished"),
  ].join("");
  const conn = `<span id="conn-m" class="conn ${$("#conn").classList.contains("on") ? "on" : ""}" title="Live updates"></span>`;
  const menuItems = [
    `<button type="button" class="menu-item refresh-btn">↻ <span>Refresh</span></button>`,
    pushButton("menu-item"),
    state.config.litellm_url ? `<a class="menu-item" href="${esc(state.config.litellm_url)}" target="_blank" rel="noopener">💰 <span>LiteLLM costs</span> <i>↗</i></a>` : "",
  ].join("");
  const menu = `<div class="menu"><button type="button" class="icon-btn menu-btn" aria-label="Menu" aria-expanded="${state.menuOpen ? "true" : "false"}"><svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><path d="M4 7h16M4 12h16M4 17h16"/></svg></button>${state.menuOpen ? `<div class="menu-pop">${menuItems}</div>` : ""}</div>`;

  let html = `<div class="home-head"><h1><span class="logo">🛰️</span> Dashboard</h1>${conn}<div class="head-actions">${state.config.launcher ? `<button class="btn new-task-btn">+ <span>New task</span></button>` : ""}${menu}</div></div>
    <div class="tiles">${tiles}</div>`;
  html += `<div class="dash"><div class="dash-main">`;
  if (g.needs.length) html += `<div class="section" id="sec-needs"><h2>Needs you</h2><div class="cards">${g.needs.map(needCard).join("")}</div></div>`;
  html += `<div class="section" id="sec-running"><h2>Running now</h2>${g.running.length ? `<div class="cards">${g.running.map(runCard).join("")}</div>`
    : `<div class="empty-state">Nothing running. Agents appear here when they run <code>hub join</code> or <code>hub agent</code>.</div>`}</div>`;
  if (g.idle.length) html += `<div class="section" id="sec-idle"><h2>Listening for your reply</h2><div class="cards">${g.idle.map(idleCard).join("")}</div></div>`;
  if (g.finished.length) html += `<details class="section fold finished" id="sec-finished" data-fold="finishedOpen" ${state.finishedOpen ? "open" : ""}><summary><h2><span class="chev">▸</span>Finished <span class="muted">${g.finished.length}</span></h2></summary><div class="rows">${g.finished.slice(0, 25).map(finRow).join("")}</div></details>`;
  html += `</div>${state.vms.enabled ? `<aside class="dash-side">${vmSection()}</aside>` : ""}</div>`;
  const bl = buildLink("build-link");
  if (bl) html += `<footer class="home-foot">hub ${bl} · deployed ${ago(Date.parse(state.config.build.started_at))}</footer>`;
  home.innerHTML = html;
}

// ---------- worker VMs ----------
const VMSTATUS = { running: "Running", paused: "Paused", stopped: "Stopped", starting: "Starting", creating: "Starting" };
const mem = (b) => b ? `${Math.round(b / (1 << 30))} GB` : "";
const until = (ms) => { const d = (ms - Date.now()) / 1000; return d <= 60 ? "within a minute" : `in ${ago(Date.now() - d * 1000, false)}`; };
function vmSection() {
  const { vms = [], error, checked_at } = state.vms;
  const row = (v) => {
    const btns = [];
    if (v.status === "running") btns.push(`<button class="wbtn" data-vm="${esc(v.name)}" data-action="pause">Pause</button>`);
    if (v.status === "paused" && !v.orphan) btns.push(`<button class="wbtn" data-vm="${esc(v.name)}" data-action="resume">Resume</button>`);
    btns.push(`<button class="wbtn danger" data-vm="${esc(v.name)}" data-action="delete">Delete</button>`);
    const owner = v.orphan
      ? `<span class="vm-orphan">No live task${v.thread_id ? ` · was <a href="#/t/${v.thread_id}">#${v.thread_id}</a>` : ""}</span>`
      : `<a href="#/t/${v.thread_id}" class="vm-thread"><span class="dot st-${v.thread_status}"></span><span class="ell">${esc(v.thread_title || "#" + v.thread_id)}</span></a>`;
    const facts = [
      `up ${ago(v.created_at, false)}`,
      v.active_at && `<span class="m-hide">last activity ${ago(v.active_at)}</span>`,
      [v.cpus && `${v.cpus} CPU`, mem(v.memory)].filter(Boolean).join(" · ") && `<span class="m-hide">${[v.cpus && `${v.cpus} CPU`, mem(v.memory)].filter(Boolean).join(" · ")}</span>`,
      v.next_action && `<span title="${fullTime(v.next_action_at)}">auto-${v.next_action} ${until(v.next_action_at)}</span>`,
    ].filter(Boolean).map((f) => f.startsWith("<span") ? f : `<span>${f}</span>`).join("");
    return `<div class="vm ${v.lingering ? "linger" : ""}">
      <div class="vm-top"><span class="vm-name">🖥 ${esc(v.name)}</span><span class="wstate ${v.status}">${VMSTATUS[v.status] || esc(v.status)}</span>${v.lingering ? `<span class="wstate failed" title="Running while nothing is happening">Idle</span>` : ""}
        ${v.status === "running" ? `<a class="vm-term" href="https://${esc(v.name)}.xterm.exe.xyz/" target="_blank" rel="noopener" title="Terminal">⌨</a>` : ""}</div>
      <div class="vm-owner">${owner}</div>
      <div class="card-meta">${facts}</div>
      <div class="vm-actions">${btns.join("")}</div>
    </div>`;
  };
  const cards = (xs) => `<div class="vms">${xs.map(row).join("")}</div>`;
  const isOpen = (v) => v.status === "running" || v.status === "creating" || v.status === "starting";
  const openVMs = vms.filter(isOpen), parked = vms.filter((v) => !isOpen(v));
  let body;
  if (error) body = `<div class="empty-state">Couldn't list VMs: ${esc(error)}</div>`;
  else if (!vms.length) body = `<div class="empty-state">No worker VMs. Each task gets one; it pauses after ${esc(state.config.pause_after || "10m")} of quiet and is deleted after ${esc(state.config.delete_after || "72h")}.</div>`;
  else {
    body = openVMs.length ? cards(openVMs) : `<div class="empty-state">No VM is running right now.</div>`;
    // Paused and stopped machines stay available, but folded away.
    if (parked.length) body += `<details class="vm-more" data-fold="vmParkedOpen" ${state.vmParkedOpen ? "open" : ""}><summary><span class="chev">▸</span>${parked.length} paused or stopped</summary>${cards(parked)}</details>`;
  }
  const expanded = state.vmsOpen ?? true;
  const n = openVMs.length;
  return `<details class="section fold" id="sec-vms" data-fold="vmsOpen" ${expanded ? "open" : ""}><summary><h2><span class="chev">▸</span> Open VMs${n ? ` <span class="muted">${n}</span>` : ""}${parked.length ? `<span class="muted h2-sub">${parked.length} paused</span>` : ""}<button class="wbtn refresh" data-vm-refresh title="Check exe.dev now${checked_at ? ` · checked ${ago(checked_at)}` : ""}">↻</button></h2></summary>${body}</details>`;
}
let vmsLoading = null, vmsLast = 0;
async function loadVMs(fresh = false) {
  if (vmsLoading) return vmsLoading;
  if (!fresh && Date.now() - vmsLast < 10_000) return;
  vmsLast = Date.now();
  vmsLoading = api(`/api/vms${fresh ? "?fresh=1" : ""}`).then((v) => {
    state.vms = v;
    if (!state.current) renderHome();
  }).catch(console.error).finally(() => { vmsLoading = null; });
  return vmsLoading;
}

// ---------- worker ----------
const WSTATE = { creating: "Starting", running: "Running", paused: "Paused", deleted: "Deleted", failed: "Failed" };
function workerStrip(t) {
  if (!t.worker_vm) return "";
  const st = t.worker_state;
  const btns = [];
  if (st === "running") btns.push(`<button class="wbtn" data-worker="pause">Pause</button>`);
  if (st === "paused") btns.push(`<button class="wbtn" data-worker="resume">Resume</button>`);
  if (st === "running") btns.push(`<button class="wbtn" data-worker="resume" title="Restart the agent's listener; use it if a reply isn't being picked up">Restart listener</button>`);
  if (st !== "deleted" && st !== "creating") btns.push(`<button class="wbtn danger" data-worker="delete">Delete VM</button>`);
  const term = st === "running" ? `<a class="chip" href="https://${esc(t.worker_vm)}.xterm.exe.xyz/" target="_blank" rel="noopener">⌨ terminal</a>` : "";
  const open = state.workerOpen ?? !phone.matches;
  return `<details class="worker-box" ${open ? "open" : ""}><summary><span class="vmname">🖥 ${esc(t.worker_vm)}</span><span class="wstate ${st}">${WSTATE[st] || esc(st)}</span></summary><div class="worker">${term}${btns.join("")}</div></details>`;
}

// Merge policy of a hub task (see cmd/hub/merge.go): the gate on GitHub
// asks the hub, and only you can change the answer here.
const MERGE_LABEL = { auto: "🔓 Auto-merge", ask: "🔒 Merge needs your approval", approved: "✅ Merge approved" };
function mergeStrip(t) {
  if (!t.worker_vm || !t.repo || !t.merge) return "";
  const btns = [];
  if (t.merge_pending_sha) btns.push(`<button class="wbtn primary" data-merge="approve" title="Lets exactly this commit merge; a later push needs approving again">Approve merge${t.merge_pending_pr ? ` of PR #${t.merge_pending_pr}` : ""} (${esc(t.merge_pending_sha.slice(0, 7))})</button>`);
  if (t.merge !== "auto") btns.push(`<button class="wbtn" data-merge="auto">Allow auto-merge</button>`);
  if (t.merge !== "ask") btns.push(`<button class="wbtn" data-merge="ask">Require my approval</button>`);
  return `<div class="merge-box"><b>${MERGE_LABEL[t.merge] || esc(t.merge)}</b><span class="why">${esc(t.merge_reason)}</span>${btns.join("")}</div>`;
}

// ---------- thread ----------
function renderThread() {
  const t = state.thread;
  if (!t) return;
  const st = t.open_questions ? "waiting" : t.status;
  $("#thread-head").innerHTML = `
    <div class="th-top"><a class="back" href="#/" aria-label="Back">‹</a><h1>${esc(t.title || "Untitled")}</h1><span class="d-only">${pill(st)}</span>${refreshBtn}</div>
    <div class="th-meta">
      <span class="m-only">${pill(st)}</span>
      <span class="m-hide">🤖 <b>${esc(t.agent)}</b></span>
      ${t.repo ? `<span>📦 ${esc(t.repo.split("/").pop())}${t.branch ? ` @ ${esc(t.branch)}` : ""}</span>` : ""}
      ${t.host && !t.worker_vm ? `<span>🖥 ${esc(t.host)}</span>` : ""}
      <span title="${fullTime(t.created_at)}">${ago(t.created_at)}</span>
      <span class="m-hide">#${t.id}</span>
    </div>
    ${chips(t.artifacts)}
    ${mergeStrip(t)}
    ${workerStrip(t)}`;

  // What's going on, in one line, above the conversation.
  const banner = $("#banner");
  const openQ = state.messages.find((m) => m.kind === "ask" && !m.answered);
  if (t.worker_state === "creating") {
    banner.className = "running";
    banner.innerHTML = `<span class="b-ico"><span class="dot st-running"></span></span><div class="b-txt">Starting a worker VM and setting it up. This takes about a minute.</div>`;
  } else if (openQ) {
    banner.className = "waiting";
    banner.innerHTML = `<span class="b-ico">⏳</span><div class="b-txt"><strong>Waiting for your answer</strong><span class="b-sub">${esc(plain(openQ.body).slice(0, 220))}</span></div>`;
  } else if (t.status === "idle") {
    banner.className = "idle";
    banner.innerHTML = `<span class="b-ico">💬</span><div class="b-txt"><strong>Listening</strong>Its turn ended. Send a message and it picks up where it left off.</div>`;
  } else if (t.status === "running" && !t.now) { // with "now", the live panel says it
    banner.className = "running";
    banner.innerHTML = `<span class="b-ico"><span class="dot st-running"></span></span><div class="b-txt">Working · last update ${ago(t.updated_at)}. Messages reach it at its next step; ⚡ interrupts it now.</div>`;
  } else {
    banner.className = "";
  }
  banner.hidden = !banner.className;

  renderLive(t);
  const byId = Object.fromEntries(state.messages.map((m) => [m.id, m]));
  const box = $("#messages");
  const nearBottom = box.scrollHeight - box.scrollTop - box.clientHeight < 120;
  box.innerHTML = state.messages.map((m) => {
    const when = `<span title="${fullTime(m.created_at)}">${ago(m.created_at)}</span>`;
    if (m.author === "system" || m.kind === "artifact") {
      return `<div class="event" data-mid="${m.id}"><span class="body">${md(m.body)}</span> · ${when}</div>`;
    }
    if (m.kind === "status") {
      const [first, ...rest] = m.body.split("\n\n");
      const st = (first.match(/→ (\w+)/) || [])[1] || "";
      if (rest.length && (st === "done" || st === "failed" || st === "idle")) {
        return `<div class="event summary" data-mid="${m.id}"><div class="lbl"><span class="dot st-${st}"></span>${STATUS[st] || st} · ${when}</div><div class="body">${md(rest.join("\n\n"))}</div></div>`;
      }
      return `<div class="event"><span class="dot st-${st}"></span> ${STATUS[st] || esc(first)} · ${when}</div>`;
    }
    const human = m.author === "human";
    const quoted = m.reply_to && byId[m.reply_to] ? `<div class="quote">↪ ${esc(plain(byId[m.reply_to].body).slice(0, 140))}</div>` : "";
    const label = {
      ask: m.answered ? "asked · answered" : "asked", decide: "📌 decision", blocked: "🚧 blocked",
      diff: "diff", log: "log", interrupt: "⚡ interrupt", stop: "⏹ stop",
    }[m.kind] || "";
    const btn = m.kind === "ask" && !m.answered ? `<button class="answer-btn" data-answer="${m.id}">Answer</button>` : "";
    const picked = m.data?.choice ? `<div class="picked">✓ ${esc(m.data.label || "choice " + m.data.choice)}</div>` : "";
    const text = m.body === "📎" ? "" : (m.data?.choice && m.body === m.data.label ? "" : md(m.body));
    const content = m.kind === "diff" || m.kind === "log" ? blobHTML(m) : `${quoted}${picked}${text}${attachmentsHTML(m)}${choicesHTML(m)}`;
    return `<div class="msg ${human ? "human" : "agent"} ${m.kind} ${m.kind === "ask" && !m.answered ? "open" : ""}" data-mid="${m.id}">
      <div class="avatar">${human ? "You" : "🤖"}</div>
      <div class="bubble"><div class="head"><b>${human ? "You" : agentShort(t.agent)}</b><span>${label}</span>${when}${btn}</div>
      <div class="body">${content}</div></div></div>`;
  }).join("");
  if (nearBottom || box.dataset.thread !== String(t.id)) box.scrollTop = box.scrollHeight;
  box.dataset.thread = String(t.id);
  for (const d of box.querySelectorAll("details.blob")) if (openBlobs.has(d.dataset.blob)) { d.open = true; loadBlob(d); }
  renderComposerTools();

  if (state.replyTo && !state.messages.some((m) => m.id === state.replyTo && !m.answered)) state.replyTo = null;
  if (state.replyTo === null && openQ) state.replyTo = openQ.id; // null = default; 0 = plain message
  renderReplying();
}

// The agent's live state: what it's doing now, its progress and its plan.
function renderLive(t) {
  const el = $("#live");
  const plan = t.plan || [];
  if (!plan.length && !t.progress && !t.now) { el.hidden = true; el.innerHTML = ""; return; }
  if (state.planOpen === null) state.planOpen = matchMedia("(min-width: 761px)").matches;
  el.hidden = false;
  el.innerHTML = `
    ${nowLine(t)}
    ${t.progress ? `<div class="live-row">${progressBar(t.progress)}<span class="live-lbl">${t.progress.done}/${t.progress.total}${t.progress.label ? " · " + esc(t.progress.label) : ""}</span></div>` : ""}
    ${plan.length ? `<details class="plan" ${state.planOpen ? "open" : ""}><summary>Plan <span class="muted">${planCount(plan)} done</span></summary>
      <ol>${plan.map((p) => `<li class="${p.done ? "done" : ""}"><span class="box">${p.done ? "✓" : ""}</span>${esc(p.text)}</li>`).join("")}</ol></details>` : ""}`;
  const d = $("details.plan", el);
  if (d) d.ontoggle = () => { state.planOpen = d.open; };
}

const openBlobs = new Set(), blobCache = new Map();
async function loadBlob(d) {
  const id = d.dataset.blob, body = $(".blob-body", d);
  try {
    if (!blobCache.has(id)) {
      const res = await fetch(`/api/attachments/${id}`);
      if (!res.ok) throw new Error((await res.json().catch(() => ({}))).error || res.statusText);
      let txt = await res.text();
      if (txt.length > 400_000) txt = txt.slice(0, 400_000) + "\n… (truncated; download for the rest)";
      blobCache.set(id, txt);
    }
    const txt = blobCache.get(id);
    body.innerHTML = d.classList.contains("diff") ? renderDiff(txt) : `<pre class="log">${esc(txt)}</pre>`;
  } catch (e) { body.textContent = "Couldn't load: " + e.message; }
}

function renderReplying() {
  const el = $("#replying");
  const q = state.messages.find((m) => m.id === state.replyTo);
  $("#input").placeholder = q ? "Your answer…" : state.thread?.status === "idle" ? "Reply to continue…" : "Message the agent…";
  if (!q) { el.hidden = true; return; }
  el.hidden = false;
  el.innerHTML = `<span>↪ Answering “${esc(plain(q.body).slice(0, 120))}”</span><button type="button" id="clear-reply">Send as a new message</button>`;
  $("#clear-reply").onclick = () => { state.replyTo = 0; renderReplying(); };
}

async function loadThreads() {
  const { threads } = await api("/api/threads?limit=300");
  state.threads = threads;
  renderSidebar();
  if (!state.current) renderHome();
}

async function loadThread(id) {
  const { thread, messages } = await api(`/api/threads/${id}`);
  if (state.current !== id) return;
  state.thread = thread;
  state.messages = messages;
  renderThread();
}

// ---------- header menu ----------
document.addEventListener("click", (ev) => {
  const inMenu = ev.target.closest(".menu");
  const toggle = ev.target.closest(".menu-btn");
  if (!state.menuOpen && !toggle) return;
  if (inMenu && !toggle && !ev.target.closest(".menu-item")) return;
  state.menuOpen = toggle ? !state.menuOpen : false;
  if (!state.current) renderHome();
});

// ---------- refresh ----------
// An installed app has no browser reload button: this reloads the page, which
// also picks up a newly deployed hub.
const refreshBtn = `<button type="button" class="icon-btn refresh-btn" aria-label="Refresh" title="Refresh"><svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M21 12a9 9 0 11-3-6.7"/><path d="M21 3v6h-6"/></svg></button>`;
document.addEventListener("click", async (ev) => {
  const b = ev.target.closest(".refresh-btn");
  if (!b) return;
  b.classList.add("spin");
  try { const reg = await (swReg || Promise.resolve(null)); if (reg) await reg.update(); } catch {}
  location.reload();
});

// ---------- push notifications ----------
// The service worker shows pushes and sends us the thread to open on a tap.
const standalone = navigator.standalone === true || matchMedia("(display-mode: standalone)").matches;
const iOS = /iPhone|iPad|iPod/.test(navigator.userAgent) || (navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1);
const pushSupported = "serviceWorker" in navigator && "PushManager" in window && "Notification" in window;
const b64ToBytes = (b64) => Uint8Array.from(atob(b64.replace(/-/g, "+").replace(/_/g, "/").padEnd(Math.ceil(b64.length / 4) * 4, "=")), (c) => c.charCodeAt(0));
let swReg = null;
if ("serviceWorker" in navigator) {
  swReg = navigator.serviceWorker.register("sw.js").catch((e) => { console.error("sw", e); return null; });
  navigator.serviceWorker.addEventListener("message", (ev) => {
    if (ev.data && ev.data.type === "open") {
      if (ev.data.hash) location.hash = ev.data.hash; else location.hash = "#/";
      scheduleRefresh(true);
    }
  });
}
function pushButton(cls = "btn ghost") {
  const label = { on: "🔔 <span>Alerts on</span>", off: "🔕 <span>Enable alerts</span>", denied: "🔕 <span>Alerts blocked</span>", install: "🔕 <span>Alerts: install app</span>" }[state.push];
  return label ? `<button type="button" class="${cls} push-btn">${label}</button>` : "";
}
async function pushState() {
  if (!pushSupported) return iOS && !standalone ? "install" : "unsupported";
  if (Notification.permission === "denied") return "denied";
  const reg = swReg && await swReg;
  const sub = reg && await reg.pushManager.getSubscription();
  return sub && Notification.permission === "granted" ? "on" : "off";
}
async function enablePush() {
  const perm = await Notification.requestPermission();
  if (perm !== "granted") throw new Error("Notifications are blocked. Turn them on for hub in Settings.");
  const reg = await (await swReg) ;
  if (!reg) throw new Error("The service worker didn't start.");
  const { publicKey } = await api("/api/push/key");
  const sub = (await reg.pushManager.getSubscription()) || await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: b64ToBytes(publicKey) });
  await sendSub(sub);
}
const sendSub = (sub) => { const { endpoint, keys } = sub.toJSON(); return api("/api/push/subscribe", { method: "POST", body: JSON.stringify({ endpoint, keys }) }); };
async function disablePush() {
  const reg = await swReg;
  const sub = reg && await reg.pushManager.getSubscription();
  if (!sub) return;
  await api("/api/push/unsubscribe", { method: "POST", body: JSON.stringify({ endpoint: sub.endpoint }) }).catch(() => {});
  await sub.unsubscribe();
}
async function refreshPushButtons() {
  state.push = await pushState();
  if (!state.current) renderHome(); // the dashboard draws the button from state.push
  // A renewed subscription needs to reach the hub again.
  if (state.push === "on") { const reg = await swReg; const sub = await reg.pushManager.getSubscription(); sendSub(sub).catch(() => {}); }
}
document.addEventListener("click", async (ev) => {
  const b = ev.target.closest(".push-btn");
  if (!b) return;
  try {
    if (state.push === "install") alert("On iPhone, notifications only work from the installed app.\n\nIn Safari: Share → Add to Home Screen → Add. Then open hub from the new icon and tap this again.");
    else if (state.push === "denied") alert("Notifications are blocked for hub. Allow them in iOS Settings → Notifications → hub (or your browser's site settings).");
    else if (state.push === "on") { if (confirm("Turn off notifications on this device?")) await disablePush(); }
    else await enablePush();
  } catch (e) { alert(e.message); }
  refreshPushButtons();
});

// ---------- routing ----------
async function route() {
  const m = location.hash.match(/^#\/t\/(\d+)/);
  const id = m ? Number(m[1]) : null;
  if (id !== state.current) { state.workerOpen = undefined; state.replyTo = null; state.planOpen = null; $("#input").value = ""; autoGrow($("#input")); clearPending(); }
  state.current = id;
  $("#home").hidden = !!id;
  $("#thread").hidden = !id;
  renderSidebar();
  if (!id) { state.thread = null; renderHome(); loadVMs(); return; }
  try {
    await loadThread(id);
    if (!coarse) $("#input").focus({ preventScroll: true });
  } catch (e) {
    $("#thread-head").innerHTML = `<div class="th-top"><a class="back" href="#/">‹</a><h1>${esc(e.message)}</h1>${refreshBtn}</div>`;
    $("#messages").innerHTML = "";
    $("#banner").hidden = true;
  }
}

// ---------- live updates ----------
let refreshTimer = null;
function scheduleRefresh(threadChanged) {
  if (threadChanged) state.dirtyThread = true;
  clearTimeout(refreshTimer);
  refreshTimer = setTimeout(async () => {
    const reloadThread = state.dirtyThread && state.current;
    state.dirtyThread = false;
    await Promise.all([loadThreads(), reloadThread ? loadThread(state.current) : null, state.current ? null : loadVMs()]).catch(console.error);
  }, 150);
}

function setConn(on) {
  for (const el of document.querySelectorAll(".conn")) el.classList.toggle("on", on);
}
function connect() {
  const es = new EventSource("/api/events");
  es.onopen = () => { setConn(true); scheduleRefresh(true); };
  es.onerror = () => setConn(false);
  es.onmessage = (ev) => scheduleRefresh(JSON.parse(ev.data).thread_id === state.current);
}
// Phones suspend background tabs; catch up when the page comes back.
document.addEventListener("visibilitychange", () => { if (!document.hidden) scheduleRefresh(true); });

// ---------- input ----------
function autoGrow(el) { el.style.height = "auto"; el.style.height = Math.min(el.scrollHeight, window.innerHeight * 0.4) + "px"; }
function submitOnEnter(ev, form) {
  if (ev.key === "Enter" && !ev.shiftKey && !coarse && !ev.isComposing) { ev.preventDefault(); form.requestSubmit(); }
}

// ---------- composer: files, interrupt, stop ----------
function renderPending() {
  const el = $("#pending");
  el.hidden = !state.pending.length;
  el.innerHTML = state.pending.map((f, i) => `<span class="pend">${f.url ? `<img src="${f.url}" alt="">` : "📎"}<span>${esc(f.file.name || "pasted image")}</span><button type="button" data-unpend="${i}" aria-label="Remove">✕</button></span>`).join("");
}
function addFiles(files) {
  for (const file of files) {
    if (state.config.max_upload && file.size > state.config.max_upload) { alert(`${file.name} is larger than ${size(state.config.max_upload)}.`); continue; }
    state.pending.push({ file, url: file.type.startsWith("image/") ? URL.createObjectURL(file) : null });
  }
  renderPending();
}
function clearPending() {
  for (const f of state.pending) if (f.url) URL.revokeObjectURL(f.url);
  state.pending = [];
  renderPending();
}
// The interrupt button shows while the agent works: with text it interrupts
// (the agent drops what it's doing and reads your message); empty, it stops.
function renderComposerTools() {
  const t = state.thread, btn = $("#interrupt");
  $("#attach").hidden = !state.config.attachments;
  const working = t && (t.status === "running" || t.status === "waiting") && t.worker_state !== "creating";
  btn.hidden = !working;
  if (!working) return;
  const hasText = $("#input").value.trim() || state.pending.length;
  btn.innerHTML = hasText ? "⚡" : "⏹";
  btn.title = hasText ? "Interrupt: stop the agent's current step and handle this message now" : "Stop the agent's current turn";
  btn.setAttribute("aria-label", hasText ? "Interrupt with this message" : "Stop the agent");
}
async function send(kind) {
  const input = $("#input"), body = input.value.trim();
  if (!state.current || (!body && !state.pending.length && kind !== "stop")) return;
  if (kind === "stop" && !confirm("Stop the agent's current turn? It keeps its context, and you can reply to continue.")) return;
  for (const b of [$("#send"), $("#interrupt")]) b.disabled = true;
  try {
    const ids = [];
    for (const f of state.pending) ids.push((await uploadFile(state.current, f.file)).id);
    await sendHuman(state.current, body, kind === "say" ? state.replyTo : null, { kind, ...(ids.length ? { attachments: ids } : {}) });
    input.value = ""; autoGrow(input);
    clearPending();
    state.replyTo = null;
    await loadThread(state.current);
  } catch (e) {
    alert("Couldn't send: " + e.message);
  } finally {
    for (const b of [$("#send"), $("#interrupt")]) b.disabled = false;
  }
}
$("#composer").addEventListener("submit", (ev) => { ev.preventDefault(); send("say"); });
$("#interrupt").addEventListener("click", () => send($("#input").value.trim() || state.pending.length ? "interrupt" : "stop"));
$("#attach").addEventListener("click", () => $("#file-input").click());
$("#file-input").addEventListener("change", (ev) => { addFiles(ev.target.files); ev.target.value = ""; renderComposerTools(); });
$("#pending").addEventListener("click", (ev) => {
  const i = ev.target.dataset?.unpend;
  if (i === undefined) return;
  const [f] = state.pending.splice(Number(i), 1);
  if (f?.url) URL.revokeObjectURL(f.url);
  renderPending(); renderComposerTools();
});
$("#input").addEventListener("paste", (ev) => {
  const files = [...(ev.clipboardData?.files || [])];
  if (files.length && state.config.attachments) { ev.preventDefault(); addFiles(files); renderComposerTools(); }
});
$("#input").addEventListener("input", renderComposerTools);

// Answer buttons on questions with choices (thread view and home cards).
document.addEventListener("click", async (ev) => {
  const b = ev.target.closest("button.choice");
  if (!b) return;
  const label = b.textContent.replace(/recommended$/, "").trim();
  for (const x of b.parentElement.querySelectorAll("button")) x.disabled = true;
  try {
    await sendHuman(Number(b.dataset.thread), label, Number(b.dataset.q), { data: { choice: Number(b.dataset.choice), label } });
    if (state.current) await loadThread(state.current); else await loadThreads();
  } catch (e) {
    alert("Couldn't send: " + e.message);
    for (const x of b.parentElement.querySelectorAll("button")) x.disabled = false;
  }
});

// Diffs and logs load from the object store when opened.
$("#messages").addEventListener("toggle", (ev) => {
  const d = ev.target;
  if (!d.matches?.("details.blob")) return;
  if (d.open) { openBlobs.add(d.dataset.blob); loadBlob(d); } else openBlobs.delete(d.dataset.blob);
}, true);

// Long-press (or right-click) a message for a menu: copy its text, or pick
// out part of it. The text copied is the message's own Markdown source.
const MENU_HOLD_MS = 450, MENU_SLOP = 10;
let holdTimer = null, holdAt = null, menuMsg = null, justHeld = 0;

function openMsgMenu(mid) {
  const m = state.messages.find((x) => x.id === Number(mid));
  if (!m || !m.body || m.body === "📎") return;
  menuMsg = m;
  const dlg = $("#msg-menu");
  $("#mm-copy", dlg).textContent = "Copy message";
  $("#mm-pick-area", dlg).hidden = true;
  $("#mm-actions", dlg).hidden = false;
  $("#mm-preview", dlg).textContent = plain(m.body).slice(0, 140);
  navigator.vibrate?.(12);
  justHeld = Date.now();
  if (!dlg.open) dlg.showModal();
}

async function copyText(text) {
  try {
    await navigator.clipboard.writeText(text);
    return true;
  } catch {
    const ta = document.createElement("textarea");
    ta.value = text; ta.style.cssText = "position:fixed;opacity:0;top:0";
    document.body.append(ta); ta.select();
    let ok = false;
    try { ok = document.execCommand("copy"); } catch {}
    ta.remove();
    return ok;
  }
}

function cancelHold() { clearTimeout(holdTimer); holdTimer = null; holdAt = null; }

$("#messages").addEventListener("pointerdown", (ev) => {
  if (ev.pointerType === "mouse" || ev.button > 0) return; // mouse: right-click instead
  const el = ev.target.closest("[data-mid]");
  if (!el || ev.target.closest("a, button, summary, textarea, input, img")) return;
  holdAt = { x: ev.clientX, y: ev.clientY };
  holdTimer = setTimeout(() => { holdTimer = null; justHeld = Date.now(); openMsgMenu(el.dataset.mid); }, MENU_HOLD_MS);
});
$("#messages").addEventListener("pointermove", (ev) => {
  if (holdAt && Math.hypot(ev.clientX - holdAt.x, ev.clientY - holdAt.y) > MENU_SLOP) cancelHold();
});
for (const t of ["pointerup", "pointercancel", "scroll"]) $("#messages").addEventListener(t, cancelHold, { passive: true });
$("#messages").addEventListener("contextmenu", (ev) => {
  const el = ev.target.closest("[data-mid]");
  if (!el || ev.target.closest("textarea, input")) return;
  ev.preventDefault();
  if (Date.now() - justHeld > 600) openMsgMenu(el.dataset.mid);
});
// The finger lifting after a long press must not click whatever is under it.
$("#messages").addEventListener("click", (ev) => { if (Date.now() - justHeld < 600) { ev.preventDefault(); ev.stopPropagation(); } }, true);

$("#msg-menu").addEventListener("click", async (ev) => {
  const dlg = $("#msg-menu");
  if (ev.target === dlg) { if (Date.now() - justHeld > 600) dlg.close(); return; } // the backdrop; not the lift of the press that opened it
  const act = ev.target.closest("[data-mm]")?.dataset.mm;
  if (!act || !menuMsg) return;
  if (act === "copy") {
    const btn = $("#mm-copy", dlg);
    btn.textContent = (await copyText(menuMsg.body)) ? "Copied ✓" : "Couldn't copy: use Select text";
    setTimeout(() => dlg.close(), 700);
  } else if (act === "pick") {
    $("#mm-actions", dlg).hidden = true;
    $("#mm-pick-area", dlg).hidden = false;
    const ta = $("#mm-pick", dlg);
    ta.value = menuMsg.body;
    ta.focus(); ta.select();
  } else if (act === "close") dlg.close();
});

// Images open full size.
document.addEventListener("click", (ev) => {
  const t = ev.target.closest("[data-lightbox]");
  if (!t) return;
  const lb = $("#lightbox"), url = `/api/attachments/${t.dataset.lightbox}`;
  $("img", lb).src = url;
  $(".lb-open", lb).href = url;
  lb.showModal();
});
$("#lightbox").addEventListener("click", (ev) => { if (ev.target.tagName !== "A") $("#lightbox").close(); });

$("#input").addEventListener("input", (ev) => autoGrow(ev.target));
$("#input").addEventListener("keydown", (ev) => submitOnEnter(ev, $("#composer")));
$("#messages").addEventListener("click", (ev) => {
  const id = ev.target.dataset?.answer;
  if (!id) return;
  state.replyTo = Number(id);
  renderReplying();
  $("#input").focus();
});

// Home: answer straight from the card, or open a card.
$("#home").addEventListener("submit", async (ev) => {
  const form = ev.target.closest("form.quick");
  if (!form) return;
  ev.preventDefault();
  const ta = $("textarea", form), body = ta.value.trim();
  if (!body) return;
  const btn = $("button", form);
  btn.disabled = true;
  try {
    await sendHuman(Number(form.dataset.thread), body, Number(form.dataset.reply) || null);
    ta.value = "";
    ta.blur();
    await loadThreads();
  } catch (e) {
    alert("Couldn't send: " + e.message);
    btn.disabled = false;
  }
});
$("#home").addEventListener("input", (ev) => { if (ev.target.tagName === "TEXTAREA") autoGrow(ev.target); });
$("#home").addEventListener("keydown", (ev) => { if (ev.target.tagName === "TEXTAREA") submitOnEnter(ev, ev.target.form); });
$("#home").addEventListener("focusout", () => setTimeout(() => { if (state.deferHome && !state.current) renderHome(); }, 200));
$("#home").addEventListener("click", async (ev) => {
  const tile = ev.target.closest("a.tile");
  if (tile) { ev.preventDefault(); document.querySelector(tile.getAttribute("href"))?.scrollIntoView({ behavior: "smooth", block: "start" }); return; }
  if (ev.target.closest("[data-vm-refresh]")) { ev.preventDefault(); loadVMs(true); return; }
  const vb = ev.target.closest("button[data-vm]");
  if (vb) {
    const { vm, action } = vb.dataset;
    if (action === "delete" && !confirm(`Delete ${vm}? Its disk is gone for good; the thread stays.`)) return;
    vb.disabled = true;
    try {
      await api(`/api/vms/${encodeURIComponent(vm)}`, { method: "POST", body: JSON.stringify({ action }) });
      await loadVMs(true);
    } catch (e) {
      alert(`Couldn't ${action} ${vm}: ${e.message}`);
      vb.disabled = false;
    }
    return;
  }
  const card = ev.target.closest(".card.clickable");
  if (card && !ev.target.closest("a, button, textarea")) location.hash = card.dataset.href;
});

// Remember which collapsible panels the user opened.
document.addEventListener("toggle", (ev) => {
  const d = ev.target;
  if (d.dataset?.fold) state[d.dataset.fold] = d.open;
  else if (d.classList?.contains("worker-box")) state.workerOpen = d.open;
}, true);

// Worker controls in the thread header.
$("#thread-head").addEventListener("click", async (ev) => {
  const merge = ev.target.dataset?.merge;
  if (merge && state.current) {
    ev.target.disabled = true;
    try {
      await api(`/api/threads/${state.current}/merge`, { method: "POST", body: JSON.stringify({ action: merge }) });
      await loadThread(state.current);
    } catch (e) {
      alert(`Couldn't change the merge setting: ${e.message}`);
      ev.target.disabled = false;
    }
    return;
  }
  const action = ev.target.dataset?.worker;
  if (!action || !state.current) return;
  if (action === "delete" && !confirm("Delete this worker VM? The thread stays, but the agent can't be resumed.")) return;
  ev.target.disabled = true;
  try {
    await api(`/api/threads/${state.current}/worker`, { method: "POST", body: JSON.stringify({ action }) });
    await loadThread(state.current);
  } catch (e) {
    alert(`Couldn't ${action} the worker: ${e.message}`);
    ev.target.disabled = false;
  }
});

// New task.
function openNewTask() {
  const sel = $("#task-repo");
  const last = localStorage.getItem("hub.repo") || "";
  sel.innerHTML = `<option value="">No repository</option>` + (state.config.repos || []).map((r) => `<option ${r === last ? "selected" : ""}>${esc(r)}</option>`).join("");
  fillModels();
  resetMerge();
  $("#task-hint").textContent = `Runs the agent on a fresh VM. It pauses after ${state.config.pause_after || "10m"} without activity, wakes when you reply, and is deleted after ${state.config.delete_after || "72h"} of silence.`;
  $("#new-task").showModal();
  if (!coarse) $("#task-prompt").focus();
}
// Model picker: "Auto" asks the hub's router (a LiteLLM decision model) which
// model fits the prompt, once typing pauses. Picking a model by hand turns it off.
const shortModel = (m) => (m || "").replace(/^litellm\//, "");
function fillModels() {
  const c = state.config, sel = $("#task-model");
  const opts = [];
  if (c.routing) opts.push(`<option value="auto">Auto (router picks)</option>`);
  opts.push(`<option value="">Default${c.default_model ? ` (${esc(shortModel(c.default_model))})` : ""}</option>`);
  for (const m of c.models || []) if (m !== c.default_model) opts.push(`<option value="${esc(m)}">${esc(shortModel(m))}</option>`);
  opts.push(`<option value="custom">Other…</option>`);
  sel.innerHTML = opts.join("");
  sel.value = c.routing ? "auto" : "";
  onModelChange();
}
function onModelChange() {
  const v = $("#task-model").value;
  $("#task-custom-label").hidden = v !== "custom";
  if (v === "custom") $("#task-custom-label").closest("details").open = true;
  $("#task-route").textContent = "";
  scheduleRoute(0);
}
// Auto-merge: on by default. The router (same call as the model pick)
// suggests turning it off for tasks that ask for approval or are
// high-stakes; once you touch the box, your choice sticks.
// mergeFrom: "default" (the hub decides on submit), "router", or "you".
let mergeFrom = "default";
const MERGE_DEFAULT_HINT = "On: the worker merges its own PR once tests and the merge gate pass. Off: you approve the merge in the hub.";
function resetMerge() {
  mergeFrom = "default";
  $("#task-automerge").checked = true;
  $("#task-merge-hint").textContent = MERGE_DEFAULT_HINT;
  onRepoChange();
}
function onRepoChange() { $("#task-merge-box").hidden = !$("#task-repo").value; scheduleRoute(0); }
$("#task-repo").addEventListener("change", onRepoChange);
$("#task-automerge").addEventListener("change", () => {
  mergeFrom = "you";
  $("#task-merge-hint").textContent = $("#task-automerge").checked
    ? "On (your choice): the worker merges once checks pass."
    : "Off (your choice): you approve the merge in the hub.";
});
let routeTimer = 0, routeSeq = 0;
function scheduleRoute(delay = 800) {
  clearTimeout(routeTimer);
  const seq = ++routeSeq;
  if (!state.config.routing) return;
  const auto = () => $("#task-model").value === "auto";
  const wantMerge = () => mergeFrom !== "you" && $("#task-repo").value;
  if (!auto() && !wantMerge()) return;
  const prompt = $("#task-prompt").value.trim();
  if (prompt.length < 8) { if (auto()) $("#task-route").textContent = "Auto picks a model once you've described the task."; return; }
  if (auto()) $("#task-route").textContent = "Choosing a model…";
  routeTimer = setTimeout(async () => {
    try {
      const d = await api("/api/route", { method: "POST", body: JSON.stringify({ prompt }) });
      if (seq !== routeSeq) return;
      if (auto()) $("#task-route").textContent = d.tier
        ? `Auto → ${shortModel(d.model)} (${d.tier}, ${Math.round(d.confidence * 100)}% sure)`
        : `Auto → ${shortModel(d.model)} (default: ${d.reason || "no decision"})`;
      if (mergeFrom !== "you") {
        mergeFrom = "router";
        $("#task-automerge").checked = !!d.auto_merge;
        $("#task-merge-hint").textContent = `${d.auto_merge ? "On" : "Off"}: ${d.merge_reason}. Change it if you disagree.`;
      }
    } catch (e) {
      if (seq === routeSeq && auto()) $("#task-route").textContent = "Auto couldn't decide; the default model will be used.";
    }
  }, delay);
}
$("#task-model").addEventListener("change", onModelChange);
$("#task-prompt").addEventListener("input", () => scheduleRoute());
document.addEventListener("click", (ev) => { if (ev.target.closest(".new-task-btn")) openNewTask(); });
$("#task-cancel").addEventListener("click", () => $("#new-task").close());
$("#task-form").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const body = {
    repo: $("#task-repo").value, prompt: $("#task-prompt").value.trim(),
    title: $("#task-title").value.trim(), model: $("#task-model").value,
  };
  if (body.model === "custom") body.model = $("#task-custom").value.trim();
  if (body.repo && mergeFrom !== "default") body.auto_merge = $("#task-automerge").checked;
  if (!body.prompt) return;
  $("#task-submit").disabled = true;
  try {
    const { thread } = await api("/api/tasks", { method: "POST", body: JSON.stringify(body) });
    localStorage.setItem("hub.repo", body.repo);
    $("#task-form").reset();
    clearTimeout(routeTimer);
    resetMerge();
    onModelChange();
    $("#new-task").close();
    location.hash = `#/t/${thread.id}`;
  } catch (e) {
    alert("Couldn't start the task: " + e.message);
  } finally {
    $("#task-submit").disabled = false;
  }
});

$("#search").addEventListener("input", (ev) => { state.filter = ev.target.value; renderSidebar(); });
window.addEventListener("hashchange", route);
setInterval(() => { renderSidebar(); if (state.current) renderThread(); else { renderHome(); loadVMs(); } }, 30_000);

api("/api/config").then((c) => {
  state.config = c;
  for (const b of document.querySelectorAll("#sidebar .new-task-btn")) b.hidden = !c.launcher;
  const cl = $("#side-cost");
  if (c.litellm_url) { cl.href = c.litellm_url; cl.hidden = false; }
  $("#side-version").innerHTML = buildLink("build-link");
  if (c.launcher) loadVMs(true);
  renderComposerTools();
  if (!state.current) renderHome();
}).catch(console.error);
refreshPushButtons();
loadThreads().then(route).catch((e) => { $("#home").innerHTML = `<div class="empty-state">${esc(e.message)}</div>`; });
connect();
