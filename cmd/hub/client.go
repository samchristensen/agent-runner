package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type exitCode int

func (e exitCode) Error() string { return "exit " + strconv.Itoa(int(e)) }

func asExit(err error, ec *exitCode) bool { return errors.As(err, ec) }

// exitNoReply is what `hub wait` returns when nothing arrived in time.
const exitNoReply exitCode = 3

// hubURL is $HUB_URL, else the address in ~/.config/hub/url (written by the
// worker bootstrap, so agents find the hub from any kind of shell), else
// localhost.
func hubURL() string {
	u := os.Getenv("HUB_URL")
	if u == "" {
		if dir, err := os.UserConfigDir(); err == nil {
			if b, err := os.ReadFile(filepath.Join(dir, "hub", "url")); err == nil {
				u = strings.TrimSpace(string(b))
			}
		}
	}
	if u == "" {
		u = "http://127.0.0.1:8000"
	}
	return strings.TrimRight(u, "/")
}

type client struct {
	base  string
	token string
	json  bool
}

func newClient(asJSON bool) *client {
	return &client{
		base:  hubURL(),
		token: os.Getenv("HUB_TOKEN"),
		json:  asJSON,
	}
}

func (c *client) do(method, path string, in any, timeout time.Duration) (map[string]any, error) {
	return c.doCtx(context.Background(), method, path, in, timeout)
}

func (c *client) doCtx(ctx context.Context, method, path string, in any, timeout time.Duration) (map[string]any, error) {
	var body io.Reader
	ctype := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body, ctype = bytes.NewReader(b), "application/json"
	}
	resp, err := c.send(ctx, method, path, body, ctype, timeout)
	if err != nil {
		return nil, err
	}
	return c.decode(resp)
}

// send makes a raw request to the hub.
func (c *client) send(ctx context.Context, method, path string, body io.Reader, ctype string, timeout time.Duration) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if c.token != "" {
		req.Header.Set("X-Exedev-Authorization", "Bearer "+c.token)
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach hub at %s: %w", c.base, err)
	}
	return resp, nil
}

func (c *client) decode(resp *http.Response) (map[string]any, error) {
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("hub returned %s: %s", resp.Status, strings.TrimSpace(string(raw[:min(len(raw), 300)])))
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s", str(out["error"]))
	}
	if c.json {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		enc.Encode(out)
	}
	return out, nil
}

func runClient(cmd string, args []string) error {
	valued := map[string]string{"thread": "t", "timeout": "", "status": "", "limit": "", "agent": "", "kind": "", "repo": "", "branch": "", "title": "",
		"wait": "", "harness": "", "model": "", "session": "", "choice": "", "recommend": "", "file": "f", "attachment": "", "output": "o",
		"width": "", "height": "", "delay": ""}
	lenient := map[string]bool{"run": true, "say": true, "ask": true, "confirm": true, "decide": true, "blocked": true, "done": true, "fail": true,
		"status": true, "tell": true, "reply": true, "join": true, "link": true, "pr": true, "now": true, "plan": true, "progress": true,
		"summary": true, "attach": true, "screenshot": true, "stop": true, "log": true}[cmd]
	o, err := parseArgs(args, valued, []string{"json", "new", "resume", "notify", "quiet", "ask", "interrupt", "staged"}, lenient)
	if err != nil {
		return err
	}
	c := newClient(o.bools["json"])

	switch cmd {
	case "skill":
		return skill(o.args)
	case "agent":
		return c.agent(o)
	case "run":
		prompt, err := text(o.args, true)
		if err != nil {
			return errors.New("usage: hub run [--harness opencode|pi] [--repo owner/name] [--model M] [--title T] TASK...|-")
		}
		out, err := c.do("POST", "/api/tasks", map[string]string{"repo": o.get("repo", ""), "prompt": prompt, "title": o.get("title", ""),
			"model": o.get("model", ""), "harness": o.get("harness", "")}, 60*time.Second)
		if err != nil {
			return err
		}
		if !c.json {
			t := out["thread"].(map[string]any)
			fmt.Printf("started thread %d on worker %s. Follow it with: hub show %d (or in the hub UI)\n", int(num(t["id"])), str(t["worker_vm"]), int(num(t["id"])))
		}
		return nil
	case "join":
		return c.join(o)
	case "say", "ask", "decide", "blocked":
		return c.post(o, cmd)
	case "confirm":
		o.vals["confirm"] = "1"
		return c.post(o, "ask")
	case "now", "plan", "progress", "summary":
		return c.state(o, cmd)
	case "attach":
		return c.attach(o)
	case "diff":
		return c.diff(o)
	case "log":
		return c.logCmd(o)
	case "screenshot":
		return c.screenshot(o)
	case "get":
		return c.get(o)
	case "stop":
		return c.stop(o)
	case "wait":
		return c.wait(o)
	case "inbox":
		id, err := c.threadID(o)
		if err != nil {
			return err
		}
		out, err := c.do("GET", fmt.Sprintf("/api/threads/%d/inbox", id), nil, 30*time.Second)
		if err != nil {
			return err
		}
		if !c.json && !printInbox(out["inbox"]) {
			fmt.Println("no new messages")
		}
		return nil
	case "status", "done", "fail":
		status := map[string]string{"done": "done", "fail": "failed"}[cmd]
		rest := o.args
		if cmd == "status" {
			if len(rest) == 0 {
				return errors.New("usage: hub status running|waiting|done|failed [SUMMARY...]")
			}
			status, rest = rest[0], rest[1:]
		}
		summary, err := text(rest, false)
		if err != nil {
			return err
		}
		id, err := c.threadID(o)
		if err != nil {
			return err
		}
		out, err := c.do("POST", fmt.Sprintf("/api/threads/%d/status?inbox=1", id), map[string]string{"status": status, "summary": summary}, 30*time.Second)
		if err != nil {
			return err
		}
		if !c.json {
			fmt.Printf("thread %d is now %s\n", id, status)
			printInbox(out["inbox"])
		}
		return nil
	case "link", "pr":
		if len(o.args) == 0 {
			return fmt.Errorf("usage: hub %s URL [LABEL...]", cmd)
		}
		id, err := c.threadID(o)
		if err != nil {
			return err
		}
		out, err := c.do("POST", fmt.Sprintf("/api/threads/%d/artifacts?inbox=1", id),
			map[string]string{"kind": cmd, "url": o.args[0], "label": strings.Join(o.args[1:], " ")}, 30*time.Second)
		if err != nil {
			return err
		}
		if !c.json {
			fmt.Printf("attached %s to thread %d\n", cmd, id)
			printInbox(out["inbox"])
		}
		return nil
	case "threads":
		q := url.Values{}
		if s := o.get("status", ""); s != "" {
			q.Set("status", s)
		}
		q.Set("limit", o.get("limit", "30"))
		out, err := c.do("GET", "/api/threads?"+q.Encode(), nil, 30*time.Second)
		if err != nil || c.json {
			return err
		}
		ts, _ := out["threads"].([]any)
		if len(ts) == 0 {
			fmt.Println("no threads")
		}
		for _, x := range ts {
			t := x.(map[string]any)
			flag := ""
			if num(t["open_questions"]) > 0 {
				flag = fmt.Sprintf("  [%d open question(s)]", int(num(t["open_questions"])))
			}
			fmt.Printf("#%-4d %-8s %-20s %s%s  (%s)\n", int(num(t["id"])), str(t["status"]), str(t["agent"]), str(t["title"]), flag, ago(num(t["updated_at"])))
		}
		return nil
	case "show":
		id, err := int64(0), error(nil)
		if len(o.args) > 0 {
			id, err = strconv.ParseInt(o.args[0], 10, 64)
		} else {
			id, err = c.threadID(o)
		}
		if err != nil {
			return err
		}
		out, err := c.do("GET", fmt.Sprintf("/api/threads/%d", id), nil, 30*time.Second)
		if err != nil || c.json {
			return err
		}
		t := out["thread"].(map[string]any)
		fmt.Printf("#%d %s — %s [%s]\n", id, str(t["agent"]), str(t["title"]), str(t["status"]))
		for _, k := range []string{"repo", "branch", "host", "summary"} {
			if v := str(t[k]); v != "" {
				fmt.Printf("  %s: %s\n", k, v)
			}
		}
		for _, a := range list(t["artifacts"]) {
			fmt.Printf("  %s: %s %s\n", str(a["kind"]), str(a["url"]), str(a["label"]))
		}
		fmt.Println()
		for _, m := range list(out["messages"]) {
			printMessage(m, false)
		}
		return nil
	case "reply":
		if len(o.args) < 2 {
			return errors.New("usage: hub reply MESSAGE_ID TEXT...")
		}
		qid, err := strconv.ParseInt(o.args[0], 10, 64)
		if err != nil {
			return fmt.Errorf("bad message id %q", o.args[0])
		}
		body, err := text(o.args[1:], true)
		if err != nil {
			return err
		}
		q, err := c.do("GET", fmt.Sprintf("/api/messages/%d/reply", qid), nil, 30*time.Second)
		if err != nil {
			return err
		}
		tid := int64(num(q["question"].(map[string]any)["thread_id"]))
		if _, err := c.do("POST", fmt.Sprintf("/api/threads/%d/messages", tid), map[string]any{"author": "human", "body": body, "reply_to": qid}, 30*time.Second); err != nil {
			return err
		}
		if !c.json {
			fmt.Printf("replied to #%d in thread %d\n", qid, tid)
		}
		return nil
	case "tell":
		if len(o.args) < 2 {
			return errors.New("usage: hub tell THREAD_ID TEXT...")
		}
		tid, err := strconv.ParseInt(o.args[0], 10, 64)
		if err != nil {
			return fmt.Errorf("bad thread id %q", o.args[0])
		}
		body, err := text(o.args[1:], true)
		if err != nil {
			return err
		}
		kind := "say"
		if o.bools["interrupt"] {
			kind = "interrupt"
		}
		if _, err := c.do("POST", fmt.Sprintf("/api/threads/%d/messages", tid), map[string]any{"author": "human", "kind": kind, "body": body}, 30*time.Second); err != nil {
			return err
		}
		if !c.json {
			fmt.Printf("sent to thread %d%s\n", tid, map[bool]string{true: " (interrupting the agent)"}[kind == "interrupt"])
		}
		return nil
	}
	return fmt.Errorf("unknown command %q (see hub help)", cmd)
}

func (c *client) join(o parsedArgs) error {
	// Reuse the thread this task already has (set up by `hub agent`, or an
	// earlier join here) instead of starting a second one.
	if !o.bools["new"] {
		var id int64
		if v := os.Getenv("HUB_THREAD"); v != "" {
			id, _ = strconv.ParseInt(v, 10, 64)
		} else if b, err := os.ReadFile(stateFile()); err == nil {
			id, _ = strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		}
		if id != 0 && c.activeThread(id) {
			saveThread(id)
			if !c.json {
				fmt.Printf("already in thread %d; using it (pass --new to start another).\n", id)
			}
			return nil
		}
	}
	cwd, _ := os.Getwd()
	host, _ := os.Hostname()
	agent := o.get("agent", os.Getenv("HUB_AGENT"))
	if agent == "" {
		return errors.New("usage: hub join --agent NAME [--kind KIND] [TITLE...]   (or set HUB_AGENT)")
	}
	title := o.get("title", strings.Join(o.args, " "))
	in := map[string]string{
		"agent":  agent,
		"kind":   o.get("kind", os.Getenv("HUB_AGENT_KIND")),
		"host":   host,
		"title":  title,
		"repo":   o.get("repo", gitRepo()),
		"branch": o.get("branch", git("rev-parse", "--abbrev-ref", "HEAD")),
		"cwd":    cwd,
	}
	out, err := c.do("POST", "/api/threads", in, 30*time.Second)
	if err != nil {
		return err
	}
	id := int64(num(out["thread"].(map[string]any)["id"]))
	if err := saveThread(id); err != nil {
		return fmt.Errorf("joined thread %d but could not save it: %w (use -t %d)", id, err, id)
	}
	if !c.json {
		fmt.Printf("joined thread %d. Other hub commands run from %s will use it.\n", id, stateKey())
	}
	return nil
}

func (c *client) wait(o parsedArgs) error {
	timeout, err := time.ParseDuration(o.get("timeout", "90s"))
	if err != nil {
		return fmt.Errorf("bad --timeout: %w", err)
	}
	secs := int(timeout.Seconds())
	httpTimeout := timeout + 30*time.Second
	if len(o.args) > 0 {
		qid, err := strconv.ParseInt(strings.TrimPrefix(o.args[0], "#"), 10, 64)
		if err != nil {
			return fmt.Errorf("bad question id %q", o.args[0])
		}
		out, err := c.do("GET", fmt.Sprintf("/api/messages/%d/reply?wait=%d", qid, secs), nil, httpTimeout)
		if err != nil {
			return err
		}
		if out["reply"] == nil {
			if !c.json {
				fmt.Printf("no answer to #%d yet. Run `hub wait %d` again, or keep working and check later.\n", qid, qid)
			}
			return exitNoReply
		}
		if !c.json && !printInbox(out["inbox"]) {
			// The reply was already delivered by an earlier command.
			printMessage(out["reply"].(map[string]any), true)
		}
		return nil
	}
	id, err := c.threadID(o)
	if err != nil {
		return err
	}
	out, err := c.do("GET", fmt.Sprintf("/api/threads/%d/inbox?wait=%d", id, secs), nil, httpTimeout)
	if err != nil {
		return err
	}
	if !printInboxMaybe(c, out["inbox"]) {
		if !c.json {
			fmt.Println("no new messages yet. Run `hub wait` again, or keep working and check later.")
		}
		return exitNoReply
	}
	return nil
}

func printInboxMaybe(c *client, v any) bool {
	if c.json {
		return len(list(v)) > 0
	}
	return printInbox(v)
}

// printInbox prints new human messages and reports whether there were any.
func printInbox(v any) bool {
	ms := list(v)
	for _, m := range ms {
		printMessage(m, true)
	}
	return len(ms) > 0
}

// text joins positional args into a message, reading stdin for "-".
func text(args []string, required bool) (string, error) {
	var s string
	if len(args) == 1 && args[0] == "-" {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, maxBody))
		if err != nil {
			return "", err
		}
		s = string(b)
	} else {
		s = strings.Join(args, " ")
	}
	s = strings.TrimSpace(s)
	if required && s == "" {
		return "", errors.New("message text is required")
	}
	return s, nil
}

// --- thread selection ---

// threadID picks the thread a command acts on: -t, $HUB_THREAD, the thread
// saved for this directory, or (on an exe.dev VM) the VM's only active thread.
func (c *client) threadID(o parsedArgs) (int64, error) {
	v := o.get("thread", os.Getenv("HUB_THREAD"))
	if v == "" {
		if b, err := os.ReadFile(stateFile()); err == nil {
			v = strings.TrimSpace(string(b))
		}
	}
	if v == "" {
		if id := c.myActiveThread(); id != 0 {
			return id, nil
		}
		return 0, fmt.Errorf("no thread for %s. Run `hub join --agent NAME TITLE...` first, or pass -t ID", stateKey())
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(v, "#"), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("bad thread id %q", v)
	}
	return id, nil
}

var activeStatuses = map[string]bool{"running": true, "waiting": true, "idle": true}

// myActiveThread asks the hub for this VM's threads and returns the one
// active thread, if there is exactly one.
func (c *client) myActiveThread() int64 {
	q := *c
	q.json = false
	out, err := q.do("GET", "/api/me", nil, 15*time.Second)
	if err != nil {
		return 0
	}
	var found int64
	for _, t := range list(out["threads"]) {
		if activeStatuses[str(t["status"])] {
			if found != 0 {
				return 0 // ambiguous
			}
			found = int64(num(t["id"]))
		}
	}
	return found
}

// activeThread returns id if that thread exists, is active, and the caller
// may use it.
func (c *client) activeThread(id int64) bool {
	q := *c
	q.json = false
	out, err := q.do("GET", fmt.Sprintf("/api/threads/%d", id), nil, 15*time.Second)
	if err != nil {
		return false
	}
	t, _ := out["thread"].(map[string]any)
	return activeStatuses[str(t["status"])]
}

func stateKey() string {
	if top := git("rev-parse", "--show-toplevel"); top != "" {
		return top
	}
	cwd, _ := os.Getwd()
	return cwd
}

func stateFile() string {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".local", "state")
	}
	sum := sha256.Sum256([]byte(hubURL() + "\x00" + stateKey()))
	return filepath.Join(dir, "hub", "threads", hex.EncodeToString(sum[:8]))
}

func saveThread(id int64) error {
	f := stateFile()
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		return err
	}
	return os.WriteFile(f, []byte(strconv.FormatInt(id, 10)+"\n"), 0o644)
}

func git(args ...string) string {
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

var repoRe = regexp.MustCompile(`[:/]([^/:]+/[^/]+?)(?:\.git)?/?$`)

// gitRepo returns "owner/name" for the origin remote, if any.
func gitRepo() string {
	if m := repoRe.FindStringSubmatch(git("remote", "get-url", "origin")); m != nil {
		return m[1]
	}
	return ""
}

// --- loose JSON helpers ---

func str(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

func num(v any) float64 { f, _ := v.(float64); return f }

func list(v any) []map[string]any {
	xs, _ := v.([]any)
	out := make([]map[string]any, 0, len(xs))
	for _, x := range xs {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func ago(ms float64) string {
	if ms == 0 {
		return ""
	}
	d := time.Since(time.UnixMilli(int64(ms)))
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

// skill prints the agent skill, or installs it where agents look for skills.
func skill(args []string) error {
	b, err := assetsFS.ReadFile("assets/SKILL.md")
	if err != nil {
		return err
	}
	if len(args) == 0 || args[0] != "install" {
		os.Stdout.Write(b)
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dirs := []string{
		".config/opencode/skills", // OpenCode
		".claude/skills",          // Claude Code (OpenCode reads it too)
		".agents/skills",          // shared location (Codex and others)
	}
	if _, err := os.Stat(filepath.Join(home, ".pi")); err == nil {
		dirs = append(dirs, ".pi/agent/skills") // Pi
	}
	for _, d := range dirs {
		dst := filepath.Join(home, d, "hub", "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, b, 0o644); err != nil {
			return err
		}
		fmt.Println("installed", dst)
	}
	return nil
}
