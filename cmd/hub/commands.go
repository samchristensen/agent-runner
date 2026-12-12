package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// post sends a message: say, ask, decide, or blocked. Flags:
//
//	--file PATH (repeatable)     upload files and show them with the message
//	--attachment ID (repeatable) show files uploaded earlier
//	--choice TEXT (repeatable)   ask only: answer buttons; --recommend N marks one
//	--wait DURATION              ask only: wait for the answer right away
//	--notify / --quiet           force or suppress the push notification
func (c *client) post(o parsedArgs, kind string) error {
	body, err := text(o.args, len(o.all("file")) == 0 && len(o.all("attachment")) == 0)
	if err != nil {
		return err
	}
	id, err := c.threadID(o)
	if err != nil {
		return err
	}
	atts, err := c.uploadAll(id, o.all("file"), o.all("attachment"))
	if err != nil {
		return err
	}
	in := map[string]any{"kind": kind, "body": body}
	if len(atts) > 0 {
		in["attachments"] = atts
	}
	if o.bools["notify"] {
		in["notify"] = true
	} else if o.bools["quiet"] {
		in["notify"] = false
	}
	if kind == "ask" {
		data := map[string]any{}
		choices := o.all("choice")
		if o.get("confirm", "") != "" {
			data["confirm"] = true
			if len(choices) == 0 {
				choices = []string{"Yes", "No"}
			}
		}
		if len(choices) > 0 {
			data["choices"] = choices
		}
		if r := o.get("recommend", ""); r != "" {
			n, err := strconv.Atoi(r)
			if err != nil {
				return fmt.Errorf("--recommend takes a choice number, got %q", r)
			}
			data["recommend"] = n
		}
		if len(data) > 0 {
			in["data"] = data
		}
	} else if len(o.all("choice")) > 0 {
		return errors.New("--choice only works with hub ask")
	}
	out, err := c.do("POST", fmt.Sprintf("/api/threads/%d/messages?inbox=1", id), in, 30*time.Second)
	if err != nil {
		return err
	}
	mid := int64(num(out["message"].(map[string]any)["id"]))
	if !c.json {
		if kind == "ask" {
			fmt.Printf("asked question #%d. Get the answer with: hub wait %d\n", mid, mid)
		} else {
			fmt.Printf("posted #%d\n", mid)
		}
		printInbox(out["inbox"])
	}
	if kind == "ask" && o.get("wait", "") != "" {
		o.args = []string{strconv.FormatInt(mid, 10)}
		o.vals["timeout"] = o.get("wait", "")
		return c.wait(o)
	}
	return nil
}

// state updates the thread's live state:
//
//	hub now TEXT...                     what you're doing right now (empty clears)
//	hub plan ITEM... | TEXT | -         replace the plan: one item per argument or per line, "[x]" marks done
//	hub plan check|uncheck N...         tick or untick items (1-based)
//	hub plan add TEXT...                append an item
//	hub plan clear
//	hub progress DONE/TOTAL [LABEL...]  or: hub progress clear
//	hub summary TEXT...                 the one-line summary under the title
func (c *client) state(o parsedArgs, cmd string) error {
	in := map[string]any{}
	switch cmd {
	case "now":
		t, _ := text(o.args, false)
		in["now"] = t
	case "summary":
		t, err := text(o.args, true)
		if err != nil {
			return errors.New("usage: hub summary TEXT...")
		}
		in["summary"] = t
	case "progress":
		if len(o.args) == 0 {
			return errors.New("usage: hub progress DONE/TOTAL [LABEL...]  (or: hub progress clear)")
		}
		if o.args[0] == "clear" {
			in["progress"] = map[string]any{"done": 0, "total": 0}
			break
		}
		var done, total int
		if _, err := fmt.Sscanf(o.args[0], "%d/%d", &done, &total); err != nil || total <= 0 {
			return fmt.Errorf("progress must look like 3/7, got %q", o.args[0])
		}
		in["progress"] = map[string]any{"done": done, "total": total, "label": strings.Join(o.args[1:], " ")}
	case "plan":
		if len(o.args) == 0 {
			return errors.New("usage: hub plan TEXT|-   |   hub plan check|uncheck N...   |   hub plan add TEXT   |   hub plan clear")
		}
		switch o.args[0] {
		case "check", "uncheck":
			var ns []int
			for _, a := range o.args[1:] {
				for _, f := range strings.FieldsFunc(a, func(r rune) bool { return r == ',' || r == ' ' }) {
					n, err := strconv.Atoi(strings.TrimPrefix(f, "#"))
					if err != nil {
						return fmt.Errorf("bad item number %q", f)
					}
					ns = append(ns, n)
				}
			}
			if len(ns) == 0 {
				return fmt.Errorf("usage: hub plan %s N...", o.args[0])
			}
			in[o.args[0]] = ns
		case "add":
			t, err := text(o.args[1:], true)
			if err != nil {
				return errors.New("usage: hub plan add TEXT...")
			}
			in["add"] = []string{t}
		case "clear":
			in["plan"] = []PlanItem{}
		default:
			// One argument (or - for stdin) holds one item per line;
			// several arguments are one item each.
			t := strings.Join(o.args, "\n")
			if len(o.args) == 1 {
				var err error
				if t, err = text(o.args, true); err != nil {
					return err
				}
			}
			in["plan"] = parsePlan(t)
		}
	}
	id, err := c.threadID(o)
	if err != nil {
		return err
	}
	out, err := c.do("POST", fmt.Sprintf("/api/threads/%d/state?inbox=1", id), in, 30*time.Second)
	if err != nil {
		return err
	}
	if !c.json {
		t, _ := out["thread"].(map[string]any)
		switch cmd {
		case "plan":
			for i, p := range list(t["plan"]) {
				mark := " "
				if b, _ := p["done"].(bool); b {
					mark = "x"
				}
				fmt.Printf("%d. [%s] %s\n", i+1, mark, str(p["text"]))
			}
		default:
			fmt.Println("updated")
		}
		printInbox(out["inbox"])
	}
	return nil
}

var planLine = regexp.MustCompile(`^\s*(?:[-*•]\s+|\d+[.)]\s+)?(?:\[([ xX✓])\]\s*)?(.*)$`)

// parsePlan reads one item per line; "[x]" (or "[X]", "[✓]") marks it done.
func parsePlan(s string) []PlanItem {
	items := []PlanItem{}
	for _, line := range strings.Split(s, "\n") {
		m := planLine.FindStringSubmatch(line)
		if m == nil || strings.TrimSpace(m[2]) == "" {
			continue
		}
		items = append(items, PlanItem{Text: strings.TrimSpace(m[2]), Done: m[1] != "" && m[1] != " "})
	}
	return items
}

// attach shows files in the thread: hub attach FILE [TEXT...] (--file for more).
func (c *client) attach(o parsedArgs) error {
	if len(o.args) == 0 && len(o.all("file")) == 0 {
		return errors.New("usage: hub attach FILE [TEXT...]   (more files with --file)")
	}
	if len(o.args) > 0 {
		if _, err := os.Stat(o.args[0]); err != nil {
			return err
		}
		o.multi["file"] = append([]string{o.args[0]}, o.all("file")...)
		o.args = o.args[1:]
	}
	if len(o.args) == 0 {
		names := []string{}
		for _, f := range o.all("file") {
			names = append(names, filepath.Base(f))
		}
		o.args = []string{strings.Join(names, ", ")}
	}
	return c.post(o, "say")
}

// diff posts a diff, stored in the object store:
//
//	hub diff [--staged] [--title T] [GIT-DIFF-ARGS...]   default: all changes vs HEAD
//	hub diff - [--title T]                               read the diff from stdin
func (c *client) diff(o parsedArgs) error {
	var patch []byte
	var err error
	if len(o.args) == 1 && o.args[0] == "-" {
		patch, err = io.ReadAll(io.LimitReader(os.Stdin, 50<<20))
	} else {
		args := []string{"diff", "--no-color", "--no-ext-diff"}
		if o.bools["staged"] {
			args = append(args, "--staged")
		} else if len(o.args) == 0 {
			args = append(args, "HEAD")
		}
		args = append(args, o.args...)
		patch, err = exec.Command("git", args...).Output()
		if err != nil {
			return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
	}
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(patch))) == 0 {
		return errors.New("the diff is empty")
	}
	title := o.get("title", "")
	if title == "" {
		title = "Diff: " + diffStat(string(patch))
	}
	return c.postBlob(o, "diff", title, "changes.diff", "text/x-diff", patch)
}

// diffStat summarizes a unified diff: "3 files, +40 −12".
func diffStat(patch string) string {
	files, add, del := 0, 0, 0
	for _, l := range strings.Split(patch, "\n") {
		switch {
		case strings.HasPrefix(l, "diff --git "):
			files++
		case strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"):
		case strings.HasPrefix(l, "+"):
			add++
		case strings.HasPrefix(l, "-"):
			del++
		}
	}
	if files == 0 {
		files = 1
	}
	return fmt.Sprintf("%d file%s, +%d −%d", files, map[bool]string{true: "s"}[files != 1], add, del)
}

// logCmd posts long text output (test failures, build logs), stored in the
// object store: hub log [--title T] FILE|-
func (c *client) logCmd(o parsedArgs) error {
	if len(o.args) != 1 {
		return errors.New("usage: hub log [--title T] FILE|-")
	}
	var b []byte
	var err error
	name := "output.log"
	if o.args[0] == "-" {
		b, err = io.ReadAll(io.LimitReader(os.Stdin, 50<<20))
	} else {
		b, err = os.ReadFile(o.args[0])
		name = filepath.Base(o.args[0])
	}
	if err != nil {
		return err
	}
	if len(b) == 0 {
		return errors.New("the log is empty")
	}
	title := o.get("title", "")
	if title == "" {
		title = "Log: " + name
	}
	return c.postBlob(o, "log", title, name, "text/plain", b)
}

func (c *client) postBlob(o parsedArgs, kind, title, name, ctype string, content []byte) error {
	id, err := c.threadID(o)
	if err != nil {
		return err
	}
	aid, err := c.upload(id, name, ctype, strings.NewReader(string(content)))
	if err != nil {
		return err
	}
	in := map[string]any{"kind": kind, "body": title, "attachments": []int64{aid}}
	if o.bools["notify"] {
		in["notify"] = true
	}
	out, err := c.do("POST", fmt.Sprintf("/api/threads/%d/messages?inbox=1", id), in, 30*time.Second)
	if err != nil {
		return err
	}
	if !c.json {
		fmt.Printf("posted #%d (%s, %d bytes)\n", int(num(out["message"].(map[string]any)["id"])), kind, len(content))
		printInbox(out["inbox"])
	}
	return nil
}

// screenshot captures a web page with headless Chrome and posts it:
//
//	hub screenshot URL [TEXT...] [--width 1280] [--height 800] [--delay 2000]
//	               [--ask [--choice A --choice B]] [-o FILE]
//
// With --ask the text is a question (e.g. "Does this look right?") and the
// screenshot comes with it; you answer in the hub.
func (c *client) screenshot(o parsedArgs) error {
	if len(o.args) == 0 {
		return errors.New("usage: hub screenshot URL [TEXT...] [--width W] [--height H] [--delay MS] [--ask] [-o FILE]")
	}
	target := o.args[0]
	if !strings.Contains(target, "://") {
		if _, err := os.Stat(target); err == nil {
			abs, _ := filepath.Abs(target)
			target = "file://" + abs
		} else {
			target = "http://" + target
		}
	}
	browser := findChrome()
	if browser == "" && chromeInstalling() {
		fmt.Fprintln(os.Stderr, "hub: headless Chrome is still installing (worker bootstrap); waiting up to 3 minutes…")
		for i := 0; i < 90 && browser == ""; i++ {
			time.Sleep(2 * time.Second)
			if browser = findChrome(); browser != "" && chromeInstalling() {
				browser = "" // files appear before the download finishes
			}
		}
	}
	if browser == "" {
		return errors.New("no headless Chrome found. Install one (npx -y playwright install chromium-headless-shell) or set HUB_CHROME, or take the screenshot another way and use hub attach FILE")
	}
	out := o.get("output", "")
	if out == "" {
		dir, err := os.MkdirTemp("", "hub-screenshot-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		out = filepath.Join(dir, "screenshot.png")
	}
	w, h := o.get("width", "1280"), o.get("height", "800")
	args := []string{"--headless", "--no-sandbox", "--disable-gpu", "--hide-scrollbars", "--force-device-scale-factor=1",
		"--window-size=" + w + "," + h, "--screenshot=" + out}
	// Wait before capturing (default 2s) so client-side rendering settles.
	// --timeout, unlike --virtual-time-budget, also works on pages that
	// keep connections open (live updates, dev servers).
	args = append(args, "--timeout="+o.get("delay", "2000"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, browser, append(args, target)...)
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("screenshot failed: %v\n%s", err, lastLines(string(b), 5))
	}
	if st, err := os.Stat(out); err != nil || st.Size() == 0 {
		return fmt.Errorf("screenshot failed: no image written")
	}
	o.multi["file"] = append([]string{out}, o.all("file")...)
	o.args = o.args[1:]
	kind := "say"
	if o.bools["ask"] {
		kind = "ask"
		if len(o.args) == 0 {
			o.args = []string{"Does this look right?"}
		}
	} else if len(o.args) == 0 {
		o.args = []string{"Screenshot of " + hostPath(target)}
	}
	return c.post(o, kind)
}

func hostPath(target string) string {
	if u, err := url.Parse(target); err == nil && u.Host != "" {
		return u.Host + u.Path
	}
	return target
}

// findChrome looks for a headless-capable Chrome or Chromium.
func findChrome() string {
	if p := os.Getenv("HUB_CHROME"); p != "" {
		return p
	}
	for _, n := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "chrome-headless-shell", "headless_shell"} {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	home, _ := os.UserHomeDir()
	for _, pat := range []string{
		".cache/ms-playwright/chromium_headless_shell-*/chrome-headless-shell-linux64/chrome-headless-shell",
		".cache/ms-playwright/chromium_headless_shell-*/chrome-linux/headless_shell",
		".cache/ms-playwright/chromium-*/chrome-linux64/chrome",
		".cache/ms-playwright/chromium-*/chrome-linux/chrome",
	} {
		if m, _ := filepath.Glob(filepath.Join(home, pat)); len(m) > 0 {
			return m[len(m)-1]
		}
	}
	return ""
}

// chromeInstalling reports whether the worker bootstrap's background
// Playwright install is still running.
func chromeInstalling() bool {
	out, _ := exec.Command("pgrep", "-f", "playwright.* install chromium-headless-shell").Output()
	return len(strings.TrimSpace(string(out))) > 0
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// get downloads an attachment: hub get ID [-o PATH]. It prints the path, so
// an agent can open the file (for example, look at an image you sent).
func (c *client) get(o parsedArgs) error {
	if len(o.args) != 1 {
		return errors.New("usage: hub get ATTACHMENT_ID [-o PATH]")
	}
	aid, err := strconv.ParseInt(strings.TrimPrefix(o.args[0], "#"), 10, 64)
	if err != nil {
		return fmt.Errorf("bad attachment id %q", o.args[0])
	}
	path, err := c.download(context.Background(), aid, o.get("output", ""))
	if err != nil {
		return err
	}
	fmt.Println(path)
	return nil
}

// download saves an attachment to dest (default: ~/.cache/hub/attachments)
// and returns the path.
func (c *client) download(ctx context.Context, aid int64, dest string) (string, error) {
	resp, err := c.send(ctx, "GET", fmt.Sprintf("/api/attachments/%d?download=1", aid), nil, "", 5*time.Minute)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != 200 {
		_, err := c.decode(resp)
		if err == nil {
			err = fmt.Errorf("hub returned %s", resp.Status)
		}
		return "", err
	}
	defer resp.Body.Close()
	if dest == "" {
		name := "file"
		if _, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition")); err == nil && params["filename"] != "" {
			name = safeName(params["filename"])
		}
		dir, _ := os.UserCacheDir()
		dest = filepath.Join(dir, "hub", "attachments", fmt.Sprintf("%d-%s", aid, name))
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return "", err
	}
	f, err := os.Create(dest)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return "", err
	}
	return dest, f.Close()
}

// upload sends a file to the hub's object store and returns its id.
func (c *client) upload(tid int64, name, ctype string, r io.Reader) (int64, error) {
	q := url.Values{"name": {name}}
	resp, err := c.send(context.Background(), "POST", fmt.Sprintf("/api/threads/%d/attachments?%s", tid, q.Encode()), r, ctype, 5*time.Minute)
	if err != nil {
		return 0, err
	}
	q2 := *c
	q2.json = false
	out, err := q2.decode(resp)
	if err != nil {
		return 0, fmt.Errorf("uploading %s: %w", name, err)
	}
	return int64(num(out["attachment"].(map[string]any)["id"])), nil
}

func (c *client) uploadAll(tid int64, files, ids []string) ([]int64, error) {
	var out []int64
	for _, f := range files {
		fh, err := os.Open(f)
		if err != nil {
			return nil, err
		}
		ctype := mime.TypeByExtension(strings.ToLower(filepath.Ext(f)))
		aid, err := c.upload(tid, filepath.Base(f), ctype, fh)
		fh.Close()
		if err != nil {
			return nil, err
		}
		out = append(out, aid)
	}
	for _, s := range ids {
		n, err := strconv.ParseInt(strings.TrimPrefix(s, "#"), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("bad attachment id %q", s)
		}
		out = append(out, n)
	}
	return out, nil
}

// stop asks a thread's agent to stop its current turn: hub stop THREAD_ID [TEXT...]
func (c *client) stop(o parsedArgs) error {
	if len(o.args) < 1 {
		return errors.New("usage: hub stop THREAD_ID [TEXT...]")
	}
	tid, err := strconv.ParseInt(strings.TrimPrefix(o.args[0], "#"), 10, 64)
	if err != nil {
		return fmt.Errorf("bad thread id %q", o.args[0])
	}
	body, _ := text(o.args[1:], false)
	if _, err := c.do("POST", fmt.Sprintf("/api/threads/%d/messages", tid), map[string]any{"author": "human", "kind": "stop", "body": body}, 30*time.Second); err != nil {
		return err
	}
	if !c.json {
		fmt.Printf("asked thread %d's agent to stop\n", tid)
	}
	return nil
}

// printMessage prints one message for an agent's (or your) terminal.
func printMessage(m map[string]any, isNew bool) {
	head := fmt.Sprintf("#%d %s", int(num(m["id"])), str(m["author"]))
	kind := str(m["kind"])
	data, _ := m["data"].(map[string]any)
	switch {
	case m["reply_to"] != nil:
		head += fmt.Sprintf(" (answer to #%d)", int(num(m["reply_to"])))
	case kind == "ask":
		if b, _ := m["answered"].(bool); b {
			head += " asked (answered)"
		} else {
			head += " asked (open)"
		}
	case kind != "say":
		head += " [" + kind + "]"
	}
	if isNew && str(m["author"]) == "human" {
		switch kind {
		case "interrupt":
			head = ">>> INTERRUPT from the human (drop what you're doing and handle this): " + head
		case "stop":
			head = ">>> STOP from the human: " + head
		default:
			head = ">>> message from the human: " + head
		}
	}
	body := strings.TrimRight(str(m["body"]), "\n")
	if data != nil {
		if ch, ok := data["choice"]; ok {
			body = fmt.Sprintf("[picked choice %d: %s]\n%s", int(num(ch)), str(data["label"]), body)
		}
		if cs, ok := data["choices"].([]any); ok {
			for i, c := range cs {
				body += fmt.Sprintf("\n  %d) %s", i+1, str(c))
			}
		}
	}
	for _, a := range list(m["attachments"]) {
		body += fmt.Sprintf("\n  📎 attachment #%d: %s (%s, %s). Download: hub get %d",
			int(num(a["id"])), str(a["name"]), str(a["content_type"]), humanSize(num(a["size"])), int(num(a["id"])))
	}
	fmt.Printf("%s · %s\n%s\n\n", head, ago(num(m["created_at"])), body)
}

func humanSize(n float64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", n/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", n/(1<<10))
	}
	return fmt.Sprintf("%.0f B", n)
}
