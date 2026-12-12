package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"strings"
	"time"
)

// sourceRepo is where this binary's commits live, for links back to them.
// Override with -ldflags "-X main.sourceRepo=https://github.com/owner/repo".
var sourceRepo = "https://github.com/samchristensen/agent-runner"

var startedAt = time.Now()

// BuildInfo says which commit this binary was built from. The commit comes
// from the VCS stamp Go embeds when it builds inside a git checkout (as
// deploy.sh and autodeploy.sh do), so it's the full SHA and can't be wrong.
type BuildInfo struct {
	Version    string `json:"version"`               // as in /healthz: git describe, e.g. 9a89aed
	Commit     string `json:"commit,omitempty"`      // full SHA
	CommitTime string `json:"commit_time,omitempty"` // RFC 3339, committer time
	Dirty      bool   `json:"dirty"`                 // built with uncommitted changes
	URL        string `json:"url,omitempty"`         // the commit on GitHub
	StartedAt  string `json:"started_at"`            // when this process started (≈ deployed at)
}

var build = readBuildInfo()

func readBuildInfo() BuildInfo {
	b := BuildInfo{Version: version, StartedAt: startedAt.UTC().Format(time.RFC3339)}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				b.Commit = s.Value
			case "vcs.time":
				b.CommitTime = s.Value
			case "vcs.modified":
				b.Dirty = s.Value == "true"
			}
		}
	}
	if b.Commit != "" {
		b.URL = strings.TrimRight(sourceRepo, "/") + "/commit/" + b.Commit
		if b.Version == "dev" { // built without -X main.version
			b.Version = b.Commit[:min(7, len(b.Commit))]
			if b.Dirty {
				b.Version += "-dirty"
			}
		}
	}
	return b
}

// String is the one-line form `hub version -v` prints.
func (b BuildInfo) String() string {
	s := "hub " + b.Version
	if b.Commit != "" {
		s += fmt.Sprintf(" (commit %s", b.Commit)
		if b.CommitTime != "" {
			s += ", " + b.CommitTime
		}
		if b.Dirty {
			s += ", with uncommitted changes"
		}
		s += ")"
	}
	return s
}

// printVersion prints this binary's build, then the build the hub at
// $HUB_URL is running, if it can be reached.
func printVersion() error {
	fmt.Println("client:", build)
	c := newClient(false)
	out, err := c.do("GET", "/api/version", nil, 5*time.Second)
	if err != nil {
		// Older hubs have no /api/version, but /healthz says "ok <version>".
		if resp, herr := c.send(context.Background(), "GET", "/healthz", nil, "", 5*time.Second); herr == nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
			resp.Body.Close()
			if v, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "ok"); ok && resp.StatusCode == 200 {
				fmt.Printf("server: hub %s at %s (no commit details: it predates /api/version)\n", strings.TrimSpace(v), c.base)
				return nil
			}
		}
		fmt.Printf("server: %v\n", err)
		return nil
	}
	server := BuildInfo{Version: str(out["version"]), Commit: str(out["commit"]),
		CommitTime: str(out["commit_time"]), Dirty: out["dirty"] == true}
	fmt.Printf("server: %s at %s, up since %s\n", server, c.base, str(out["started_at"]))
	if u := str(out["url"]); u != "" {
		fmt.Println("        " + u)
	}
	return nil
}

func (s *Server) versionInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, build)
}
