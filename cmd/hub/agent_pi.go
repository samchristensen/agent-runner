package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Pi: one long-lived `pi --mode rpc` process per listener, speaking JSONL
// on stdin/stdout (see Pi's docs/rpc.md):
//
//	turn       {"type":"prompt"} then wait for the agent_settled event
//	steer      {"type":"steer"}: delivered after the current tool calls,
//	           before the next model call
//	interrupt  {"type":"abort"}: waits until the session is idle
//
// The session is addressed by id (--session-id), so a restarted listener
// (say, after the VM was paused) resumes the same conversation. Pi has no
// permission prompts. Extension dialogs can't be answered by anyone, so
// they're cancelled.
type piDriver struct {
	o     driverOpts
	cmd   *exec.Cmd
	stdin io.WriteCloser
	wmu   sync.Mutex // serializes writes to stdin

	mu      sync.Mutex
	seq     int
	pending map[string]chan map[string]any
	running bool
	settled chan bool // aborted?
	exited  chan struct{}
	exitErr error
}

func openPi(o driverOpts) (driver, error) {
	args := []string{"--mode", "rpc", "--session-id", o.session}
	if o.model != "" {
		args = append(args, "--model", o.model)
	}
	if !o.resume && o.title != "" {
		args = append(args, "--name", o.title)
	}
	cmd := exec.Command("pi", args...)
	cmd.Stderr = o.log
	cmd.Env = append(os.Environ(), piHeadlessEnv()...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	d := &piDriver{o: o, cmd: cmd, stdin: stdin, pending: map[string]chan map[string]any{},
		settled: make(chan bool, 8), exited: make(chan struct{})}
	go d.read(stdout)
	return d, nil
}

func (d *piDriver) read(r io.Reader) {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		// Records are split on LF only (JSON strings may hold U+2028).
		line, err := br.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			var ev map[string]any
			if json.Unmarshal(line, &ev) == nil {
				d.handle(ev)
			}
		}
		if err != nil {
			break
		}
	}
	d.exitErr = d.cmd.Wait()
	close(d.exited)
}

func (d *piDriver) handle(ev map[string]any) {
	switch str(ev["type"]) {
	case "response":
		d.mu.Lock()
		ch := d.pending[str(ev["id"])]
		delete(d.pending, str(ev["id"]))
		d.mu.Unlock()
		if ch != nil {
			ch <- ev
		}
	case "agent_settled":
		aborted, _ := ev["aborted"].(bool)
		select {
		case d.settled <- aborted:
		default:
		}
	case "extension_ui_request":
		switch m := str(ev["method"]); m {
		case "select", "confirm", "input", "editor":
			fmt.Fprintf(d.o.log, "[pi] extension dialog %q (%s): nobody can answer it here; cancelled\n", firstLine(str(ev["title"]), 100), m)
			d.write(map[string]any{"type": "extension_ui_response", "id": ev["id"], "cancelled": true})
		case "notify":
			fmt.Fprintf(d.o.log, "[pi] %s\n", str(ev["message"]))
		}
	case "tool_execution_start":
		args, _ := json.Marshal(ev["args"])
		fmt.Fprintf(d.o.log, "[pi] → %s %s\n", str(ev["toolName"]), firstLine(string(args), 160))
	case "tool_execution_end":
		if e, _ := ev["isError"].(bool); e {
			fmt.Fprintf(d.o.log, "[pi] ✗ %s failed\n", str(ev["toolName"]))
		}
	case "message_end":
		msg, _ := ev["message"].(map[string]any)
		if str(msg["role"]) != "assistant" {
			return
		}
		parts, _ := msg["content"].([]any)
		for _, p := range parts {
			if pm, _ := p.(map[string]any); str(pm["type"]) == "text" {
				fmt.Fprintf(d.o.log, "[pi] %s\n", strings.TrimSpace(str(pm["text"])))
			}
		}
		if e := str(msg["errorMessage"]); e != "" {
			fmt.Fprintf(d.o.log, "[pi] error: %s\n", e)
		}
	case "extension_error":
		fmt.Fprintf(d.o.log, "[pi] extension error (%s): %s\n", str(ev["extensionPath"]), str(ev["error"]))
	}
}

func (d *piDriver) write(rec map[string]any) error {
	b, _ := json.Marshal(rec)
	d.wmu.Lock()
	defer d.wmu.Unlock()
	_, err := d.stdin.Write(append(b, '\n'))
	return err
}

// call sends a command and waits for its response.
func (d *piDriver) call(ctx context.Context, rec map[string]any) (map[string]any, error) {
	d.mu.Lock()
	d.seq++
	id := fmt.Sprintf("hub-%d", d.seq)
	ch := make(chan map[string]any, 1)
	d.pending[id] = ch
	d.mu.Unlock()
	rec["id"] = id
	if err := d.write(rec); err != nil {
		return nil, fmt.Errorf("pi: %w", err)
	}
	select {
	case resp := <-ch:
		if ok, _ := resp["success"].(bool); !ok {
			return resp, fmt.Errorf("pi %s: %s", str(rec["type"]), str(resp["error"]))
		}
		return resp, nil
	case <-d.exited:
		return nil, fmt.Errorf("pi exited: %v", d.exitErr)
	case <-ctx.Done():
		d.mu.Lock()
		delete(d.pending, id)
		d.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (d *piDriver) Turn(ctx context.Context, prompt string, files []string) error {
	for len(d.settled) > 0 { // stale events from an earlier turn
		<-d.settled
	}
	rec := map[string]any{"type": "prompt", "message": prompt}
	if imgs := piImages(files); len(imgs) > 0 {
		rec["images"] = imgs
	}
	resp, err := d.call(ctx, rec)
	if err != nil {
		return err
	}
	data, _ := resp["data"].(map[string]any)
	if str(data["disposition"]) == "handled" {
		return nil
	}
	d.mu.Lock()
	d.running = true
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.running = false
		d.mu.Unlock()
	}()
	select {
	case <-d.settled:
		return nil
	case <-d.exited:
		return fmt.Errorf("pi exited: %v", d.exitErr)
	case <-ctx.Done():
		actx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		d.call(actx, map[string]any{"type": "abort"})
		cancel()
		return ctx.Err()
	}
}

func (d *piDriver) isRunning() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.running
}

func (d *piDriver) Steer(ctx context.Context, _ string, text string, files []string) error {
	if !d.isRunning() {
		return errNotRunning
	}
	rec := map[string]any{"type": "steer", "message": text}
	if imgs := piImages(files); len(imgs) > 0 {
		rec["images"] = imgs
	}
	_, err := d.call(ctx, rec)
	if err != nil && !d.isRunning() {
		return errNotRunning
	}
	return err
}

func (d *piDriver) Interrupt(ctx context.Context) error {
	if !d.isRunning() {
		return errNotRunning
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := d.call(ctx, map[string]any{"type": "abort"})
	return err
}

// Close asks Pi to shut down (stdin EOF), then insists.
func (d *piDriver) Close() error {
	d.stdin.Close()
	select {
	case <-d.exited:
	case <-time.After(15 * time.Second):
		d.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-d.exited:
		case <-time.After(5 * time.Second):
			d.cmd.Process.Kill()
		}
	}
	return nil // shutting down; the exit status doesn't matter
}

// piHeadlessEnv works around extensions that ask a question at startup:
// Pi 1.8 in RPC mode exits as soon as one does. exe.dev's extension asks
// whether to use the VM's LLM integrations until it's answered once, so
// unless it has been, turn its gateway off for this run (hub workers use
// the models in your dotfiles).
func piHeadlessEnv() []string {
	dir := os.Getenv("PI_CODING_AGENT_DIR")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".pi", "agent")
	}
	if _, err := os.Stat(filepath.Join(dir, "extensions", "exe-dev")); err != nil {
		return nil
	}
	if _, err := os.Stat(filepath.Join(dir, "exe-dev-llm-integration.json")); err == nil {
		return nil
	}
	return []string{"EXE_DEV_DISABLE_GATEWAY=1"}
}

// piImages loads image files as Pi image content blocks.
func piImages(files []string) []map[string]any {
	var out []map[string]any
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(f)))
		if !strings.HasPrefix(ct, "image/") {
			continue
		}
		out = append(out, map[string]any{"type": "image", "data": base64.StdEncoding.EncodeToString(b), "mimeType": ct})
	}
	return out
}
