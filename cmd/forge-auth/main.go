// forge-auth sits between exe.dev's HTTPS proxy and Forgejo (on localhost)
// and turns exe.dev's identity headers into a Forgejo login, so nobody and
// no VM ever holds a Forgejo password or token:
//
//   - X-ExeDev-Email equal to the owner's email (you, logged in to exe.dev
//     in a browser, or with an exe.dev VM token) -> the owner's Forgejo user
//   - X-Exedev-Source-Vm (a VM reaching Forgejo through the exe.dev peer
//     integration; exe.dev sets it and strips forgeries) -> a Forgejo user
//     named after the VM, created on first use with no access to anything
//   - anything else -> 401 / 403
//
// Web pages and git over HTTP use Forgejo's reverse-proxy authentication
// (X-WEBAUTH-USER). Forgejo's API doesn't accept that, so for /api/ the
// shim adds its own admin token plus "Sudo: <user>": the request runs with
// exactly that user's rights. The token never leaves this machine.
//
// Every credential a client sends (Authorization, Sudo, X-WEBAUTH-*) is
// dropped, so the exe.dev identity is the only one that counts. Browser
// API calls from other sites are refused (CSRF).
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

type shim struct {
	upstream   *url.URL
	ownerEmail string
	ownerUser  string
	adminToken string
	publicHost string // e.g. sam-forgejo.exe.xyz, for the CSRF origin check
	proxy      *httputil.ReverseProxy
	client     *http.Client

	mu    sync.Mutex
	known map[string]bool // users that exist in Forgejo
}

// identity says who a request is, from exe.dev's headers. ok=false means
// refuse; status is the HTTP status to refuse with.
type identity struct {
	user, email, fullName string
}

var vmNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

func (s *shim) identify(r *http.Request) (identity, int, string) {
	if vm := r.Header.Get("X-Exedev-Source-Vm"); vm != "" {
		vm = strings.ToLower(vm)
		if !vmNameRE.MatchString(vm) || vm == s.ownerUser {
			return identity{}, http.StatusForbidden, "unusable VM name"
		}
		return identity{user: vm, email: vm + "@vm.exe.xyz", fullName: "VM " + vm}, 0, ""
	}
	if email := r.Header.Get("X-ExeDev-Email"); email != "" {
		if !strings.EqualFold(email, s.ownerEmail) {
			return identity{}, http.StatusForbidden, "this Forgejo is private to its owner"
		}
		return identity{user: s.ownerUser, email: s.ownerEmail}, 0, ""
	}
	return identity{}, http.StatusUnauthorized, "reach Forgejo through exe.dev (log in, or use the peer integration from a VM)"
}

// crossSite reports a browser request made by another site's page.
func (s *shim) crossSite(r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return true
	}
	if o := r.Header.Get("Origin"); o != "" && o != "null" {
		u, err := url.Parse(o)
		return err != nil || u.Host != s.publicHost
	}
	return false
}

func (s *shim) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id, status, msg := s.identify(r)
	if status != 0 {
		http.Error(w, msg, status)
		return
	}
	api := strings.HasPrefix(r.URL.Path, "/api/")
	if api && r.Method != http.MethodGet && r.Method != http.MethodHead && s.crossSite(r) {
		http.Error(w, "cross-site API requests are refused", http.StatusForbidden)
		return
	}
	if err := s.ensureUser(r.Context(), id); err != nil {
		log.Printf("ensure user %s: %v", id.user, err)
		http.Error(w, "couldn't set up your Forgejo user", http.StatusBadGateway)
		return
	}
	for k := range r.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-webauth-") {
			r.Header.Del(k)
		}
	}
	r.Header.Del("Authorization")
	r.Header.Del("Sudo")
	r.Header.Set("X-WEBAUTH-USER", id.user)
	r.Header.Set("X-WEBAUTH-EMAIL", id.email)
	if api {
		r.Header.Set("Authorization", "token "+s.adminToken)
		if id.user != adminUser {
			r.Header.Set("Sudo", id.user)
		}
	}
	s.proxy.ServeHTTP(w, r)
}

const adminUser = "forge-auth"

// ensureUser creates the Forgejo user the first time we see it, so API
// calls (which can't auto-register) work from the first request.
func (s *shim) ensureUser(ctx context.Context, id identity) error {
	s.mu.Lock()
	ok := s.known[id.user]
	s.mu.Unlock()
	if ok {
		return nil
	}
	code, _, err := s.api(ctx, "GET", "/api/v1/users/"+url.PathEscape(id.user), nil)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound {
		pw := make([]byte, 24)
		rand.Read(pw)
		code, body, err := s.api(ctx, "POST", "/api/v1/admin/users", map[string]any{
			"username": id.user, "email": id.email, "full_name": id.fullName,
			"password": hex.EncodeToString(pw), "must_change_password": false,
			"visibility": "private",
		})
		if err != nil {
			return err
		}
		if code != http.StatusCreated && code != http.StatusUnprocessableEntity { // 422: created meanwhile
			return fmt.Errorf("create user: HTTP %d %s", code, body)
		}
		log.Printf("created Forgejo user %s", id.user)
	} else if code != http.StatusOK {
		return fmt.Errorf("look up user: HTTP %d", code)
	}
	s.mu.Lock()
	s.known[id.user] = true
	s.mu.Unlock()
	return nil
}

func (s *shim) api(ctx context.Context, method, path string, in any) (int, string, error) {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.upstream.String()+path, body)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "token "+s.adminToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, string(b), nil
}

func newShim(upstream, ownerEmail, ownerUser, adminToken, publicHost string) (*shim, error) {
	u, err := url.Parse(upstream)
	if err != nil {
		return nil, err
	}
	s := &shim{upstream: u, ownerEmail: ownerEmail, ownerUser: ownerUser, adminToken: adminToken,
		publicHost: publicHost, client: &http.Client{Timeout: 20 * time.Second}, known: map[string]bool{}}
	s.proxy = httputil.NewSingleHostReverseProxy(u)
	s.proxy.FlushInterval = -1 // stream git packs
	return s, nil
}

func main() {
	addr := flag.String("addr", ":8000", "listen address (the port exe.dev proxies)")
	upstream := flag.String("upstream", "http://127.0.0.1:3000", "Forgejo")
	flag.Parse()
	tok, err := os.ReadFile(env("FORGE_AUTH_TOKEN_FILE", "/etc/forge-auth/token"))
	if err != nil {
		log.Fatal(err)
	}
	s, err := newShim(*upstream, mustEnv("FORGE_OWNER_EMAIL"), env("FORGE_OWNER_USER", "sam"),
		strings.TrimSpace(string(tok)), mustEnv("FORGE_PUBLIC_HOST"))
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("forge-auth on %s -> %s", *addr, *upstream)
	srv := &http.Server{Addr: *addr, Handler: s, ReadHeaderTimeout: 30 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func mustEnv(k string) string {
	v := os.Getenv(k)
	if v == "" {
		log.Fatalf("%s is required", k)
	}
	return v
}
