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

// `hub agent` runs OpenCode for a hub thread and keeps it reachable:
//
//   - while the agent works, your messages are handed to it before its next
//     model call (steering), and an interrupt or stop aborts its turn;
//   - when its turn ends, it waits for your next message and resumes the
//     same session with it;
//   - it survives crashes. The session lives in OpenCode's background
//     service, so `hub agent` can restart at any time: it finds the agent
//     still working and follows along, or finds the turn cut off (the
//     service died) and has the agent pick up where it stopped. Your
//     messages are acknowledged only once OpenCode has them, and prompts
//     carry ids derived from your messages, so resending after a crash
//     never delivers anything twice.
//
// On workers, systemd restarts both `hub agent` and the OpenCode service if
// they die (see agentUnit).

// driver is one agent session (agent_opencode.go). An interface so the
// listener can be tested without OpenCode.
type driver interface {
	// State reports whether the agent is working, idle, or was cut off.
	State(ctx context.Context) (turnState, error)
	// Send queues a prompt (with optional image files) and starts the
	// agent; a prompt that arrives mid-turn is seen before its next model
	// call. Idempotent by id.
	Send(ctx context.Context, id, text string, files []string) error
	// Steer hands a message to the running turn. Idempotent by id.
	Steer(ctx context.Context, id, text string, files []string) error
	// Wait blocks until the agent is done: the failed turn's error,
	// errCrashed if the turn was cut off.
	Wait(ctx context.Context) error
	// Interrupt aborts the running turn (errNotRunning if none); Wait then
	// returns.
	Interrupt(ctx context.Context) error
}

var errNotRunning = errors.New("no turn is running")

// Timings, variables for tests.
var (
	// how long a turn that looks cut off at startup is given to start (its
	// prompt may have just been sent)
	unfinishedGrace = 10 * time.Second
	// between attempts to reach OpenCode
	retryEvery = 5 * time.Second
)

type driverOpts struct {
	session string
	model   string
	title   string
	log     io.Writer
}

func sessionID(tid int64) string { return fmt.Sprintf("ses_hubthread%d", tid) }

// promptID is the OpenCode message id for a prompt that answers hub
// messages up to mid.
func promptID(tid, mid int64) string { return fmt.Sprintf("msg_hub%dm%d", tid, mid) }

func recoverID(tid int64) string {
	return fmt.Sprintf("msg_hub%drecover%d", tid, time.Now().UnixMilli())
}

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

const recoverPrompt = `(hub agent) Your previous turn was cut off: the agent process stopped in the middle of it and has been restarted. Whatever was running at that moment (commands, servers, edits in progress) was killed. Check the state of what you were doing, then carry on with the task, keeping the human posted through the hub as before.`

// hub agent [--model M] [--agent NAME] [--title T] PROMPT...|-
// hub agent --resume [-t ID] [--session S]   just listen; resume when the human writes
func (c *client) agent(o parsedArgs) error {
	if h := o.get("harness", "opencode"); h != "opencode" {
		return fmt.Errorf("unknown harness %q: hub agent runs OpenCode", h)
	}
	if _, err := exec.LookPath("opencode"); err != nil {
		return errors.New("opencode is not installed")
	}
	resume := o.bools["resume"]
	prompt, err := text(o.args, !resume)
	if err != nil {
		return errors.New("usage: hub agent [--model M] [--title T] PROMPT...  (or --resume)")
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
		jo.vals = map[string]string{"agent": o.get("agent", "opencode@"+host), "kind": "opencode", "title": title}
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
	session := o.get("session", sessionID(tid))
	logf("thread %d, opencode session %s", tid, session)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	d, err := openOpenCode(ctx, driverOpts{session: session, model: model, title: title, log: os.Stdout})
	if err != nil {
		return fmt.Errorf("starting opencode: %w", err)
	}
	a := &agentRun{c: c, tid: tid, d: d}
	if resume {
		prompt = ""
	}
	a.run(ctx, prompt)
	logf("stopped")
	return nil
}

type agentRun struct {
	c   *client
	tid int64
	d   driver
}

// run picks the session up where it is (starting the task if it's new),
// then serves the thread until ctx ends.
func (a *agentRun) run(ctx context.Context, task string) {
	a.recover(ctx, task)
	for ctx.Err() == nil {
		msgs, err := a.c.waitForHuman(ctx, a.tid)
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
			a.c.ack(a.tid, last)
			a.c.setStatus(a.tid, "idle", "Nothing was running. Reply here to continue.")
			continue
		}
		a.c.setStatus(a.tid, "running", "")
		p, files := a.humanPrompt(ctx, work, false)
		a.turn(ctx, promptID(a.tid, last), p, files, last)
	}
}

// recover looks at the session when the listener starts: a new one gets
// the task; one the agent is still working in (only the listener died) is
// followed; one whose turn was cut off is resumed.
func (a *agentRun) recover(ctx context.Context, task string) {
	ts, err := a.settledState(ctx)
	if err != nil {
		return
	}
	switch ts.state {
	case stateNew:
		if task != "" {
			a.turn(ctx, fmt.Sprintf("msg_hub%dtask", a.tid), fmt.Sprintf(agentPreamble, a.tid)+task, nil, 0)
		}
	case stateRunning:
		logf("the agent is already working (this listener restarted): following its turn")
		a.c.setStatus(a.tid, "running", "")
		a.turn(ctx, "", "", nil, 0)
	case stateUnfinished:
		logf("the session's last turn was cut off: resuming it")
		a.warn("the agent was cut off mid-turn (it crashed or was restarted); it's picking up where it left off.")
		a.c.setStatus(a.tid, "running", "")
		a.turn(ctx, recoverID(a.tid), recoverPrompt, nil, 0)
	}
}

// settledState waits until OpenCode answers. A turn that looks cut off is
// given a few seconds to start: its prompt may just have been sent.
func (a *agentRun) settledState(ctx context.Context) (turnState, error) {
	grace := time.Now().Add(unfinishedGrace)
	for attempt := 0; ; attempt++ {
		ts, err := a.d.State(ctx)
		if err == nil && (ts.state != stateUnfinished || time.Now().After(grace)) {
			return ts, nil
		}
		if err != nil && attempt%30 == 0 {
			logf("checking the session: %v (retrying)", err)
		}
		if !sleep(ctx, min(2*time.Second, retryEvery)) {
			return ts, ctx.Err()
		}
	}
}

type watchResult struct {
	kind string // "", "interrupt", or "stop"
	upto int64
	msgs []map[string]any
}

// turn sends a prompt (id "" follows the turn already running) and sees the
// agent's work through: your messages meanwhile are steered in, an interrupt
// aborts the turn and sends your new instructions, and a turn the service
// lost is resumed. The prompt answers hub messages up to ack, which are
// acknowledged once OpenCode has it.
func (a *agentRun) turn(ctx context.Context, id, prompt string, files []string, ack int64) {
	crashes := 0
	for ctx.Err() == nil {
		if id != "" {
			logf("turn: %s", firstLine(prompt, 70))
			if !a.send(ctx, id, prompt, files) {
				return
			}
			if ack > 0 {
				a.c.ack(a.tid, ack)
			}
		}
		id, prompt, files, ack = "", "", nil, 0

		wctx, stopWatch := context.WithCancel(ctx)
		result := make(chan watchResult, 1)
		go func() { result <- a.watch(wctx) }()
		err := a.d.Wait(ctx)
		stopWatch()
		wr := <-result
		if ctx.Err() != nil {
			return
		}
		switch wr.kind {
		case "interrupt":
			prompt, files = a.humanPrompt(ctx, wr.msgs, true)
			id, ack = promptID(a.tid, wr.upto), wr.upto
			continue
		case "stop":
			a.c.ack(a.tid, wr.upto)
			a.c.setStatus(a.tid, "idle", "Stopped by you. Reply here to continue.")
			return
		}
		if errors.Is(err, errCrashed) {
			if crashes++; crashes > 3 {
				a.warn("the agent's turn keeps getting cut off, so I've stopped resuming it. Reply here to try again.")
				a.c.setStatus(a.tid, "idle", "The agent kept crashing. Reply here to try again.")
				return
			}
			logf("the turn was cut off: resuming it")
			a.warn("the agent was cut off mid-turn (its OpenCode service restarted); it's picking up where it left off.")
			id, prompt = recoverID(a.tid), recoverPrompt
			continue
		}
		// A message steered in just as the turn ended starts another one.
		if ts, e := a.d.State(ctx); e == nil && ts.state == stateRunning {
			continue
		}
		// Messages the agent already read during its turn (hub command
		// output) don't need to be sent again.
		a.c.ack(a.tid, 0)
		note := "Turn ended. Reply here to continue."
		if err != nil {
			note = fmt.Sprintf("The agent stopped with an error (%v). Reply here to retry or continue.", err)
		}
		if a.c.threadStatus(a.tid) == "running" {
			a.c.setStatus(a.tid, "idle", note)
		}
		return
	}
}

// send delivers a prompt, retrying while OpenCode is unreachable (its
// service restarts on its own).
func (a *agentRun) send(ctx context.Context, id, prompt string, files []string) bool {
	for attempt := 1; ; attempt++ {
		err := a.d.Send(ctx, id, prompt, files)
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		logf("sending the prompt: %v (retrying)", err)
		if attempt == 6 {
			a.warn(fmt.Sprintf("can't reach OpenCode (%v); still trying.", err))
		}
		if !sleep(ctx, retryEvery) {
			return false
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
				err := a.d.Steer(ctx, promptID(a.tid, mid), text, files)
				switch {
				case err == nil:
					logf("steered message #%d into the turn", mid)
					a.c.ack(a.tid, mid)
					continue
				case ctx.Err() != nil:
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

// sleep waits for d; false if ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
