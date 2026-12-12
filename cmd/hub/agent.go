package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// harness knows how to run one coding agent non-interactively: start a
// session with a prompt, and resume that same session with a new message.
type harness struct {
	start  func(session, model, title, prompt string) []string
	resume func(session, model, prompt string) []string
}

var harnesses = map[string]harness{
	"opencode": {
		// --session creates the session under our id if it doesn't exist,
		// so resuming needs no output parsing. --auto approves permission
		// prompts that nobody is there to answer.
		start: func(session, model, title, prompt string) []string {
			args := []string{"opencode", "run", "--auto", "--session", session, "--title", title}
			if model != "" {
				args = append(args, "--model", model)
			}
			return append(args, prompt)
		},
		resume: func(session, model, prompt string) []string {
			args := []string{"opencode", "run", "--auto", "--session", session}
			if model != "" {
				args = append(args, "--model", model)
			}
			return append(args, prompt)
		},
	},
}

const agentPreamble = `You are working in hub thread #%d, which the human watches (often from a phone).
You are already joined to it: do NOT run "hub join". Use the hub skill for everything else:
"hub say" for progress at milestones, "hub ask" + "hub wait" for decisions,
"hub pr"/"hub link" for results, and "hub done"/"hub fail" with a summary when the task ends.
After your turn ends, the human can still reply in the thread; you'll be resumed with their message.

The task:

`

// agent runs a coding agent for a hub thread and keeps it reachable: when
// the agent's turn ends, it waits for the human's next message in the hub
// and resumes the same session with it, until stopped.
//
//	hub agent [--harness opencode] [--model M] [--agent NAME] [--title T] PROMPT...|-
//	hub agent --resume [-t ID] [--session S]   just listen; resume when the human writes
func (c *client) agent(o parsedArgs) error {
	name := o.get("harness", "opencode")
	h, ok := harnesses[name]
	if !ok {
		return fmt.Errorf("unknown harness %q (supported: opencode)", name)
	}
	if _, err := exec.LookPath(name); err != nil {
		return fmt.Errorf("%s is not installed", name)
	}
	resume := o.bools["resume"]
	prompt, err := text(o.args, !resume)
	if err != nil {
		return errors.New("usage: hub agent [--harness opencode] [--model M] [--title T] PROMPT...  (or --resume)")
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
	session := o.get("session", fmt.Sprintf("ses_hubthread%d", tid))
	logf("thread %d, %s session %s", tid, name, session)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if !resume {
		c.turn(ctx, tid, h.start(session, model, title, fmt.Sprintf(agentPreamble, tid)+prompt))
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
		c.setStatus(tid, "running", "")
		// Acknowledge before the turn: if this listener dies mid-turn, a new
		// one shouldn't replay the same messages.
		c.ack(tid, int64(num(msgs[len(msgs)-1]["id"])))
		c.turn(ctx, tid, h.resume(session, model, humanPrompt(msgs)))
	}
	logf("stopped")
	return nil
}

// turn runs one agent invocation, then marks the thread idle if the agent
// left it running (it ended its turn without done/fail or a question).
func (c *client) turn(ctx context.Context, tid int64, argv []string) {
	logf("running %s", strings.Join(argv[:min(len(argv), 5)], " "))
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		return
	}
	// Messages the agent already read during its turn (hub command output)
	// don't need to be sent again.
	c.ack(tid, 0)
	status := c.threadStatus(tid)
	note := "Turn ended. Reply here to continue."
	if err != nil {
		note = fmt.Sprintf("The agent exited with an error (%v). Reply here to retry or continue.", err)
	}
	if status == "running" {
		c.setStatus(tid, "idle", note)
	}
}

// waitForHuman blocks until the human writes something the listener hasn't
// acknowledged. Delivery is at-least-once: nothing is marked delivered until
// ack, so a response lost in transit is sent again on the next poll.
func (c *client) waitForHuman(ctx context.Context, tid int64) ([]map[string]any, error) {
	for ctx.Err() == nil {
		// Short polls: if the VM is paused and resumed mid-poll, the dead
		// connection is noticed within a minute and a half.
		out, err := c.do("GET", fmt.Sprintf("/api/threads/%d/listen?wait=50", tid), nil, 80*time.Second)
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

func humanPrompt(msgs []map[string]any) string {
	var b strings.Builder
	b.WriteString("The human replied in the hub thread:\n")
	for _, m := range msgs {
		b.WriteString("\n---\n")
		if m["reply_to"] != nil {
			fmt.Fprintf(&b, "(answering your question #%d)\n", int(num(m["reply_to"])))
		}
		b.WriteString(str(m["body"]))
		b.WriteString("\n")
	}
	b.WriteString("---\n\nAct on it, keep the human posted through the hub as before, and end with hub done/fail if the work is finished.")
	return b.String()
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
