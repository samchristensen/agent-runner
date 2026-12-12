// Command hub is a small communication hub for you and your coding agents.
//
// `hub serve` runs the server (web UI + JSON API). Every other subcommand is
// a client that agents (or you) run from a shell; see `hub help`.
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var version = "dev"

const usage = `hub — a message hub for you and your coding agents

STARTING TASKS (the hub creates a worker VM per task)
  hub run [--repo owner/name] [--model M] [--title T] TASK...|-
                                  start a task; OpenCode works on it in a fresh VM and
                                  reports in its own thread. Workers pause after a quiet
                                  spell, wake when you reply, and are deleted later.

RUNNING AN AGENT (on a worker VM)
  hub agent [--harness opencode] [--model M] [--title T] PROMPT...|-
                                  start the agent on a task in a new thread, then keep
                                  listening: when its turn ends, your next message in
                                  the hub resumes the same session
  hub agent --resume -t ID [--session S]
                                  just listen on an existing thread (S: the agent's
                                  session to resume; default ses_hubthread<ID>)

AGENT COMMANDS (run inside your working directory)
  hub join --agent NAME [--kind KIND] [TITLE...]   start a thread for this task
                                  (reuses this directory's active thread; --new forces one)
  hub say TEXT...                 post a progress update
  hub ask TEXT...                 ask the human a question (prints its id, returns at once)
  hub wait [QUESTION_ID]          wait for the answer (or any new message if no id)
         [--timeout 90s]          exits 3 if nothing arrived; just run it again
  hub inbox                       print new messages from the human, if any
  hub link URL [LABEL...]         attach a link (preview, dashboard, log, ...)
  hub pr URL [LABEL...]           attach a pull request
  hub status running|waiting|idle|done|failed [SUMMARY...]
  hub done [SUMMARY...]           mark the thread done
  hub fail [SUMMARY...]           mark the thread failed

HUMAN / GENERAL COMMANDS
  hub threads [--status S] [--limit N]   list threads (S may be comma-separated)
  hub show [THREAD_ID]                   print a thread and its messages
  hub reply MESSAGE_ID TEXT...           answer a question as the human
  hub tell THREAD_ID TEXT...             send a message to an agent as the human
  hub skill [install]                    print the agent skill, or install it for OpenCode,
                                         Claude Code, Codex (~/.agents) and Pi
  hub serve [--addr :8000] [--db PATH] [--public-url URL] [--notify-url URL|off]
  hub version

TEXT may be "-" to read it from stdin. Every agent command also prints any
new human messages, so check its output.

THREAD SELECTION
  -t/--thread ID, else $HUB_THREAD, else the thread "hub join" saved for this
  directory (the git root if inside a repo), else this VM's one active thread.
  An agent on an exe.dev VM can only use threads started from that VM.

ENVIRONMENT
  HUB_URL     hub address. Default: the contents of ~/.config/hub/url, else
              http://127.0.0.1:8000. From an exe.dev VM: https://hub.int.exe.xyz
  HUB_TOKEN   exe.dev VM token, if reaching the hub's https://<vm>.exe.xyz URL
  HUB_AGENT   default --agent for join
  HUB_THREAD  thread id to use
  --json      print raw JSON responses
`

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	args := os.Args[1:]
	if len(args) == 0 {
		fmt.Print(usage)
		os.Exit(2)
	}
	cmd, rest := args[0], args[1:]
	var err error
	switch cmd {
	case "serve":
		err = serve(rest)
	case "help", "-h", "--help":
		fmt.Print(usage)
	case "version", "--version":
		fmt.Println("hub", version)
	default:
		err = runClient(cmd, rest)
	}
	if err != nil {
		var ec exitCode
		if asExit(err, &ec) {
			os.Exit(int(ec))
		}
		fmt.Fprintln(os.Stderr, "hub:", err)
		os.Exit(1)
	}
}

func serve(args []string) error {
	home, _ := os.UserHomeDir()
	o, err := parseArgs(args, map[string]string{"addr": "", "db": "", "public-url": "", "notify-url": ""}, nil, false)
	if err != nil {
		return err
	}
	addr := o.get("addr", env("HUB_ADDR", ":8000"))
	dbPath := o.get("db", env("HUB_DB", filepath.Join(home, ".local/share/hub/hub.db")))
	notify := o.get("notify-url", env("HUB_NOTIFY_URL", "https://notify.int.exe.xyz/"))
	if notify == "off" {
		notify = ""
	}
	store, err := OpenStore(dbPath)
	if err != nil {
		return err
	}
	s := &Server{
		store:     store,
		broker:    &Broker{},
		publicURL: o.get("public-url", os.Getenv("HUB_PUBLIC_URL")),
		notifyURL: notify,
		http:      &http.Client{Timeout: 15 * time.Second},
	}
	if s.launcher, err = loadLauncher(); err != nil {
		return err
	}
	if s.launcher != nil {
		log.Printf("launcher on: repos %v, pause after %s, delete after %s", s.launcher.repoList(), s.launcher.pauseAfter, s.launcher.deleteAfter)
		go s.reaper(context.Background())
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No write timeout: SSE and long polls stay open by design.
	}
	log.Printf("hub %s listening on %s (db %s)", version, addr, dbPath)
	return srv.ListenAndServe()
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// parsedArgs is the result of a small, forgiving flag parser: flags may come
// before or after positional arguments (agents write both), and "--" ends
// flag parsing.
type parsedArgs struct {
	vals  map[string]string
	bools map[string]bool
	args  []string
}

func (p parsedArgs) get(k, def string) string {
	if v, ok := p.vals[k]; ok {
		return v
	}
	return def
}

// valued maps flag name -> short alias ("" for none); boolean lists flags
// that take no value. With lenient, unknown dash-words are kept as text.
func parseArgs(in []string, valued map[string]string, boolean []string, lenient bool) (parsedArgs, error) {
	p := parsedArgs{vals: map[string]string{}, bools: map[string]bool{}}
	short := map[string]string{}
	for name, s := range valued {
		if s != "" {
			short[s] = name
		}
	}
	isBool := map[string]bool{}
	for _, b := range boolean {
		isBool[b] = true
	}
	for i := 0; i < len(in); i++ {
		a := in[i]
		if a == "--" {
			p.args = append(p.args, in[i+1:]...)
			break
		}
		if a == "-" || !strings.HasPrefix(a, "-") {
			p.args = append(p.args, a)
			continue
		}
		name := strings.TrimLeft(a, "-")
		val, hasVal := "", false
		if k, v, ok := strings.Cut(name, "="); ok {
			name, val, hasVal = k, v, true
		}
		if long, ok := short[name]; ok && !strings.HasPrefix(a, "--") {
			name = long
		}
		switch {
		case isBool[name]:
			p.bools[name] = !hasVal || val == "true" || val == "1"
		case hasKey(valued, name):
			if !hasVal {
				if i+1 >= len(in) {
					return p, fmt.Errorf("flag --%s needs a value", name)
				}
				i++
				val = in[i]
			}
			p.vals[name] = val
		case lenient:
			// Message text such as "-1 test fails" or "--- notes" isn't a flag.
			p.args = append(p.args, a)
		default:
			return p, fmt.Errorf("unknown flag %s (see hub help)", a)
		}
	}
	return p, nil
}

func hasKey(m map[string]string, k string) bool { _, ok := m[k]; return ok }
