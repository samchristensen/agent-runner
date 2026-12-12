package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// OpenCode: each turn is an `opencode run` against OpenCode's background
// service (--auto approves permission prompts nobody is there to answer).
// Steering and interrupts go through the service's HTTP API (`opencode
// api`, which finds the service and handles auth):
//
//	steer      POST /api/session/{id}/prompt  {delivery: "steer", resume: false}
//	           delivered before the agent's next model call; idempotent by id
//	interrupt  POST /api/session/{id}/interrupt?resume=false
//	           `opencode run` then exits; we start the next turn ourselves
//
// `opencode run` and `opencode api` must reach the same server: with no
// background service running, `run` starts a private one, which the API
// can't interrupt. So the service is started first.
type opencodeDriver struct {
	o           driverOpts
	mu          sync.Mutex
	cmd         *exec.Cmd
	done        chan struct{} // closed when cmd exits
	titled      bool
	interrupted bool
}

func openOpenCode(o driverOpts) (driver, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "opencode", "service", "start").CombinedOutput(); err != nil {
		logf("opencode service start: %v: %s (steering and interrupts may not work)", err, strings.TrimSpace(lastLines(string(out), 3)))
	}
	return &opencodeDriver{o: o, titled: o.resume}, nil
}

func (d *opencodeDriver) Turn(ctx context.Context, prompt string, files []string) error {
	for round := 0; ; round++ {
		args := []string{"run", "--auto", "--session", d.o.session}
		if !d.titled && d.o.title != "" {
			args = append(args, "--title", d.o.title)
		}
		if d.o.model != "" {
			args = append(args, "--model", d.o.model)
		}
		for _, f := range files {
			args = append(args, "--file", f)
		}
		args = append(args, "--", prompt)
		d.titled = true

		cmd := exec.CommandContext(ctx, "opencode", args...)
		cmd.Stdout, cmd.Stderr = d.o.log, d.o.log
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.WaitDelay = 10 * time.Second
		d.mu.Lock()
		if err := cmd.Start(); err != nil {
			d.mu.Unlock()
			return err
		}
		done := make(chan struct{})
		d.cmd, d.done, d.interrupted = cmd, done, false
		d.mu.Unlock()
		err := cmd.Wait()
		close(done)
		d.mu.Lock()
		d.cmd = nil
		interrupted := d.interrupted
		d.mu.Unlock()
		if ctx.Err() != nil || interrupted {
			if interrupted {
				return nil
			}
			return err
		}
		// A message steered in as the turn was finishing waits in the
		// session's inbox: give the agent a turn to handle it.
		if round < 3 && d.pendingInbox(ctx) {
			logf("messages arrived as the turn ended; continuing")
			prompt, files = "(Continue: answer the human's message(s) above, which arrived as you were finishing.)", nil
			continue
		}
		return err
	}
}

func (d *opencodeDriver) running() *exec.Cmd {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cmd
}

func (d *opencodeDriver) Steer(ctx context.Context, id, text string, files []string) error {
	if d.running() == nil {
		return errNotRunning
	}
	body := map[string]any{"id": "msg_" + id, "text": text, "delivery": "steer", "resume": false}
	if len(files) > 0 {
		var fs []map[string]string
		for _, f := range files {
			fs = append(fs, map[string]string{"uri": "file://" + f})
		}
		body["files"] = fs
	}
	_, err := d.api(ctx, "post", "/api/session/"+d.o.session+"/prompt", body)
	return err
}

func (d *opencodeDriver) Interrupt(ctx context.Context) error {
	d.mu.Lock()
	cmd, done := d.cmd, d.done
	if cmd == nil {
		d.mu.Unlock()
		return errNotRunning
	}
	d.interrupted = true
	d.mu.Unlock()
	out, err := d.api(ctx, "post", "/api/session/"+d.o.session+"/interrupt", nil, "resume=false")
	var r struct {
		Interrupted bool `json:"interrupted"`
	}
	ok := err == nil && json.Unmarshal(out, &r) == nil && r.Interrupted
	if !ok {
		logf("opencode interrupt API: interrupted=%v err=%v", r.Interrupted, err)
	}
	// `opencode run` exits once its session is interrupted. If it doesn't
	// (nothing interruptible in the service, e.g. it's only waiting for a
	// background shell job), stop the client: SIGINT, then SIGTERM.
	wait := func(d time.Duration) bool {
		select {
		case <-done:
			return true
		case <-time.After(d):
			return false
		}
	}
	if ok && wait(5*time.Second) {
		return nil
	}
	logf("opencode run still running after the interrupt; sending SIGINT")
	cmd.Process.Signal(syscall.SIGINT)
	if wait(10 * time.Second) {
		return nil
	}
	logf("opencode run ignored SIGINT; sending SIGTERM")
	cmd.Process.Signal(syscall.SIGTERM)
	if wait(10 * time.Second) {
		return nil
	}
	return fmt.Errorf("opencode run didn't stop")
}

func (d *opencodeDriver) Close() error { return nil }

// pendingInbox reports whether the session has undelivered user input.
func (d *opencodeDriver) pendingInbox(ctx context.Context) bool {
	out, err := d.api(ctx, "get", "/api/session/"+d.o.session+"/inbox", nil)
	if err != nil {
		return false
	}
	var r struct {
		Data []struct {
			Type string `json:"type"`
		} `json:"data"`
	}
	if json.Unmarshal(out, &r) != nil {
		return false
	}
	for _, it := range r.Data {
		if it.Type == "user" || it.Type == "synthetic" {
			return true
		}
	}
	return false
}

// api calls OpenCode's HTTP API through `opencode api`.
func (d *opencodeDriver) api(ctx context.Context, method, path string, body any, params ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := []string{"api", method, path}
	if body != nil {
		b, _ := json.Marshal(body)
		args = append(args, "--data", string(b))
	}
	for _, p := range params {
		args = append(args, "--param", p)
	}
	out, err := exec.CommandContext(ctx, "opencode", args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("opencode api %s %s: %v: %s", method, path, err, strings.TrimSpace(lastLines(string(out), 3)))
	}
	return out, nil
}
