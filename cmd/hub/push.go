package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"

	webpush "github.com/SherClockHolmes/webpush-go"
)

// Web Push: the hub sends notifications itself, so each one carries the
// thread to open. The service worker (web/sw.js) turns a tap into
// "#/t/<id>".

func init() { mime.AddExtensionType(".webmanifest", "application/manifest+json") }

type pushSub struct {
	ID       int64
	Endpoint string
	P256dh   string
	Auth     string
}

// pushPayload is what the service worker receives.
type pushPayload struct {
	Title    string `json:"title"`
	Body     string `json:"body"`
	ThreadID int64  `json:"threadId"`
	Tag      string `json:"tag"`
	URL      string `json:"url"`
	Asks     int    `json:"asks"` // unanswered questions, for the app badge
}

func (st *Store) setting(ctx context.Context, key string) (string, error) {
	var v string
	err := st.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (st *Store) setSetting(ctx context.Context, key, value string) error {
	_, err := st.db.ExecContext(ctx, `INSERT INTO settings(key, value) VALUES(?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

func (st *Store) AddPushSub(ctx context.Context, endpoint, p256dh, auth, ua string) error {
	_, err := st.db.ExecContext(ctx, `INSERT INTO push_subscriptions(endpoint, p256dh, auth, user_agent, created_at)
		VALUES(?, ?, ?, ?, ?)
		ON CONFLICT(endpoint) DO UPDATE SET p256dh = excluded.p256dh, auth = excluded.auth, user_agent = excluded.user_agent`,
		endpoint, p256dh, auth, ua, now())
	return err
}

func (st *Store) DeletePushSub(ctx context.Context, endpoint string) error {
	_, err := st.db.ExecContext(ctx, `DELETE FROM push_subscriptions WHERE endpoint = ?`, endpoint)
	return err
}

func (st *Store) PushSubs(ctx context.Context) ([]pushSub, error) {
	rows, err := st.db.QueryContext(ctx, `SELECT id, endpoint, p256dh, auth FROM push_subscriptions ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pushSub
	for rows.Next() {
		var p pushSub
		if err := rows.Scan(&p.ID, &p.Endpoint, &p.P256dh, &p.Auth); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (st *Store) MarkPushOK(ctx context.Context, id int64) {
	st.db.ExecContext(ctx, `UPDATE push_subscriptions SET last_ok_at = ? WHERE id = ?`, now(), id)
}

// OpenAsks counts questions nobody has answered yet, across all threads.
func (st *Store) OpenAsks(ctx context.Context) int {
	var n int
	st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages q WHERE q.kind = 'ask'
		AND NOT EXISTS (SELECT 1 FROM messages r WHERE r.reply_to = q.id)`).Scan(&n)
	return n
}

var vapidMu sync.Mutex

// vapidKeys returns the hub's VAPID keypair, making one on first use. The
// keys live in the database: changing them would orphan every subscription.
func (s *Server) vapidKeys(ctx context.Context) (priv, pub string, err error) {
	vapidMu.Lock()
	defer vapidMu.Unlock()
	priv, _ = s.store.setting(ctx, "vapid_private")
	pub, _ = s.store.setting(ctx, "vapid_public")
	if priv != "" && pub != "" {
		return priv, pub, nil
	}
	if priv, pub, err = webpush.GenerateVAPIDKeys(); err != nil {
		return "", "", err
	}
	if err = s.store.setSetting(ctx, "vapid_private", priv); err != nil {
		return "", "", err
	}
	if err = s.store.setSetting(ctx, "vapid_public", pub); err != nil {
		return "", "", err
	}
	return priv, pub, nil
}

func (s *Server) vapidSubject() string {
	if strings.HasPrefix(s.publicURL, "https://") {
		return s.publicURL
	}
	return "https://example.com"
}

// pushAll sends one notification to every subscription and returns how many
// the push services accepted. Subscriptions they report as gone are deleted.
func (s *Server) pushAll(ctx context.Context, p pushPayload) int {
	subs, err := s.store.PushSubs(ctx)
	if err != nil || len(subs) == 0 {
		return 0
	}
	priv, pub, err := s.vapidKeys(ctx)
	if err != nil {
		log.Printf("push: vapid keys: %v", err)
		return 0
	}
	p.Asks = s.store.OpenAsks(ctx)
	msg, _ := json.Marshal(p)
	ok := 0
	for _, sub := range subs {
		resp, err := webpush.SendNotificationWithContext(ctx, msg, &webpush.Subscription{
			Endpoint: sub.Endpoint,
			Keys:     webpush.Keys{P256dh: sub.P256dh, Auth: sub.Auth},
		}, &webpush.Options{
			HTTPClient:      s.http,
			Subscriber:      s.vapidSubject(),
			VAPIDPublicKey:  pub,
			VAPIDPrivateKey: priv,
			TTL:             24 * 60 * 60,
			Urgency:         webpush.UrgencyHigh,
		})
		if err != nil {
			log.Printf("push: %v", err)
			continue
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		resp.Body.Close()
		switch {
		case resp.StatusCode < 300:
			ok++
			s.store.MarkPushOK(ctx, sub.ID)
		case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
			s.store.DeletePushSub(ctx, sub.Endpoint)
		default:
			log.Printf("push: %s: %s", resp.Status, b)
		}
	}
	return ok
}

func (s *Server) pushKey(w http.ResponseWriter, r *http.Request) {
	_, pub, err := s.vapidKeys(r.Context())
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"publicKey": pub})
}

// pushSubIn is a browser's PushSubscription.toJSON(), which also carries
// expirationTime (null in practice); we accept and ignore it.
type pushSubIn struct {
	Endpoint       string `json:"endpoint"`
	ExpirationTime *int64 `json:"expirationTime"`
	Keys           struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

func (s *Server) pushSubscribe(w http.ResponseWriter, r *http.Request) {
	if callerVM(r) != "" {
		httpError(w, http.StatusForbidden, "push subscriptions are for the web UI")
		return
	}
	var in pushSubIn
	if !readJSON(w, r, &in) {
		return
	}
	if !strings.HasPrefix(in.Endpoint, "https://") || in.Keys.P256dh == "" || in.Keys.Auth == "" {
		httpError(w, http.StatusBadRequest, "need an https endpoint and keys.p256dh / keys.auth")
		return
	}
	if err := s.store.AddPushSub(r.Context(), in.Endpoint, in.Keys.P256dh, in.Keys.Auth, r.UserAgent()); err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) pushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	var in pushSubIn
	if !readJSON(w, r, &in) {
		return
	}
	if err := s.store.DeletePushSub(r.Context(), in.Endpoint); err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// pushTest sends a test notification to every device; it opens a thread
// if one is given (?thread=ID) so the deep link can be tried end to end.
func (s *Server) pushTest(w http.ResponseWriter, r *http.Request) {
	if callerVM(r) != "" {
		httpError(w, http.StatusForbidden, "the test button is for the web UI")
		return
	}
	var id int64
	if v := r.URL.Query().Get("thread"); v != "" {
		id, _ = strconv.ParseInt(v, 10, 64)
	}
	p := pushPayload{Title: "🛰️ hub test", Body: "If you can read this, push works. Tap to open the thread.", ThreadID: id, Tag: "test"}
	p.URL = pushURL(id)
	n := s.pushAll(r.Context(), p)
	writeJSON(w, http.StatusOK, map[string]any{"sent": n})
}

func pushURL(threadID int64) string {
	if threadID <= 0 {
		return "/"
	}
	return fmt.Sprintf("/#/t/%d", threadID)
}
