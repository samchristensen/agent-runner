package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The agent is OpenCode, driven entirely through its background service's
// HTTP API. The service owns the session and runs the agent; `hub agent`
// is only a client, so either can restart without losing the other:
//
//	session    POST /api/session {id, title, location, model}   idempotent by id
//	turn       POST /api/session/{id}/prompt {id, text, files}   idempotent by id
//	steer      the same, while the agent runs: it sees the message before
//	           its next model call
//	interrupt  POST /api/session/{id}/interrupt?resume=false
//	progress   GET /api/session/active, /inbox, /message
//
// Crash recovery: OpenCode keeps the conversation on disk but doesn't resume
// a turn its service died in. The session is then left unfinished (its newest
// message isn't an "idle" marker) with nothing running, which sessionState
// reports as stateUnfinished; `hub agent` answers with a prompt asking the
// agent to check its work and carry on. OpenCode marks the cut-off step
// "interrupted" when that next turn starts.
//
// On worker VMs the service runs as its own systemd unit (hub-opencode,
// restarted if it dies), started before `hub agent` (see agentUnit), and is
// found through the registration file it writes.

type sessionState int

const (
	stateNew        sessionState = iota // nothing has been said yet
	stateIdle                           // the last turn ended
	stateRunning                        // the agent is working
	stateUnfinished                     // a turn started but nothing is running it
)

func (s sessionState) String() string {
	return [...]string{"new", "idle", "running", "unfinished"}[s]
}

// errCrashed: the service lost the turn (it restarted, or nothing is running
// a turn that didn't end).
var errCrashed = errors.New("the agent's turn was cut off")

// Wait's timings, variables for tests.
var (
	pollEvery = time.Second
	// how long a turn may be neither running nor ended before it counts as
	// cut off
	stallTimeout = 20 * time.Second
)

type opencodeDriver struct {
	oc      *ocClient
	session string
	model   string
	title   string
	dir     string
	log     io.Writer
	// newest message already printed to the log
	mu      sync.Mutex
	printed string
}

func openOpenCode(ctx context.Context, o driverOpts) (*opencodeDriver, error) {
	dir, _ := os.Getwd()
	d := &opencodeDriver{oc: newOCClient(), session: o.session, model: o.model, title: o.title, dir: dir, log: o.log}
	if d.log == nil {
		d.log = io.Discard
	}
	body := map[string]any{"id": d.session, "location": map[string]string{"directory": dir}}
	if d.title != "" {
		body["title"] = d.title
	}
	ref := modelRef(d.model)
	if ref != nil {
		body["model"] = ref
	}
	var out struct {
		Data struct {
			Model map[string]any `json:"model"`
		} `json:"data"`
	}
	// The service may still be starting (or restarting): keep trying.
	for attempt := 0; ; attempt++ {
		err := d.oc.call(ctx, "POST", "/api/session", body, &out)
		if err == nil {
			break
		}
		if attempt == 0 {
			d.oc.ensureService(ctx)
		}
		if attempt >= 30 || ctx.Err() != nil {
			return nil, err
		}
		logf("opencode: %v (retrying)", err)
		sleep(ctx, 2*time.Second)
	}
	// An existing session keeps its model unless a different one is asked for.
	if ref != nil && (str(out.Data.Model["providerID"]) != ref["providerID"] || str(out.Data.Model["id"]) != ref["id"]) {
		if err := d.oc.call(ctx, "POST", d.path("/model"), map[string]any{"model": ref}, nil); err != nil {
			logf("opencode: switching the model to %s: %v", d.model, err)
		}
	}
	return d, nil
}

func (d *opencodeDriver) path(p string) string { return "/api/session/" + d.session + p }

// modelRef parses "provider/model#variant".
func modelRef(m string) map[string]string {
	provider, id, ok := strings.Cut(m, "/")
	if !ok || provider == "" || id == "" {
		return nil
	}
	ref := map[string]string{"providerID": provider, "id": id}
	if id, variant, ok := strings.Cut(id, "#"); ok {
		ref["id"], ref["variant"] = id, variant
	}
	return ref
}

// Send queues a prompt and starts the agent (or, if it's already working,
// hands the prompt to it before its next model call). Sending the same id
// again is a no-op, so a restarted listener can safely resend.
func (d *opencodeDriver) Send(ctx context.Context, id, text string, files []string) error {
	body := map[string]any{"id": id, "text": text, "delivery": "steer", "resume": true}
	if len(files) > 0 {
		var fs []map[string]string
		for _, f := range files {
			fs = append(fs, map[string]string{"uri": "file://" + f})
		}
		body["files"] = fs
	}
	return d.oc.call(ctx, "POST", d.path("/prompt"), body, nil)
}

// Steer is Send: a message for a running agent arrives before its next model
// call, and one that arrives just as the turn ends starts a new turn.
func (d *opencodeDriver) Steer(ctx context.Context, id, text string, files []string) error {
	return d.Send(ctx, id, text, files)
}

func (d *opencodeDriver) Interrupt(ctx context.Context) error {
	var out struct {
		Interrupted bool `json:"interrupted"`
	}
	if err := d.oc.call(ctx, "POST", d.path("/interrupt?resume=false"), nil, &out); err != nil {
		return err
	}
	if !out.Interrupted {
		return errNotRunning
	}
	return nil
}

type turnState struct {
	state   sessionState
	outcome string // of the last turn, when idle: succeeded | failed | interrupted
	err     string // why it failed
}

// State reports where the session stands.
func (d *opencodeDriver) State(ctx context.Context) (turnState, error) {
	var active struct {
		Data map[string]any `json:"data"`
	}
	if err := d.oc.call(ctx, "GET", "/api/session/active", nil, &active); err != nil {
		return turnState{}, err
	}
	if _, ok := active.Data[d.session]; ok {
		return turnState{state: stateRunning}, nil
	}
	var inbox struct {
		Data []struct {
			Type string `json:"type"`
		} `json:"data"`
	}
	if err := d.oc.call(ctx, "GET", d.path("/inbox"), nil, &inbox); err != nil {
		return turnState{}, err
	}
	for _, it := range inbox.Data {
		if it.Type == "user" || it.Type == "synthetic" {
			return turnState{state: stateUnfinished}, nil // waiting for a turn to deliver it
		}
	}
	msgs, err := d.messages(ctx, 30)
	if err != nil {
		return turnState{}, err
	}
	return classify(msgs), nil
}

type ocMessage struct {
	ID      string                    `json:"id"`
	Type    string                    `json:"type"`
	Outcome string                    `json:"outcome"`
	Text    string                    `json:"text"`
	Error   *struct{ Message string } `json:"error"`
	Content []map[string]any          `json:"content"`
}

// classify reads a session's newest-first messages: a turn ends with an
// "idle" marker, so a conversation whose newest turn message is anything
// else was cut off. Bookkeeping (model or agent switches) doesn't count.
func classify(newestFirst []ocMessage) turnState {
	for _, m := range newestFirst {
		switch m.Type {
		case "idle":
			ts := turnState{state: stateIdle, outcome: m.Outcome}
			if m.Error != nil {
				ts.err = m.Error.Message
			}
			return ts
		case "user", "synthetic", "assistant", "shell", "skill":
			return turnState{state: stateUnfinished}
		}
	}
	return turnState{state: stateNew}
}

func (d *opencodeDriver) messages(ctx context.Context, limit int) ([]ocMessage, error) {
	var out struct {
		Data []ocMessage `json:"data"`
	}
	err := d.oc.call(ctx, "GET", d.path(fmt.Sprintf("/message?limit=%d", limit)), nil, &out)
	return out.Data, err
}

// Wait blocks until the agent has finished: nothing running, nothing waiting
// to be delivered. Meanwhile it approves permission requests (nobody is
// there to answer them; workers are disposable VMs) and declines forms (the
// agent asks the human through the hub instead). It returns the failed
// turn's error, or errCrashed if the turn was cut off.
func (d *opencodeDriver) Wait(ctx context.Context) error {
	pid := d.oc.pid(ctx)
	var stalled time.Time // when the turn was last seen neither running nor ended
	var unreachable time.Time
	for {
		if !sleep(ctx, pollEvery) {
			return ctx.Err()
		}
		ts, err := d.State(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if unreachable.IsZero() {
				unreachable = time.Now()
				logf("opencode: %v (retrying)", err)
			}
			// The service restarts itself (systemd); the turn is lost if it
			// did, which the next successful check notices.
			continue
		}
		unreachable = time.Time{}
		switch ts.state {
		case stateRunning:
			stalled = time.Time{}
			d.answerDialogs(ctx)
		case stateIdle:
			d.printTranscript(ctx)
			switch ts.outcome {
			case "failed":
				if ts.err == "" {
					ts.err = "the turn failed"
				}
				return errors.New(ts.err)
			}
			return nil
		case stateNew, stateUnfinished:
			// Just sent, and the agent hasn't picked it up yet; or the
			// service lost the turn.
			if p := d.oc.pid(ctx); p != 0 && pid != 0 && p != pid {
				d.printTranscript(ctx)
				return errCrashed
			}
			if stalled.IsZero() {
				stalled = time.Now()
			} else if time.Since(stalled) > stallTimeout {
				d.printTranscript(ctx)
				return errCrashed
			}
		}
	}
}

func (d *opencodeDriver) answerDialogs(ctx context.Context) {
	var perms struct {
		Data []struct {
			ID        string   `json:"id"`
			Action    string   `json:"action"`
			Resources []string `json:"resources"`
		} `json:"data"`
	}
	if d.oc.call(ctx, "GET", d.path("/permission"), nil, &perms) == nil {
		for _, p := range perms.Data {
			fmt.Fprintf(d.log, "[opencode] approving %s %s\n", p.Action, firstLine(strings.Join(p.Resources, " "), 120))
			if err := d.oc.call(ctx, "POST", d.path("/permission/"+p.ID+"/reply"), map[string]any{"decision": "once"}, nil); err != nil {
				logf("opencode: approving permission %s: %v", p.ID, err)
			}
		}
	}
	var forms struct {
		Data []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"data"`
	}
	if d.oc.call(ctx, "GET", d.path("/form"), nil, &forms) == nil {
		for _, f := range forms.Data {
			fmt.Fprintf(d.log, "[opencode] declining form %q: nobody can answer it here\n", firstLine(f.Title, 100))
			msg := url.QueryEscape("Nobody can answer this here. Ask the human through the hub instead: hub ask (with --choice for options), then hub wait.")
			if err := d.oc.call(ctx, "DELETE", d.path("/form/"+f.ID+"?message="+msg), nil, nil); err != nil {
				logf("opencode: declining form %s: %v", f.ID, err)
			}
		}
	}
}

// printTranscript writes what the agent said and did since the last call to
// the log (~/agent.log on workers).
func (d *opencodeDriver) printTranscript(ctx context.Context) {
	msgs, err := d.messages(ctx, 100)
	if err != nil || len(msgs) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var fresh []ocMessage
	for _, m := range msgs {
		if m.ID == d.printed {
			break
		}
		fresh = append(fresh, m)
	}
	d.printed = msgs[0].ID
	for i := len(fresh) - 1; i >= 0; i-- {
		m := fresh[i]
		switch m.Type {
		case "user", "synthetic":
			fmt.Fprintf(d.log, "[opencode] > %s\n", firstLine(m.Text, 160))
		case "assistant":
			for _, c := range m.Content {
				switch str(c["type"]) {
				case "text":
					if t := strings.TrimSpace(str(c["text"])); t != "" {
						fmt.Fprintf(d.log, "[opencode] %s\n", t)
					}
				case "tool":
					in := ""
					if st, ok := c["state"].(map[string]any); ok {
						var b strings.Builder
						enc := json.NewEncoder(&b)
						enc.SetEscapeHTML(false)
						enc.Encode(st["input"])
						in = strings.TrimSpace(b.String())
						if str(st["status"]) == "error" {
							in += " ✗"
						}
					}
					fmt.Fprintf(d.log, "[opencode] → %s %s\n", str(c["name"]), firstLine(in, 160))
				}
			}
			if m.Error != nil {
				fmt.Fprintf(d.log, "[opencode] error: %s\n", m.Error.Message)
			}
		case "idle":
			fmt.Fprintf(d.log, "[opencode] turn %s\n", m.Outcome)
		}
	}
}

// ---------- the service's HTTP API ----------

// ocClient finds OpenCode's background service through the registration
// file it writes ($XDG_STATE_HOME/opencode/service.json: URL and password),
// or HUB_OPENCODE_URL and HUB_OPENCODE_PASSWORD.
type ocClient struct {
	http *http.Client
	// managed: a supervisor (systemd on workers) runs the service, so a
	// missing service is waited for, never started from here.
	managed bool
}

func newOCClient() *ocClient {
	return &ocClient{http: &http.Client{Timeout: 30 * time.Second}, managed: os.Getenv("HUB_OPENCODE_MANAGED") != ""}
}

func (c *ocClient) endpoint() (base, password string, err error) {
	if u := os.Getenv("HUB_OPENCODE_URL"); u != "" {
		return strings.TrimRight(u, "/"), os.Getenv("HUB_OPENCODE_PASSWORD"), nil
	}
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".local", "state")
	}
	b, err := os.ReadFile(filepath.Join(dir, "opencode", "service.json"))
	if err != nil {
		return "", "", fmt.Errorf("opencode service not running (%w)", err)
	}
	var reg struct {
		URL      string `json:"url"`
		Password string `json:"password"`
	}
	if err := json.Unmarshal(b, &reg); err != nil || reg.URL == "" {
		return "", "", fmt.Errorf("opencode service registration unreadable: %v", err)
	}
	return strings.TrimRight(reg.URL, "/"), reg.Password, nil
}

func (c *ocClient) call(ctx context.Context, method, path string, in, out any) error {
	base, pw, err := c.endpoint()
	if err != nil {
		return err
	}
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if pw != "" {
		req.SetBasicAuth("opencode", pw)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("opencode %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("opencode %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(raw[:min(len(raw), 300)])))
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("opencode %s %s: %w", method, path, err)
		}
	}
	return nil
}

// pid identifies the service process, to notice it restarting. 0 if unknown.
func (c *ocClient) pid(ctx context.Context) int {
	var info struct {
		PID int `json:"pid"`
	}
	if c.call(ctx, "GET", "/api/info", nil, &info) != nil {
		return 0
	}
	return info.PID
}

// ensureService starts the background service when nothing supervises it
// (running `hub agent` on your own machine).
func (c *ocClient) ensureService(ctx context.Context) {
	if c.managed || os.Getenv("HUB_OPENCODE_URL") != "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "opencode", "service", "start").CombinedOutput(); err != nil {
		logf("opencode service start: %v: %s", err, strings.TrimSpace(lastLines(string(out), 3)))
	}
}
