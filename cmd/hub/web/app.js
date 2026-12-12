"use strict";

const $ = (s, el = document) => el.querySelector(s);
const state = { threads: [], current: null, thread: null, messages: [], replyTo: null, filter: "", deferHome: false, config: { launcher: false } };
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
const sendHuman = (threadId, body, replyTo) =>
  api(`/api/threads/${threadId}/messages`, { method: "POST", body: JSON.stringify({ author: "human", kind: "say", body, ...(replyTo ? { reply_to: replyTo } : {}) }) });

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
const prNumber = (url) => (url.match(/\/pull\/(\d+)/) || [])[1];
const STATUS = {
  running: "Running", waiting: "Needs you", idle: "Listening", done: "Done", failed: "Failed",
};
const pill = (s) => `<span class="pill st-${s}"><span class="dot st-${s}"></span>${STATUS[s] || s}</span>`;
const chips = (arts) => arts.length ? `<div class="chips">${arts.map((a) =>
  `<a class="chip ${a.kind}" href="${esc(a.url)}" target="_blank" rel="noopener" onclick="event.stopPropagation()">${a.kind === "pr" ? "⇄ PR" + (prNumber(a.url) ? " #" + prNumber(a.url) : "") : "↗"} ${esc(a.label || (a.kind === "pr" ? "" : a.url.replace(/^https?:\/\//, "")))}</a>`).join("")}</div>` : "";
const agentShort = (a) => esc(a.split("@")[0]);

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
      <div class="row2">${agentShort(t.agent)} · ${esc(plain(t.open_question || t.summary || t.last_message) || t.host)}</div>
    </a>`;
  const sec = (name, xs) => xs.length ? `<div class="group"><span>${name}</span><span>${xs.length}</span></div>${xs.map(item).join("")}` : "";
  $("#threads").innerHTML = sec("Needs you", g.needs) + sec("Listening", g.idle) + sec("Running", g.running) + sec("Finished", g.finished)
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
  const meta = (t) => `<div class="card-meta"><span>🤖 ${agentShort(t.agent)}</span>${t.repo ? `<span>📦 ${esc(t.repo.split("/").pop())}</span>` : ""}${t.host ? `<span>🖥 ${esc(t.host)}${t.worker_state === "paused" ? " · paused" : t.worker_state === "creating" ? " · starting" : ""}</span>` : ""}<span title="${fullTime(t.updated_at)}">⏱ ${ago(t.updated_at)}</span></div>`;

  const needCard = (t) => `
    <div class="card attn" data-thread="${t.id}">
      <div class="card-top"><span class="dot st-waiting"></span><a class="card-title" href="#/t/${t.id}">${esc(t.title || "Untitled")}</a>${t.open_questions > 1 ? `<span class="count">${t.open_questions}</span>` : ""}</div>
      ${meta(t)}
      <div class="question">${md(t.open_question)}</div>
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
  const runCard = (t) => `
    <div class="card clickable" data-href="#/t/${t.id}">
      <div class="card-top"><span class="dot st-running"></span><span class="card-title">${esc(t.title || "Untitled")}</span></div>
      ${meta(t)}
      <div class="card-body">${esc(plain(t.last_message) || "Starting…")}</div>
      ${chips(t.artifacts)}
      <div class="card-meta"><span>Started ${ago(t.created_at)}</span></div>
    </div>`;
  const finRow = (t) => `
    <a class="frow" href="#/t/${t.id}">
      <span class="dot st-${t.status}"></span><span class="ft">${esc(t.title || "Untitled")}</span>
      <span class="fs">${esc(plain(t.summary || t.last_message))}</span>
      ${t.artifacts.some((a) => a.kind === "pr") ? `<span class="chip pr">⇄ PR</span>` : ""}
      <span class="when">${ago(t.updated_at, false)}</span>
    </a>`;

  const stats = [
    g.needs.length && `<span class="pill st-waiting">${g.needs.length} need you</span>`,
    g.idle.length && `<span class="pill st-idle">${g.idle.length} listening</span>`,
    `<span class="pill st-running"><span class="dot st-running"></span>${g.running.length} running</span>`,
  ].filter(Boolean).join("");

  let html = `<div class="home-head"><h1>🛰️ Agents</h1><div class="stats">${stats}</div>${state.config.launcher ? `<button class="btn new-task-btn">+ New task</button>` : ""}<span id="conn-m" class="conn ${$("#conn").classList.contains("on") ? "on" : ""}" ${state.config.launcher ? "" : `style="margin-left:auto"`}></span></div>`;
  if (g.needs.length) html += `<div class="section"><h2>Needs you</h2><div class="cards">${g.needs.map(needCard).join("")}</div></div>`;
  if (g.idle.length) html += `<div class="section"><h2>Listening for your reply</h2><div class="cards">${g.idle.map(idleCard).join("")}</div></div>`;
  html += `<div class="section"><h2>Running now</h2>${g.running.length ? `<div class="cards">${g.running.map(runCard).join("")}</div>`
    : `<div class="empty-state">Nothing running. Agents appear here when they run <code>hub join</code> or <code>hub agent</code>.</div>`}</div>`;
  if (g.finished.length) html += `<div class="section"><h2>Finished</h2><div class="rows">${g.finished.slice(0, 25).map(finRow).join("")}</div></div>`;
  home.innerHTML = html;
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
  return `<div class="worker"><span>🖥 ${esc(t.worker_vm)}</span><span class="wstate ${st}">${WSTATE[st] || esc(st)}</span>${term}${btns.join("")}</div>`;
}

// ---------- thread ----------
function renderThread() {
  const t = state.thread;
  if (!t) return;
  $("#thread-head").innerHTML = `
    <div class="th-top"><a class="back" href="#/" aria-label="Back">‹</a><h1>${esc(t.title || "Untitled")}</h1>${pill(t.open_questions ? "waiting" : t.status)}</div>
    <div class="th-meta">
      <span>🤖 <b>${esc(t.agent)}</b></span>
      ${t.repo ? `<span>📦 ${esc(t.repo)}${t.branch ? ` @ ${esc(t.branch)}` : ""}</span>` : ""}
      ${t.host ? `<span>🖥 ${esc(t.host)}</span>` : ""}
      <span title="${fullTime(t.created_at)}">started ${ago(t.created_at)}</span>
      <span>#${t.id}</span>
    </div>
    ${chips(t.artifacts)}
    ${workerStrip(t)}`;

  // What's going on, in one line, above the conversation.
  const banner = $("#banner");
  const openQ = state.messages.find((m) => m.kind === "ask" && !m.answered);
  if (t.worker_state === "creating") {
    banner.className = "running";
    banner.innerHTML = `<span class="b-ico"><span class="dot st-running"></span></span><div class="b-txt">Starting a worker VM and setting it up. This takes about a minute.</div>`;
  } else if (openQ) {
    banner.className = "waiting";
    banner.innerHTML = `<span class="b-ico">⏳</span><div class="b-txt"><strong>Waiting for your answer</strong>${esc(plain(openQ.body).slice(0, 220))}</div>`;
  } else if (t.status === "idle") {
    banner.className = "idle";
    banner.innerHTML = `<span class="b-ico">💬</span><div class="b-txt"><strong>Listening</strong>Its turn ended. Send a message and it picks up where it left off.</div>`;
  } else if (t.status === "running") {
    banner.className = "running";
    banner.innerHTML = `<span class="b-ico"><span class="dot st-running"></span></span><div class="b-txt">Working · last update ${ago(t.updated_at)}. Messages you send reach it at its next step.</div>`;
  } else {
    banner.className = "";
  }
  banner.hidden = !banner.className;

  const byId = Object.fromEntries(state.messages.map((m) => [m.id, m]));
  const box = $("#messages");
  const nearBottom = box.scrollHeight - box.scrollTop - box.clientHeight < 120;
  box.innerHTML = state.messages.map((m) => {
    const when = `<span title="${fullTime(m.created_at)}">${ago(m.created_at)}</span>`;
    if (m.author === "system" || m.kind === "artifact") {
      return `<div class="event"><span class="body">${md(m.body)}</span> · ${when}</div>`;
    }
    if (m.kind === "status") {
      const [first, ...rest] = m.body.split("\n\n");
      const st = (first.match(/→ (\w+)/) || [])[1] || "";
      if (rest.length && (st === "done" || st === "failed" || st === "idle")) {
        return `<div class="event summary"><div class="lbl"><span class="dot st-${st}"></span>${STATUS[st] || st} · ${when}</div><div class="body">${md(rest.join("\n\n"))}</div></div>`;
      }
      return `<div class="event"><span class="dot st-${st}"></span> ${STATUS[st] || esc(first)} · ${when}</div>`;
    }
    const human = m.author === "human";
    const quoted = m.reply_to && byId[m.reply_to] ? `<div class="quote">↪ ${esc(plain(byId[m.reply_to].body).slice(0, 140))}</div>` : "";
    const label = m.kind === "ask" ? (m.answered ? "asked · answered" : "asked") : "";
    const btn = m.kind === "ask" && !m.answered ? `<button class="answer-btn" data-answer="${m.id}">Answer</button>` : "";
    return `<div class="msg ${human ? "human" : "agent"} ${m.kind} ${m.kind === "ask" && !m.answered ? "open" : ""}">
      <div class="avatar">${human ? "You" : "🤖"}</div>
      <div class="bubble"><div class="head"><b>${human ? "You" : agentShort(t.agent)}</b><span>${label}</span>${when}${btn}</div>
      <div class="body">${quoted}${md(m.body)}</div></div></div>`;
  }).join("");
  if (nearBottom || box.dataset.thread !== String(t.id)) box.scrollTop = box.scrollHeight;
  box.dataset.thread = String(t.id);

  if (state.replyTo && !state.messages.some((m) => m.id === state.replyTo && !m.answered)) state.replyTo = null;
  if (state.replyTo === null && openQ) state.replyTo = openQ.id; // null = default; 0 = plain message
  renderReplying();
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

// ---------- routing ----------
async function route() {
  const m = location.hash.match(/^#\/t\/(\d+)/);
  const id = m ? Number(m[1]) : null;
  if (id !== state.current) { state.replyTo = null; $("#input").value = ""; autoGrow($("#input")); }
  state.current = id;
  $("#home").hidden = !!id;
  $("#thread").hidden = !id;
  renderSidebar();
  if (!id) { state.thread = null; renderHome(); return; }
  try {
    await loadThread(id);
    if (!coarse) $("#input").focus({ preventScroll: true });
  } catch (e) {
    $("#thread-head").innerHTML = `<div class="th-top"><a class="back" href="#/">‹</a><h1>${esc(e.message)}</h1></div>`;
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
    await Promise.all([loadThreads(), reloadThread ? loadThread(state.current) : null]).catch(console.error);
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

$("#composer").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const input = $("#input"), body = input.value.trim();
  if (!body || !state.current) return;
  $("#send").disabled = true;
  try {
    await sendHuman(state.current, body, state.replyTo);
    input.value = ""; autoGrow(input);
    state.replyTo = null;
    await loadThread(state.current);
  } catch (e) {
    alert("Couldn't send: " + e.message);
  } finally {
    $("#send").disabled = false;
  }
});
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
$("#home").addEventListener("click", (ev) => {
  const card = ev.target.closest(".card.clickable");
  if (card && !ev.target.closest("a, button, textarea")) location.hash = card.dataset.href;
});

// Worker controls in the thread header.
$("#thread-head").addEventListener("click", async (ev) => {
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
  $("#task-model").placeholder = state.config.default_model ? `Default: ${state.config.default_model}` : "Default";
  $("#task-hint").textContent = `Runs OpenCode on a fresh VM. It pauses after ${state.config.pause_after || "10m"} without activity, wakes when you reply, and is deleted after ${state.config.delete_after || "72h"} of silence.`;
  $("#new-task").showModal();
  if (!coarse) $("#task-prompt").focus();
}
document.addEventListener("click", (ev) => { if (ev.target.closest(".new-task-btn")) openNewTask(); });
$("#task-cancel").addEventListener("click", () => $("#new-task").close());
$("#task-form").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const body = {
    repo: $("#task-repo").value, prompt: $("#task-prompt").value.trim(),
    title: $("#task-title").value.trim(), model: $("#task-model").value.trim(),
  };
  if (!body.prompt) return;
  $("#task-submit").disabled = true;
  try {
    const { thread } = await api("/api/tasks", { method: "POST", body: JSON.stringify(body) });
    localStorage.setItem("hub.repo", body.repo);
    $("#task-form").reset();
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
setInterval(() => { renderSidebar(); if (state.current) renderThread(); else renderHome(); }, 30_000);

api("/api/config").then((c) => {
  state.config = c;
  for (const b of document.querySelectorAll("#sidebar .new-task-btn")) b.hidden = !c.launcher;
  if (!state.current) renderHome();
}).catch(console.error);
loadThreads().then(route).catch((e) => { $("#home").innerHTML = `<div class="empty-state">${esc(e.message)}</div>`; });
connect();
