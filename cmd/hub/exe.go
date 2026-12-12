package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// exeClient runs exe.dev lobby commands over the HTTPS API
// (https://exe.dev/docs/https-api). The hub's token is limited to its own
// worker VMs (ssh-key generate-api-key --tag=hub-worker), so it can't touch
// anything else on the account.
type exeClient struct {
	token string
	http  *http.Client
}

// run executes a lobby command such as "new --json" and returns its output.
func (e *exeClient) run(ctx context.Context, cmd string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", "https://exe.dev/exec", strings.NewReader(cmd))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, err := e.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("exe.dev %q: %s: %s", firstWord(cmd), resp.Status, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// ssh runs a bash script on a VM and returns its combined output and exit
// code. The script travels base64-encoded, so it survives both the lobby's
// and the VM's shell parsing untouched.
func (e *exeClient) ssh(ctx context.Context, vm, script string) (string, int, error) {
	b64 := base64.StdEncoding.EncodeToString([]byte(script))
	req, err := http.NewRequestWithContext(ctx, "POST", "https://exe.dev/exec",
		strings.NewReader(fmt.Sprintf("ssh %s \"echo %s | base64 -d | bash\"", vm, b64)))
	if err != nil {
		return "", -1, err
	}
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("Accept", "application/x-ndjson")
	resp, err := e.http.Do(req)
	if err != nil {
		return "", -1, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", -1, fmt.Errorf("exe.dev ssh %s: %s: %s", vm, resp.Status, strings.TrimSpace(string(b)))
	}
	var out bytes.Buffer
	code := -1
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue // keep-alive
		}
		var ev struct {
			Stdout   string `json:"stdout"`
			Stderr   string `json:"stderr"`
			ExitCode *int   `json:"exit_code"`
			Error    string `json:"error"`
		}
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		for _, s := range []string{ev.Stdout, ev.Stderr} {
			if s != "" {
				b, _ := base64.StdEncoding.DecodeString(s)
				if out.Len() < 1<<20 {
					out.Write(b)
				}
			}
		}
		if ev.ExitCode != nil {
			code = *ev.ExitCode
		}
		if ev.Error != "" {
			return out.String(), -1, fmt.Errorf("exe.dev ssh %s: %s", vm, ev.Error)
		}
	}
	if err := sc.Err(); err != nil {
		return out.String(), -1, err
	}
	if code == -1 {
		return out.String(), -1, fmt.Errorf("exe.dev ssh %s: no exit status (cut off)", vm)
	}
	return out.String(), code, nil
}

func firstWord(s string) string { w, _, _ := strings.Cut(s, " "); return w }

func newExeClient(token string) *exeClient {
	// No overall timeout: `new` can take minutes and ssh streams; callers
	// pass contexts with deadlines.
	return &exeClient{token: token, http: &http.Client{Transport: &http.Transport{
		ResponseHeaderTimeout: 10 * time.Minute,
	}}}
}
