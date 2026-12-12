package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// `hub agent` runs a coding agent for a hub thread and keeps it reachable:
//
//   - while the agent works, your messages are handed to it before its next
//     model call (steering), and an interrupt or stop aborts its turn;
//   - when its turn ends, it waits for your next message and resumes the
//     same session with it.
//
// Everything harness-specific lives behind the driver interface, one
// implementation per harness (agent_opencode.go, agent_pi.go). The hub
// itself never knows which harness runs.

// driver runs one agent session.
type driver interface {
	// Turn sends a prompt (with optional image files) and blocks until the
	// agent has finished working on it.
	Turn(ctx context.Context, prompt string, files []string) error
	// Steer hands a message to the running turn; the agent sees it before
	// its next model call. id makes retries idempotent where the harness
	// supports it. errNotRunning if no turn is running.
	Steer(ctx context.Context, id, text string, files []string) error
	// Interrupt aborts the running turn; Turn then returns.
	// errNotRunning if no turn is running.
	Interrupt(ctx context.Context) error
	Close() error
}

var (
	errNotRunning  = errors.New("no turn is running")
	errUnsupported = errors.New("not supported by this harness")
)

type driverOpts struct {
	session string
	model   string
	title   string
	resume  bool // the session already exists
	log     io.Writer
}

// harness describes one supported agent. Only open-source harnesses are
// supported: OpenCode and Pi.
type harness struct {
	bin       string
	sessionID func(tid int64) string
	open      func(o driverOpts) (driver, error)
}

var harnesses = map[string]harness{
	"opencode": {bin: "opencode", sessionID: func(t int64) string { return fmt.Sprintf("ses_hubthread%d", t) }, open: openOpenCode},
	"pi":       {bin: "pi", sessionID: func(t int64) string { return fmt.Sprintf("hubthread-%d", t) }, open: openPi},
}

func harnessNames() string { return "opencode, pi" }

const agentPreamble = `You are working in hub thread #%d, which the human watches live (often from a phone).
You are already joined to it: do NOT run "hub join". Use the hub skill throughout:
- "hub now" whenever you start something new, and "hub plan" for your checklist (live, no notifications)
- "hub say" at milestones, "hub decide" for notable choices, "hub blocked" if you're stuck
- "hub ask" (with --choice, --file, or "hub screenshot URL --ask") for decisions; then "hub wait"
- "hub diff", "hub log", "hub attach", "hub pr", "hub link" to show results
- "hub done"/"hub fail" with a summary when the task ends.
Messages from the human may arrive while you work: they appear as user messages. Act on them.
After your turn ends, the human can still reply in the thread; you'll be resumed with their message.

The task:

`

// hub agent [--harness opencode|pi] [--model M] [--agent NAME] [--title T] PROMPT...|-
// hub agent --resume [-t ID] [--session S]   just listen; resume when the human writes
func (c *client) agent(o parsedArgs) error {
	name := o.get("harness", "opencode")
	h, ok := harnesses[name]
	if !ok {
		return fmt.Errorf("unknown harness %q (supported: %s)", name, harnessNames())
	}
	if _, err := exec.LookPath(h.bin); err != nil {
		return fmt.Errorf("%s is not installed", h.bin)
	}
	resume := o.bools["resume"]
	prompt, err := text(o.args, !resume)
	if err != nil {
		return fmt.Errorf("usage: hub agent [--harness %s] [--model M] [--title T] PROMPT...  (or --resume)", strings.ReplaceAll(harnessNames(), ", ", "|"))
	}
	model := o.get("model", "")
	title := o.get("title", firstLine(prompt, 80))

	// The thread: an existing one (-t, $HUB_THREAD, saved, or this VM's
	// active thread), else a new one.
	tid, err := c.threadID(o)
	if err != nil || (!resume && o.get("thread", "") == "" && !c.activeThread(tid)) {
		if resume {
			return errors.New("--resume needs an existing thread (-t ID)")
		}
		host, _ := os.Hostname()
		jo := o
		jo.vals = map[string]string{"agent": o.get("agent", name+"@"+host), "kind": name, "title": title}
		jo.bools = map[string]bool{"new": true}
		jo.args = nil
		if err := c.join(jo); err != nil {
			return err
		}
		if tid, err = c.threadID(parsedArgs{vals: map[string]string{}}); err != nil {
			return err
		}
	}
	os.Setenv("HUB_THREAD", strconv.FormatInt(tid, 10))
	session := o.get("session", h.sessionID(tid))
	logf("thread %d, %s session %s", tid, name, session)

	d, err := h.open(driverOpts{session: session, model: model, title: title, resume: resume, log: os.Stdout})
	if err != nil {
		return fmt.Errorf("starting %s: %w", name, err)
	}
	defer d.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a := &agentRun{c: c, tid: tid, d: d}

	if !resume {
		a.turn(ctx, fmt.Sprintf(agentPreamble, tid)+prompt, nil)
	}
	for ctx.Err() == nil {
		msgs, err := c.waitForHuman(ctx, tid)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			logf("waiting for messages: %v (retrying)", err)
			sleep(ctx, 5*time.Second)
			continue
		}
		last := int64(num(msgs[len(msgs)-1]["id"]))
		// A stop with nothing running: nothing to do but acknowledge it.
		var work []map[string]any
		for _, m := range msgs {
			if str(m["kind"]) != "stop" {
				work = append(work, m)
			}
		}
		if len(work) == 0 {
			c.ack(tid, last)
			c.setStatus(tid, "idle", "Nothing was running. Reply here to continue.")
			continue
		}
		c.setStatus(tid, "running", "")
		// Acknowledge before the turn: if this listener dies mid-turn, a new
		// one shouldn't replay the same messages.
		c.ack(tid, last)
		p, files := a.humanPrompt(ctx, work, false)
		a.turn(ctx, p, files)
	}
	logf("stopped")
	return nil
}

type agentRun struct {
	c   *client
	tid int64
	d   driver
}

type watchResult struct {
	kind string // "", "interrupt", or "stop"
	upto int64
	msgs []map[string]any
}

// turn runs prompts until the agent's work is done: one turn, plus another
// for each interrupt (which carries your new instructions). Your messages
// meanwhile are steered into the running turn.
func (a *agentRun) turn(ctx context.Context, prompt string, files []string) {
	for prompt != "" && ctx.Err() == nil {
		wctx, stopWatch := context.WithCancel(ctx)
		result := make(chan watchResult, 1)
		go func() { result <- a.watch(wctx) }()
		logf("turn: %s", firstLine(prompt, 70))
		err := a.d.Turn(ctx, prompt, files)
		stopWatch()
		wr := <-result
		prompt, files = "", nil
		if ctx.Err() != nil {
			return
		}
		switch wr.kind {
		case "interrupt":
			a.c.ack(a.tid, wr.upto)
			prompt, files = a.humanPrompt(ctx, wr.msgs, true)
			continue
		case "stop":
			a.c.ack(a.tid, wr.upto)
			a.c.setStatus(a.tid, "idle", "Stopped by you. Reply here to continue.")
			return
		}
		// Messages the agent already read during its turn (hub command
		// output) don't need to be sent again.
		a.c.ack(a.tid, 0)
		note := "Turn ended. Reply here to continue."
		if err != nil {
			note = fmt.Sprintf("The agent exited with an error (%v). Reply here to retry or continue.", err)
		}
		if a.c.threadStatus(a.tid) == "running" {
			a.c.setStatus(a.tid, "idle", note)
		}
	}
}

// watch follows the thread while a turn runs. Ordinary messages are steered
// into the turn; an interrupt or stop aborts it and ends the watch.
func (a *agentRun) watch(ctx context.Context) watchResult {
	steer := true
	for ctx.Err() == nil {
		q := "?wait=50"
		if !steer {
			q += "&urgent=1" // only wake up for an interrupt or stop
		}
		out, err := a.c.doCtx(ctx, "GET", fmt.Sprintf("/api/threads/%d/listen%s", a.tid, q), nil, 80*time.Second)
		if err != nil {
			if ctx.Err() == nil {
				logf("watching for messages: %v (retrying)", err)
				sleep(ctx, 5*time.Second)
			}
			continue
		}
		msgs := list(out["messages"])
		var unsent []map[string]any // not steered: they go with an interrupt
		for _, m := range msgs {
			mid := int64(num(m["id"]))
			switch kind := str(m["kind"]); kind {
			case "interrupt", "stop":
				logf("%s from the human: interrupting the turn", kind)
				if err := a.d.Interrupt(ctx); err != nil && !errors.Is(err, errNotRunning) {
					logf("interrupt: %v", err)
					a.warn(fmt.Sprintf("couldn't interrupt the agent cleanly (%v); it will pick up your message when its turn ends", err))
				}
				return watchResult{kind: kind, upto: mid, msgs: append(unsent, m)}
			default:
				if !steer {
					unsent = append(unsent, m)
					continue
				}
				text, files := a.steerText(ctx, m)
				err := a.d.Steer(ctx, fmt.Sprintf("hub%dm%d", a.tid, mid), text, files)
				switch {
				case err == nil:
					logf("steered message #%d into the turn", mid)
					a.c.ack(a.tid, mid)
					continue
				case errors.Is(err, errNotRunning) || ctx.Err() != nil:
					return watchResult{} // the turn is ending; the listener takes it from here
				default:
					// Can't steer: leave messages for the end of the turn
					// (or the agent's own hub commands), still honoring
					// interrupts.
					logf("steering: %v; delivering messages when the turn ends", err)
					steer = false
					unsent = append(unsent, m)
				}
			}
		}
	}
	return watchResult{}
}

func (a *agentRun) warn(msg string) {
	a.c.do("POST", fmt.Sprintf("/api/threads/%d/messages", a.tid), map[string]any{"kind": "say", "body": "⚠️ hub agent: " + msg, "notify": false}, 15*time.Second)
}

// humanPrompt turns your messages into the agent's next prompt. Images you
// attached are downloaded and passed to the agent directly.
func (a *agentRun) humanPrompt(ctx context.Context, msgs []map[string]any, interrupted bool) (string, []string) {
	var b strings.Builder
	if interrupted {
		b.WriteString("The human INTERRUPTED you in the hub thread. Your previous work was stopped mid-step; check the state of anything you were changing. Their message:\n")
	} else {
		b.WriteString("The human replied in the hub thread:\n")
	}
	var files []string
	for _, m := range msgs {
		b.WriteString("\n---\n")
		text, f := a.messageText(ctx, m)
		b.WriteString(text)
		files = append(files, f...)
	}
	b.WriteString("---\n\nAct on it, keep the human posted through the hub as before, and end with hub done/fail if the work is finished.")
	return b.String(), files
}

func (a *agentRun) steerText(ctx context.Context, m map[string]any) (string, []string) {
	text, files := a.messageText(ctx, m)
	return "Message from the human in the hub thread (sent while you were working; take it into account now):\n\n" + text, files
}

// messageText renders one message for the agent, fetching image
// attachments so they can be handed over as files.
func (a *agentRun) messageText(ctx context.Context, m map[string]any) (string, []string) {
	var b strings.Builder
	if m["reply_to"] != nil {
		fmt.Fprintf(&b, "(answering your question #%d)\n", int(num(m["reply_to"])))
	}
	if data, ok := m["data"].(map[string]any); ok && data["choice"] != nil {
		fmt.Fprintf(&b, "[picked choice %d: %s]\n", int(num(data["choice"])), str(data["label"]))
	}
	if body := str(m["body"]); body != "📎" {
		b.WriteString(body)
		b.WriteString("\n")
	}
	var files []string
	for _, at := range list(m["attachments"]) {
		aid := int64(num(at["id"]))
		name, ctype := str(at["name"]), str(at["content_type"])
		if strings.HasPrefix(ctype, "image/") && num(at["size"]) <= 5<<20 && len(files) < 5 {
			if p, err := a.c.download(ctx, aid, ""); err == nil {
				files = append(files, p)
				fmt.Fprintf(&b, "(attached image %s, included with this message; saved at %s)\n", name, p)
				continue
			} else {
				logf("downloading attachment %d: %v", aid, err)
			}
		}
		fmt.Fprintf(&b, "(attachment #%d: %s, %s. Download it with: hub get %d)\n", aid, name, ctype, aid)
	}
	return b.String(), files
}

// waitForHuman blocks until the human writes something the listener hasn't
// acknowledged. Delivery is at-least-once: nothing is marked delivered until
// ack, so a response lost in transit is sent again on the next poll.
func (c *client) waitForHuman(ctx context.Context, tid int64) ([]map[string]any, error) {
	for ctx.Err() == nil {
		// Short polls: if the VM is paused and resumed mid-poll, the dead
		// connection is noticed within a minute and a half.
		out, err := c.doCtx(ctx, "GET", fmt.Sprintf("/api/threads/%d/listen?wait=50", tid), nil, 80*time.Second)
		if err != nil {
			return nil, err
		}
		if msgs := list(out["messages"]); len(msgs) > 0 {
			return msgs, nil
		}
	}
	return nil, ctx.Err()
}

func (c *client) ack(tid, upto int64) {
	q := *c
	q.json = false
	if _, err := q.do("POST", fmt.Sprintf("/api/threads/%d/ack", tid), map[string]int64{"upto": upto}, 15*time.Second); err != nil {
		logf("ack: %v", err)
	}
}

func (c *client) threadStatus(tid int64) string {
	q := *c
	q.json = false
	out, err := q.do("GET", fmt.Sprintf("/api/threads/%d", tid), nil, 15*time.Second)
	if err != nil {
		return ""
	}
	t, _ := out["thread"].(map[string]any)
	return str(t["status"])
}

func (c *client) setStatus(tid int64, status, summary string) {
	q := *c
	q.json = false
	if _, err := q.do("POST", fmt.Sprintf("/api/threads/%d/status", tid), map[string]string{"status": status, "summary": summary}, 15*time.Second); err != nil {
		logf("set status %s: %v", status, err)
	}
}

func firstLine(s string, n int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimLeft(s, "# ")
	if len(s) > n {
		s = s[:n-1] + "…"
	}
	return s
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[hub agent %s] %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
