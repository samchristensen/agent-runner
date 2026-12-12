"use strict";

const $ = (s) => document.querySelector(s);
const state = { threads: [], current: null, thread: null, messages: [], replyTo: null, filter: "" };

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

// ---------- rendering helpers ----------
const esc = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);

// A deliberately small Markdown subset: fenced code, inline code, bold,
// links, bare URLs, paragraphs. Everything is escaped first, so agent text
// can never inject HTML.
function md(src) {
  const blocks = String(src ?? "").split(/```/);
  return blocks.map((b, i) => {
    if (i % 2 === 1) {
      const code = b.replace(/^[\w+-]*\n/, "");
      return `<pre><code>${esc(code.replace(/\n$/, ""))}</code></pre>`;
    }
    return b.split(/\n{2,}/).filter((p) => p.trim()).map((p) => `<p>${inline(p.trim())}</p>`).join("");
  }).join("");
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

function ago(ms) {
  const d = (Date.now() - ms) / 1000;
  if (d < 60) return "now";
  if (d < 3600) return `${Math.floor(d / 60)}m`;
  if (d < 86400) return `${Math.floor(d / 3600)}h`;
  return `${Math.floor(d / 86400)}d`;
}
const fullTime = (ms) => new Date(ms).toLocaleString();
const prNumber = (url) => (url.match(/\/pull\/(\d+)/) || [])[1];

// ---------- sidebar ----------
function renderThreads() {
  const f = state.filter.toLowerCase();
  const ts = state.threads.filter((t) => !f || [t.agent, t.title, t.repo, t.last_message].join(" ").toLowerCase().includes(f));
  const groups = [
    ["Needs you", ts.filter((t) => t.open_questions > 0)],
    ["Active", ts.filter((t) => t.open_questions === 0 && (t.status === "running" || t.status === "waiting"))],
    ["Finished", ts.filter((t) => t.open_questions === 0 && (t.status === "done" || t.status === "failed"))],
  ];
  const html = groups.filter(([, xs]) => xs.length).map(([name, xs]) =>
    `<div class="group">${name} · ${xs.length}</div>` + xs.map((t) => `
      <a class="titem ${t.id === state.current ? "active" : ""}" href="#/t/${t.id}">
        <div class="top">
          <span class="dot s-${t.status}" title="${t.status}"></span>
          <span class="agent">${esc(t.agent)}</span>
          ${t.open_questions ? `<span class="badge">${t.open_questions}</span>` : ""}
          <span class="when" title="${fullTime(t.updated_at)}">${ago(t.updated_at)}</span>
        </div>
        <div class="title">${esc(t.title || t.repo || "untitled")}</div>
        <div class="last">${esc(t.summary || t.last_message)}</div>
      </a>`).join("")).join("");
  $("#threads").innerHTML = html || `<div class="group">No threads yet</div>`;
  const waiting = state.threads.reduce((n, t) => n + t.open_questions, 0);
  document.title = waiting ? `(${waiting}) hub` : "hub";
}

async function loadThreads() {
  const { threads } = await api("/api/threads?limit=300");
  state.threads = threads;
  renderThreads();
}

// ---------- thread view ----------
function renderThread() {
  const t = state.thread;
  if (!t) return;
  const chips = t.artifacts.map((a) =>
    `<a class="chip ${a.kind}" href="${esc(a.url)}" target="_blank" rel="noopener">${a.kind === "pr" ? "PR " + (prNumber(a.url) ? "#" + prNumber(a.url) : "") : "🔗"} ${esc(a.label || (a.kind === "pr" ? "" : a.url))}</a>`).join("");
  $("#thread-head").innerHTML = `
    <h1><a class="back" href="#/">‹</a>${esc(t.title || "untitled")}
      <span class="pill s-${t.status}">${t.status}</span></h1>
    <div class="meta">
      <span>🤖 ${esc(t.agent)}${t.agent_kind ? " · " + esc(t.agent_kind) : ""}</span>
      ${t.repo ? `<span>📦 ${esc(t.repo)}${t.branch ? " @ " + esc(t.branch) : ""}</span>` : ""}
      ${t.host ? `<span>🖥️ ${esc(t.host)}</span>` : ""}
      <span title="${fullTime(t.created_at)}">started ${ago(t.created_at)} ago</span>
      <span>#${t.id}</span>
    </div>
    ${t.summary ? `<div class="summary">${md(t.summary)}</div>` : ""}
    ${chips ? `<div class="chips">${chips}</div>` : ""}`;

  const byId = Object.fromEntries(state.messages.map((m) => [m.id, m]));
  const box = $("#messages");
  const atBottom = box.scrollHeight - box.scrollTop - box.clientHeight < 80;
  box.innerHTML = state.messages.map((m) => {
    const cls = [m.kind, m.author, m.kind === "ask" && !m.answered ? "open" : ""].join(" ");
    const quoted = m.reply_to && byId[m.reply_to] ? `<div class="quote">↪ ${esc(byId[m.reply_to].body.slice(0, 140))}</div>` : "";
    if (m.author === "system" || m.kind === "status" || m.kind === "artifact") {
      return `<div class="msg ${cls}"><div class="body">${md(m.body)} · <span title="${fullTime(m.created_at)}">${ago(m.created_at)}</span></div></div>`;
    }
    const who = m.author === "human" ? "you" : esc(t.agent);
    const label = m.kind === "ask" ? (m.answered ? "asked · answered" : "asked") : "";
    const btn = m.kind === "ask" && !m.answered ? `<button data-answer="${m.id}">Answer</button>` : "";
    return `<div class="msg ${cls}" id="m${m.id}">
      <div class="head"><b>${who}</b><span>${label}</span><span title="${fullTime(m.created_at)}">${ago(m.created_at)}</span>${btn}</div>
      ${quoted}<div class="body">${md(m.body)}</div></div>`;
  }).join("");
  if (atBottom || box.dataset.thread !== String(t.id)) box.scrollTop = box.scrollHeight;
  box.dataset.thread = String(t.id);

  // Default the composer to answering the oldest open question.
  if (state.replyTo && !state.messages.some((m) => m.id === state.replyTo && !m.answered)) state.replyTo = null;
  if (state.replyTo === null) { // null = pick a default; 0 = user chose a plain message
    const open = state.messages.find((m) => m.kind === "ask" && !m.answered);
    if (open) state.replyTo = open.id;
  }
  renderReplying();
}

function renderReplying() {
  const el = $("#replying");
  const q = state.messages.find((m) => m.id === state.replyTo);
  if (!q) { el.hidden = true; return; }
  el.hidden = false;
  el.innerHTML = `↪ Answering <span>“${esc(q.body.slice(0, 160))}”</span> <a id="clear-reply">✕ send as a new message</a>`;
  $("#clear-reply").onclick = () => { state.replyTo = 0; renderReplying(); };
}

async function loadThread(id) {
  const { thread, messages } = await api(`/api/threads/${id}`);
  if (state.current !== id) return; // navigated away meanwhile
  state.thread = thread;
  state.messages = messages;
  renderThread();
}

// ---------- routing ----------
async function route() {
  const m = location.hash.match(/^#\/t\/(\d+)/);
  const id = m ? Number(m[1]) : null;
  if (id !== state.current) state.replyTo = null;
  state.current = id;
  $("#app").classList.toggle("in-thread", !!id);
  $("#empty").hidden = !!id;
  $("#thread").hidden = !id;
  renderThreads();
  if (id) {
    try { await loadThread(id); $("#input").focus({ preventScroll: true }); }
    catch (e) { $("#thread-head").innerHTML = `<h1><a class="back" href="#/">‹</a>${esc(e.message)}</h1>`; $("#messages").innerHTML = ""; }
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

function connect() {
  const es = new EventSource("/api/events");
  es.onopen = () => { $("#conn").classList.add("on"); scheduleRefresh(true); };
  es.onerror = () => $("#conn").classList.remove("on");
  es.onmessage = (ev) => {
    const e = JSON.parse(ev.data);
    scheduleRefresh(e.thread_id === state.current);
  };
}

// ---------- events ----------
$("#composer").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const body = $("#input").value.trim();
  if (!body || !state.current) return;
  const payload = { author: "human", kind: "say", body };
  if (state.replyTo) payload.reply_to = state.replyTo;
  $("#input").disabled = true;
  try {
    await api(`/api/threads/${state.current}/messages`, { method: "POST", body: JSON.stringify(payload) });
    $("#input").value = "";
    state.replyTo = null;
    await loadThread(state.current);
  } catch (e) {
    alert("Could not send: " + e.message);
  } finally {
    $("#input").disabled = false;
    $("#input").focus();
  }
});
$("#input").addEventListener("keydown", (ev) => {
  if (ev.key === "Enter" && (ev.metaKey || ev.ctrlKey)) $("#composer").requestSubmit();
});
$("#messages").addEventListener("click", (ev) => {
  const id = ev.target.dataset?.answer;
  if (!id) return;
  state.replyTo = Number(id);
  renderReplying();
  $("#input").focus();
});
$("#search").addEventListener("input", (ev) => { state.filter = ev.target.value; renderThreads(); });
window.addEventListener("hashchange", route);
setInterval(renderThreads, 30_000); // keep "5m ago" fresh

loadThreads().then(route).catch((e) => { $("#threads").innerHTML = `<div class="group">${esc(e.message)}</div>`; });
connect();
