package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Thread statuses. "waiting" is set automatically while an agent has an
// unanswered question; "idle" means the agent's turn ended and its listener
// (`hub agent`) resumes it when you send a message.
var validStatuses = map[string]bool{"running": true, "waiting": true, "idle": true, "done": true, "failed": true}

const schema = `
CREATE TABLE IF NOT EXISTS agents (
  id           INTEGER PRIMARY KEY,
  name         TEXT NOT NULL UNIQUE,
  kind         TEXT NOT NULL DEFAULT '',
  host         TEXT NOT NULL DEFAULT '',
  source_vm    TEXT NOT NULL DEFAULT '',
  created_at   INTEGER NOT NULL,
  last_seen_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS threads (
  id           INTEGER PRIMARY KEY,
  agent_id     INTEGER NOT NULL REFERENCES agents(id),
  title        TEXT NOT NULL DEFAULT '',
  repo         TEXT NOT NULL DEFAULT '',
  branch       TEXT NOT NULL DEFAULT '',
  cwd          TEXT NOT NULL DEFAULT '',
  status       TEXT NOT NULL DEFAULT 'running',
  summary      TEXT NOT NULL DEFAULT '',
  agent_cursor INTEGER NOT NULL DEFAULT 0, -- last human message the agent has seen
  created_at   INTEGER NOT NULL,
  updated_at   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS threads_updated ON threads(updated_at DESC);
CREATE TABLE IF NOT EXISTS messages (
  id         INTEGER PRIMARY KEY,
  thread_id  INTEGER NOT NULL REFERENCES threads(id),
  author     TEXT NOT NULL, -- human | agent | system
  kind       TEXT NOT NULL, -- say | ask | status | artifact
  body       TEXT NOT NULL,
  reply_to   INTEGER REFERENCES messages(id),
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS messages_thread ON messages(thread_id, id);
CREATE INDEX IF NOT EXISTS messages_reply ON messages(reply_to);
CREATE TABLE IF NOT EXISTS artifacts (
  id         INTEGER PRIMARY KEY,
  thread_id  INTEGER NOT NULL REFERENCES threads(id),
  kind       TEXT NOT NULL, -- pr | link
  url        TEXT NOT NULL,
  label      TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  UNIQUE(thread_id, url)
);
`

// migrations run in order on databases whose user_version is lower than
// their index+1. Never edit one that has shipped; add a new one.
var migrations = []string{
	// 1: the base schema above.
	``,
	// 2: each thread remembers the VM that started it, so a VM can be held
	// to its own threads even if an agent name is reused elsewhere.
	`ALTER TABLE threads ADD COLUMN source_vm TEXT NOT NULL DEFAULT '';
	 UPDATE threads SET source_vm = (SELECT source_vm FROM agents WHERE agents.id = threads.agent_id);
	 CREATE INDEX threads_source_vm ON threads(source_vm);`,
	// 3: worker VMs the hub launched, one per task thread.
	`CREATE TABLE workers (
	   thread_id  INTEGER PRIMARY KEY REFERENCES threads(id),
	   vm         TEXT NOT NULL UNIQUE,
	   state      TEXT NOT NULL, -- creating | running | paused | deleted | failed
	   repo       TEXT NOT NULL DEFAULT '',
	   model      TEXT NOT NULL DEFAULT '',
	   error      TEXT NOT NULL DEFAULT '',
	   created_at INTEGER NOT NULL,
	   updated_at INTEGER NOT NULL
	 );`,
	// 4: the listener's own cursor, advanced only when it acknowledges, so
	// a reply lost in transit (say, the VM paused mid-request) is resent.
	`ALTER TABLE threads ADD COLUMN listener_cursor INTEGER NOT NULL DEFAULT 0;
	 UPDATE threads SET listener_cursor = agent_cursor;`,
	// 5: structured messages (choices, diffs, attachments, ...), the
	// agent-maintained thread state shown live in the UI, attachments
	// stored in an object store, and which harness a worker runs.
	`ALTER TABLE messages ADD COLUMN data TEXT NOT NULL DEFAULT '';
	 ALTER TABLE threads ADD COLUMN now_text TEXT NOT NULL DEFAULT '';
	 ALTER TABLE threads ADD COLUMN now_at INTEGER NOT NULL DEFAULT 0;
	 ALTER TABLE threads ADD COLUMN plan TEXT NOT NULL DEFAULT '';
	 ALTER TABLE threads ADD COLUMN progress TEXT NOT NULL DEFAULT '';
	 ALTER TABLE workers ADD COLUMN harness TEXT NOT NULL DEFAULT 'opencode';
	 CREATE TABLE attachments (
	   id           INTEGER PRIMARY KEY,
	   thread_id    INTEGER NOT NULL REFERENCES threads(id),
	   message_id   INTEGER REFERENCES messages(id), -- set when a message uses it
	   author       TEXT NOT NULL, -- agent | human
	   bucket       TEXT NOT NULL,
	   key          TEXT NOT NULL,
	   name         TEXT NOT NULL,
	   content_type TEXT NOT NULL,
	   size         INTEGER NOT NULL,
	   sha256       TEXT NOT NULL,
	   created_at   INTEGER NOT NULL,
	   expires_at   INTEGER -- reserved for retention policies; nothing deletes yet
	 );
	 CREATE INDEX attachments_thread ON attachments(thread_id);
	 CREATE INDEX attachments_message ON attachments(message_id);`,
	// 6: Web Push: one row per subscribed browser or installed app, and a
	// small key/value table (holds the VAPID keypair).
	`CREATE TABLE push_subscriptions (
	   id         INTEGER PRIMARY KEY,
	   endpoint   TEXT NOT NULL UNIQUE,
	   p256dh     TEXT NOT NULL,
	   auth       TEXT NOT NULL,
	   user_agent TEXT NOT NULL DEFAULT '',
	   created_at INTEGER NOT NULL,
	   last_ok_at INTEGER NOT NULL DEFAULT 0
	 );
	 CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);`,
	// 7: merge policy for hub tasks (see merge.go): the branch the hub gave
	// the worker, whether its PR may auto-merge, and the commit the
	// merge gate is waiting on / you approved.
	`ALTER TABLE workers ADD COLUMN branch TEXT NOT NULL DEFAULT '';
	 ALTER TABLE workers ADD COLUMN merge TEXT NOT NULL DEFAULT '';
	 ALTER TABLE workers ADD COLUMN merge_reason TEXT NOT NULL DEFAULT '';
	 ALTER TABLE workers ADD COLUMN pending_sha TEXT NOT NULL DEFAULT '';
	 ALTER TABLE workers ADD COLUMN pending_pr INTEGER NOT NULL DEFAULT 0;
	 ALTER TABLE workers ADD COLUMN approved_sha TEXT NOT NULL DEFAULT '';`,
}

// Message kinds. Agents post the first set; you post the second.
var (
	agentKinds = map[string]bool{"say": true, "ask": true, "decide": true, "blocked": true, "diff": true, "log": true}
	// diff and log messages keep their content in an attachment (the
	// object store), never in the database; the body is just a title.
	blobKinds  = map[string]bool{"diff": true, "log": true}
	humanKinds = map[string]bool{"say": true, "interrupt": true, "stop": true}
)

type Store struct{ db *sql.DB }

type Thread struct {
	ID               int64           `json:"id"`
	Agent            string          `json:"agent"`
	AgentKind        string          `json:"agent_kind"`
	Host             string          `json:"host"`
	SourceVM         string          `json:"source_vm"`
	Title            string          `json:"title"`
	Repo             string          `json:"repo"`
	Branch           string          `json:"branch"`
	Cwd              string          `json:"cwd"`
	Status           string          `json:"status"`
	Summary          string          `json:"summary"`
	CreatedAt        int64           `json:"created_at"`
	UpdatedAt        int64           `json:"updated_at"`
	OpenQuestions    int             `json:"open_questions"`
	OpenQuestion     string          `json:"open_question"`                // the oldest unanswered question
	OpenQuestionID   int64           `json:"open_question_id"`             // its message id (0 if none)
	OpenQuestionData json.RawMessage `json:"open_question_data,omitempty"` // its choices, if any
	WorkerVM         string          `json:"worker_vm"`                    // set when the hub launched this thread\'s VM
	WorkerState      string          `json:"worker_state"`                 // creating | running | paused | deleted | failed
	WorkerHarness    string          `json:"worker_harness"`               // opencode | pi, for hub-launched workers
	Merge            string          `json:"merge"`                        // hub tasks: auto | ask | approved (merge.go)
	MergeReason      string          `json:"merge_reason"`
	MergePendingPR   int             `json:"merge_pending_pr"`  // PR the merge gate is waiting on you for
	MergePendingSHA  string          `json:"merge_pending_sha"` // its head commit
	LastMessage      string          `json:"last_message"`
	Artifacts        []Artifact      `json:"artifacts"`

	// Live state the agent keeps up to date (hub now / plan / progress).
	// It changes in place and never notifies.
	Now      string     `json:"now"`    // what it's doing right now; cleared when its turn ends
	NowAt    int64      `json:"now_at"` // when now was set
	Plan     []PlanItem `json:"plan"`
	Progress *Progress  `json:"progress"`
}

type PlanItem struct {
	Text string `json:"text"`
	Done bool   `json:"done"`
}

type Progress struct {
	Done  int    `json:"done"`
	Total int    `json:"total"`
	Label string `json:"label,omitempty"`
}

type Message struct {
	ID          int64           `json:"id"`
	ThreadID    int64           `json:"thread_id"`
	Author      string          `json:"author"`
	Kind        string          `json:"kind"`
	Body        string          `json:"body"`
	Data        json.RawMessage `json:"data,omitempty"` // kind-specific: choices, choice, ...
	Attachments []Attachment    `json:"attachments,omitempty"`
	ReplyTo     *int64          `json:"reply_to,omitempty"`
	Answered    bool            `json:"answered,omitempty"` // only meaningful for asks
	CreatedAt   int64           `json:"created_at"`
}

// Attachment is the index entry for a file kept in the object store.
type Attachment struct {
	ID          int64  `json:"id"`
	ThreadID    int64  `json:"thread_id"`
	MessageID   int64  `json:"message_id"`
	Author      string `json:"author"`
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	CreatedAt   int64  `json:"created_at"`
	ExpiresAt   *int64 `json:"expires_at,omitempty"`
	Bucket      string `json:"-"`
	Key         string `json:"-"`
}

type Artifact struct {
	ID        int64  `json:"id"`
	ThreadID  int64  `json:"thread_id"`
	Kind      string `json:"kind"`
	URL       string `json:"url"`
	Label     string `json:"label"`
	CreatedAt int64  `json:"created_at"`
}

type JoinInput struct {
	Agent    string `json:"agent"`
	Kind     string `json:"kind"`
	Host     string `json:"host"`
	SourceVM string `json:"-"`
	Title    string `json:"title"`
	Repo     string `json:"repo"`
	Branch   string `json:"branch"`
	Cwd      string `json:"cwd"`
}

var ErrNotFound = errors.New("not found")

func now() int64 { return time.Now().UnixMilli() }

func OpenStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection serializes writes and sidesteps SQLITE_BUSY; the load
	// here is a handful of agents and one human.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return nil, err
	}
	for i := version; i < len(migrations); i++ {
		tx, err := db.Begin()
		if err != nil {
			return nil, err
		}
		if migrations[i] != "" {
			if _, err := tx.Exec(migrations[i]); err != nil {
				tx.Rollback()
				return nil, fmt.Errorf("migration %d: %w", i+1, err)
			}
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			tx.Rollback()
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	}
	return &Store{db: db}, nil
}

const threadCols = `
  t.id, a.name, a.kind, a.host, t.source_vm, t.title, t.repo, t.branch, t.cwd,
  t.status, t.summary, t.created_at, t.updated_at,
  (SELECT COUNT(*) FROM messages q WHERE q.thread_id = t.id AND q.kind = 'ask'
     AND NOT EXISTS (SELECT 1 FROM messages r WHERE r.reply_to = q.id)),
  COALESCE((SELECT body FROM messages m WHERE m.thread_id = t.id AND m.author = 'agent'
     AND m.kind IN ('say','ask','decide','blocked') ORDER BY m.id DESC LIMIT 1), ''),
  COALESCE((SELECT q.id || char(31) || q.body || char(31) || q.data FROM messages q WHERE q.thread_id = t.id AND q.kind = 'ask'
     AND NOT EXISTS (SELECT 1 FROM messages r WHERE r.reply_to = q.id) ORDER BY q.id LIMIT 1), ''),
  COALESCE(w.vm, ''), COALESCE(w.state, ''), COALESCE(w.harness, ''),
  COALESCE(w.merge, ''), COALESCE(w.merge_reason, ''), COALESCE(w.pending_pr, 0),
  CASE WHEN w.merge = 'approved' AND w.approved_sha = w.pending_sha THEN '' ELSE COALESCE(w.pending_sha, '') END,
  t.now_text, t.now_at, t.plan, t.progress
FROM threads t JOIN agents a ON a.id = t.agent_id LEFT JOIN workers w ON w.thread_id = t.id`

func scanThread(row interface{ Scan(...any) error }) (Thread, error) {
	var t Thread
	var open, plan, progress string
	err := row.Scan(&t.ID, &t.Agent, &t.AgentKind, &t.Host, &t.SourceVM, &t.Title, &t.Repo,
		&t.Branch, &t.Cwd, &t.Status, &t.Summary, &t.CreatedAt, &t.UpdatedAt,
		&t.OpenQuestions, &t.LastMessage, &open, &t.WorkerVM, &t.WorkerState, &t.WorkerHarness,
		&t.Merge, &t.MergeReason, &t.MergePendingPR, &t.MergePendingSHA,
		&t.Now, &t.NowAt, &plan, &progress)
	if parts := strings.SplitN(open, "\x1f", 3); len(parts) == 3 {
		t.OpenQuestionID, _ = strconv.ParseInt(parts[0], 10, 64)
		t.OpenQuestion = parts[1]
		if parts[2] != "" {
			t.OpenQuestionData = json.RawMessage(parts[2])
		}
	}
	t.Artifacts = []Artifact{}
	t.Plan = []PlanItem{}
	if plan != "" {
		json.Unmarshal([]byte(plan), &t.Plan)
	}
	if progress != "" {
		t.Progress = &Progress{}
		json.Unmarshal([]byte(progress), t.Progress)
	}
	return t, err
}

func (s *Store) CreateThread(ctx context.Context, in JoinInput) (Thread, error) {
	ts := now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Thread{}, err
	}
	defer tx.Rollback()

	var agentID int64
	err = tx.QueryRowContext(ctx, `
		INSERT INTO agents (name, kind, host, source_vm, created_at, last_seen_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
		  kind = CASE WHEN excluded.kind != '' THEN excluded.kind ELSE kind END,
		  host = CASE WHEN excluded.host != '' THEN excluded.host ELSE host END,
		  source_vm = CASE WHEN excluded.source_vm != '' THEN excluded.source_vm ELSE source_vm END,
		  last_seen_at = excluded.last_seen_at
		RETURNING id`,
		in.Agent, in.Kind, in.Host, in.SourceVM, ts, ts).Scan(&agentID)
	if err != nil {
		return Thread{}, err
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO threads (agent_id, title, repo, branch, cwd, source_vm, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, 'running', ?, ?)`,
		agentID, in.Title, in.Repo, in.Branch, in.Cwd, in.SourceVM, ts, ts)
	if err != nil {
		return Thread{}, err
	}
	id, _ := res.LastInsertId()
	if _, err := tx.ExecContext(ctx, `INSERT INTO messages (thread_id, author, kind, body, created_at)
		VALUES (?, 'system', 'status', ?, ?)`, id, in.Agent+" joined", ts); err != nil {
		return Thread{}, err
	}
	if err := tx.Commit(); err != nil {
		return Thread{}, err
	}
	return s.GetThread(ctx, id)
}

// ListThreads lists threads, newest activity first. sourceVM, if set, limits
// it to threads started from that VM.
func (s *Store) ListThreads(ctx context.Context, status, sourceVM string, limit int) ([]Thread, error) {
	q := `SELECT ` + threadCols
	args := []any{}
	where := []string{}
	if status != "" {
		where = append(where, `t.status IN (`+placeholders(strings.Split(status, ","), &args)+`)`)
	}
	if sourceVM != "" {
		where = append(where, `t.source_vm = ?`)
		args = append(args, sourceVM)
	}
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` ORDER BY t.updated_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Thread{}
	for rows.Next() {
		t, err := scanThread(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Attach artifacts in one query so the list can show PR chips.
	if len(out) > 0 {
		idx := map[int64]int{}
		ids := make([]string, len(out))
		for i, t := range out {
			idx[t.ID] = i
			ids[i] = fmt.Sprint(t.ID)
		}
		var aargs []any
		arts, err := s.queryArtifacts(ctx, `WHERE thread_id IN (`+placeholders(ids, &aargs)+`)`, aargs...)
		if err != nil {
			return nil, err
		}
		for _, a := range arts {
			out[idx[a.ThreadID]].Artifacts = append(out[idx[a.ThreadID]].Artifacts, a)
		}
	}
	return out, nil
}

func placeholders(vals []string, args *[]any) string {
	ph := make([]string, len(vals))
	for i, v := range vals {
		ph[i] = "?"
		*args = append(*args, strings.TrimSpace(v))
	}
	return strings.Join(ph, ",")
}

func (s *Store) GetThread(ctx context.Context, id int64) (Thread, error) {
	t, err := scanThread(s.db.QueryRowContext(ctx, `SELECT `+threadCols+` WHERE t.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	if err != nil {
		return t, err
	}
	t.Artifacts, err = s.queryArtifacts(ctx, `WHERE thread_id = ?`, id)
	return t, err
}

func (s *Store) queryArtifacts(ctx context.Context, where string, args ...any) ([]Artifact, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, thread_id, kind, url, label, created_at FROM artifacts `+where+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Artifact{}
	for rows.Next() {
		var a Artifact
		if err := rows.Scan(&a.ID, &a.ThreadID, &a.Kind, &a.URL, &a.Label, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

const msgCols = `m.id, m.thread_id, m.author, m.kind, m.body, m.data, m.reply_to, m.created_at,
  EXISTS (SELECT 1 FROM messages r WHERE r.reply_to = m.id)`

func (s *Store) queryMessages(ctx context.Context, where string, args ...any) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+msgCols+` FROM messages m `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		var m Message
		var reply sql.NullInt64
		var data string
		if err := rows.Scan(&m.ID, &m.ThreadID, &m.Author, &m.Kind, &m.Body, &data, &reply, &m.CreatedAt, &m.Answered); err != nil {
			return nil, err
		}
		if data != "" {
			m.Data = json.RawMessage(data)
		}
		if reply.Valid {
			m.ReplyTo = &reply.Int64
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	rows.Close()
	// Attach file index entries in one query.
	idx := map[int64]int{}
	ids := make([]string, len(out))
	for i, m := range out {
		idx[m.ID] = i
		ids[i] = strconv.FormatInt(m.ID, 10)
	}
	var aargs []any
	as, err := s.queryAttachments(ctx, `WHERE message_id IN (`+placeholders(ids, &aargs)+`) ORDER BY id`, aargs...)
	if err != nil {
		return nil, err
	}
	for _, a := range as {
		i := idx[a.MessageID]
		out[i].Attachments = append(out[i].Attachments, a)
	}
	return out, nil
}

func (s *Store) Messages(ctx context.Context, threadID int64) ([]Message, error) {
	return s.queryMessages(ctx, `WHERE m.thread_id = ? ORDER BY m.id`, threadID)
}

func (s *Store) GetMessage(ctx context.Context, id int64) (Message, error) {
	ms, err := s.queryMessages(ctx, `WHERE m.id = ?`, id)
	if err != nil {
		return Message{}, err
	}
	if len(ms) == 0 {
		return Message{}, ErrNotFound
	}
	return ms[0], nil
}

// AddMessage records a message and keeps the thread's status in step:
// an agent question moves it to "waiting", and answering the last open
// question moves it back to "running". data is kind-specific JSON (or "").
func (s *Store) AddMessage(ctx context.Context, threadID int64, author, kind, body string, replyTo *int64, data string, attachments ...int64) (Message, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer tx.Rollback()
	id, err := addMessageTx(ctx, tx, threadID, author, kind, body, replyTo, data)
	if err != nil {
		return Message{}, err
	}
	for _, aid := range attachments {
		res, err := tx.ExecContext(ctx, `UPDATE attachments SET message_id = ? WHERE id = ? AND thread_id = ? AND author = ? AND message_id IS NULL`,
			id, aid, threadID, author)
		if err != nil {
			return Message{}, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return Message{}, fmt.Errorf("invalid attachment %d: not uploaded to thread %d by the %s, or already used", aid, threadID, author)
		}
	}
	if err := tx.Commit(); err != nil {
		return Message{}, err
	}
	return s.GetMessage(ctx, id)
}

func addMessageTx(ctx context.Context, tx *sql.Tx, threadID int64, author, kind, body string, replyTo *int64, data string) (int64, error) {
	ts := now()
	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM threads WHERE id = ?`, threadID).Scan(&status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	if replyTo != nil {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE id = ? AND thread_id = ?`, *replyTo, threadID).Scan(&n); err != nil {
			return 0, err
		}
		if n == 0 {
			return 0, fmt.Errorf("message %d is not in thread %d", *replyTo, threadID)
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO messages (thread_id, author, kind, body, data, reply_to, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, threadID, author, kind, body, data, replyTo, ts)
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()

	newStatus := status
	switch {
	case kind == "ask" && status != "failed":
		newStatus = "waiting"
	case author == "human" && status == "waiting":
		var open int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages q WHERE q.thread_id = ? AND q.kind = 'ask'
			AND NOT EXISTS (SELECT 1 FROM messages r WHERE r.reply_to = q.id)`, threadID).Scan(&open); err != nil {
			return 0, err
		}
		if open == 0 {
			newStatus = "running"
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE threads SET updated_at = ?, status = ? WHERE id = ?`, ts, newStatus, threadID); err != nil {
		return 0, err
	}
	if author == "agent" {
		if err := touchAgent(ctx, tx, threadID, ts); err != nil {
			return 0, err
		}
	}
	return id, nil
}

func touchAgent(ctx context.Context, tx *sql.Tx, threadID, ts int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE agents SET last_seen_at = ? WHERE id = (SELECT agent_id FROM threads WHERE id = ?)`, ts, threadID)
	return err
}

func (s *Store) SetStatus(ctx context.Context, threadID int64, status, summary string) (Thread, error) {
	if !validStatuses[status] {
		return Thread{}, fmt.Errorf("invalid status %q (want running, waiting, idle, done, or failed)", status)
	}
	ts := now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Thread{}, err
	}
	defer tx.Rollback()
	// What the agent was "doing now" is over once it stops working.
	res, err := tx.ExecContext(ctx, `UPDATE threads SET status = ?, summary = CASE WHEN ? != '' THEN ? ELSE summary END,
		now_text = CASE WHEN ? IN ('running', 'waiting') THEN now_text ELSE '' END, updated_at = ? WHERE id = ?`,
		status, summary, summary, status, ts, threadID)
	if err != nil {
		return Thread{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Thread{}, ErrNotFound
	}
	body := "status → " + status
	if summary != "" {
		body += "\n\n" + summary
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO messages (thread_id, author, kind, body, created_at) VALUES (?, 'agent', 'status', ?, ?)`,
		threadID, body, ts); err != nil {
		return Thread{}, err
	}
	if err := touchAgent(ctx, tx, threadID, ts); err != nil {
		return Thread{}, err
	}
	if err := tx.Commit(); err != nil {
		return Thread{}, err
	}
	return s.GetThread(ctx, threadID)
}

func (s *Store) AddArtifact(ctx context.Context, threadID int64, kind, url, label string) (Artifact, error) {
	ts := now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Artifact{}, err
	}
	defer tx.Rollback()
	var a Artifact
	err = tx.QueryRowContext(ctx, `
		INSERT INTO artifacts (thread_id, kind, url, label, created_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(thread_id, url) DO UPDATE SET kind = excluded.kind,
		  label = CASE WHEN excluded.label != '' THEN excluded.label ELSE label END
		RETURNING id, thread_id, kind, url, label, created_at`,
		threadID, kind, url, label, ts).Scan(&a.ID, &a.ThreadID, &a.Kind, &a.URL, &a.Label, &a.CreatedAt)
	if err != nil {
		if strings.Contains(err.Error(), "FOREIGN KEY") {
			return a, ErrNotFound
		}
		return a, err
	}
	body := kind + ": " + url
	if label != "" {
		body = kind + ": [" + label + "](" + url + ")"
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO messages (thread_id, author, kind, body, created_at) VALUES (?, 'agent', 'artifact', ?, ?)`,
		threadID, body, ts); err != nil {
		return a, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE threads SET updated_at = ? WHERE id = ?`, ts, threadID); err != nil {
		return a, err
	}
	if err := touchAgent(ctx, tx, threadID, ts); err != nil {
		return a, err
	}
	return a, tx.Commit()
}

// Inbox returns human messages the agent hasn't seen yet. With advance, it
// also marks them seen.
func (s *Store) Inbox(ctx context.Context, threadID int64, advance bool) ([]Message, error) {
	var cursor int64
	if err := s.db.QueryRowContext(ctx, `SELECT agent_cursor FROM threads WHERE id = ?`, threadID).Scan(&cursor); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	ms, err := s.queryMessages(ctx, `WHERE m.thread_id = ? AND m.author = 'human' AND m.id > ? ORDER BY m.id`, threadID, cursor)
	if err != nil || len(ms) == 0 || !advance {
		return ms, err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE threads SET agent_cursor = MAX(agent_cursor, ?) WHERE id = ?`, ms[len(ms)-1].ID, threadID)
	return ms, err
}

// Reply returns the first reply to a message, or nil if there is none yet.
func (s *Store) Reply(ctx context.Context, msgID int64) (*Message, error) {
	ms, err := s.queryMessages(ctx, `WHERE m.reply_to = ? ORDER BY m.id LIMIT 1`, msgID)
	if err != nil || len(ms) == 0 {
		return nil, err
	}
	return &ms[0], nil
}

// --- workers ---

type TaskInput struct {
	VM      string
	Harness string
	Repo    string
	Title   string
	Prompt  string
	Model   string
	Merge   string // auto | ask (merge.go)
	// MergeReason says who or what decided Merge.
	MergeReason string
}

type Worker struct {
	ThreadID     int64
	VM           string
	State        string
	Harness      string
	Repo         string
	Model        string
	ThreadStatus string
	ThreadTitle  string
	ActiveAt     int64 // the thread's last activity
	Branch       string
	Merge        string
	MergeReason  string
	PendingSHA   string
	PendingPR    int
	ApprovedSHA  string
}

// CreateTask creates a thread owned by a worker VM that doesn't exist yet,
// with the task as your first message, and records the worker.
func (s *Store) CreateTask(ctx context.Context, in TaskInput) (Thread, error) {
	ts := now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Thread{}, err
	}
	defer tx.Rollback()
	var agentID int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO agents (name, kind, host, source_vm, created_at, last_seen_at)
		VALUES (?, ?, ?, ?, ?, ?) RETURNING id`, in.Harness+"@"+in.VM, in.Harness, in.VM, in.VM, ts, ts).Scan(&agentID); err != nil {
		return Thread{}, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO threads (agent_id, title, repo, source_vm, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'running', ?, ?)`, agentID, in.Title, in.Repo, in.VM, ts, ts)
	if err != nil {
		return Thread{}, err
	}
	tid, _ := res.LastInsertId()
	res, err = tx.ExecContext(ctx, `INSERT INTO messages (thread_id, author, kind, body, created_at) VALUES (?, 'human', 'say', ?, ?)`, tid, in.Prompt, ts)
	if err != nil {
		return Thread{}, err
	}
	mid, _ := res.LastInsertId()
	// The agent gets the task as its prompt, not from its inbox.
	if _, err := tx.ExecContext(ctx, `UPDATE threads SET agent_cursor = ?, listener_cursor = ? WHERE id = ?`, mid, mid, tid); err != nil {
		return Thread{}, err
	}
	branch := ""
	if in.Repo != "" {
		branch = taskBranch(tid)
		if _, err := tx.ExecContext(ctx, `UPDATE threads SET branch = ? WHERE id = ?`, branch, tid); err != nil {
			return Thread{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO workers (thread_id, vm, state, harness, repo, model, branch, merge, merge_reason, created_at, updated_at)
		VALUES (?, ?, 'creating', ?, ?, ?, ?, ?, ?, ?, ?)`, tid, in.VM, in.Harness, in.Repo, in.Model, branch, in.Merge, in.MergeReason, ts, ts); err != nil {
		return Thread{}, err
	}
	if err := tx.Commit(); err != nil {
		return Thread{}, err
	}
	return s.GetThread(ctx, tid)
}

func (s *Store) SetWorkerState(ctx context.Context, threadID int64, state, errMsg string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE workers SET state = ?, error = ?, updated_at = ? WHERE thread_id = ?`, state, errMsg, now(), threadID)
	return err
}

func (s *Store) Workers(ctx context.Context, states ...string) ([]Worker, error) {
	var args []any
	q := `SELECT w.thread_id, w.vm, w.state, w.harness, w.repo, w.model, t.status, t.title, t.updated_at,
	             w.branch, w.merge, w.merge_reason, w.pending_sha, w.pending_pr, w.approved_sha
	      FROM workers w JOIN threads t ON t.id = w.thread_id`
	if len(states) > 0 {
		q += ` WHERE w.state IN (` + placeholders(states, &args) + `)`
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY w.thread_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Worker
	for rows.Next() {
		var w Worker
		if err := rows.Scan(&w.ThreadID, &w.VM, &w.State, &w.Harness, &w.Repo, &w.Model, &w.ThreadStatus, &w.ThreadTitle, &w.ActiveAt,
			&w.Branch, &w.Merge, &w.MergeReason, &w.PendingSHA, &w.PendingPR, &w.ApprovedSHA); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Store) WorkerFor(ctx context.Context, threadID int64) (*Worker, error) {
	ws, err := s.Workers(ctx)
	if err != nil {
		return nil, err
	}
	for _, w := range ws {
		if w.ThreadID == threadID {
			return &w, nil
		}
	}
	return nil, nil
}

func (s *Store) IsWorkerVM(ctx context.Context, vm string) bool {
	var n int
	s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workers WHERE vm = ?`, vm).Scan(&n)
	return n > 0
}

// Note posts a system line in a thread (worker lifecycle and the like).
func (s *Store) Note(ctx context.Context, threadID int64, body string) (Message, error) {
	return s.AddMessage(ctx, threadID, "system", "say", body, nil, "")
}

// Listen returns your messages the thread's listener hasn't acknowledged.
// It doesn't move any cursor: delivery is confirmed with Ack.
func (s *Store) Listen(ctx context.Context, threadID int64) ([]Message, error) {
	var cursor int64
	if err := s.db.QueryRowContext(ctx, `SELECT listener_cursor FROM threads WHERE id = ?`, threadID).Scan(&cursor); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return s.queryMessages(ctx, `WHERE m.thread_id = ? AND m.author = 'human' AND m.id > ? ORDER BY m.id`, threadID, cursor)
}

// Ack records that the listener handed messages up to upto to the agent
// (which also means the agent's own inbox needn't show them again). With
// upto = 0, it catches the listener up with what the agent already read.
func (s *Store) Ack(ctx context.Context, threadID, upto int64) error {
	var err error
	if upto > 0 {
		_, err = s.db.ExecContext(ctx, `UPDATE threads SET listener_cursor = MAX(listener_cursor, ?), agent_cursor = MAX(agent_cursor, ?) WHERE id = ?`, upto, upto, threadID)
	} else {
		_, err = s.db.ExecContext(ctx, `UPDATE threads SET listener_cursor = MAX(listener_cursor, agent_cursor) WHERE id = ?`, threadID)
	}
	return err
}

// --- live thread state ---

// StateInput changes the agent-maintained state of a thread. Nil fields are
// left alone. Plan edits apply in order: Plan (replace), then Add, Check,
// Uncheck (1-based item numbers).
type StateInput struct {
	Now      *string    `json:"now"`
	Plan     []PlanItem `json:"plan"`
	Add      []string   `json:"add"`
	Check    []int      `json:"check"`
	Uncheck  []int      `json:"uncheck"`
	Progress *Progress  `json:"progress"` // total 0 clears it
	Summary  *string    `json:"summary"`
}

func (s *Store) SetState(ctx context.Context, threadID int64, in StateInput) (Thread, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Thread{}, err
	}
	defer tx.Rollback()
	var planJSON string
	if err := tx.QueryRowContext(ctx, `SELECT plan FROM threads WHERE id = ?`, threadID).Scan(&planJSON); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Thread{}, ErrNotFound
		}
		return Thread{}, err
	}
	ts := now()
	sets, args := []string{"updated_at = ?"}, []any{ts}
	if in.Now != nil {
		sets = append(sets, "now_text = ?", "now_at = ?")
		args = append(args, truncate(strings.TrimSpace(*in.Now), 300), ts)
	}
	if in.Plan != nil || len(in.Add) > 0 || len(in.Check) > 0 || len(in.Uncheck) > 0 {
		plan := []PlanItem{}
		if planJSON != "" {
			json.Unmarshal([]byte(planJSON), &plan)
		}
		if in.Plan != nil {
			plan = in.Plan
		}
		for _, a := range in.Add {
			plan = append(plan, PlanItem{Text: a})
		}
		for _, ns := range []struct {
			idx  []int
			done bool
		}{{in.Check, true}, {in.Uncheck, false}} {
			for _, n := range ns.idx {
				if n < 1 || n > len(plan) {
					return Thread{}, fmt.Errorf("invalid plan item %d (the plan has %d)", n, len(plan))
				}
				plan[n-1].Done = ns.done
			}
		}
		if len(plan) > 100 {
			return Thread{}, fmt.Errorf("invalid plan: at most 100 items")
		}
		for i := range plan {
			plan[i].Text = truncate(strings.TrimSpace(plan[i].Text), 300)
		}
		b, _ := json.Marshal(plan)
		sets = append(sets, "plan = ?")
		args = append(args, string(b))
	}
	if p := in.Progress; p != nil {
		v := ""
		if p.Total > 0 {
			if p.Done < 0 || p.Done > p.Total {
				return Thread{}, fmt.Errorf("invalid progress %d/%d", p.Done, p.Total)
			}
			p.Label = truncate(strings.TrimSpace(p.Label), 120)
			b, _ := json.Marshal(p)
			v = string(b)
		}
		sets = append(sets, "progress = ?")
		args = append(args, v)
	}
	if in.Summary != nil {
		sets = append(sets, "summary = ?")
		args = append(args, truncate(strings.TrimSpace(*in.Summary), 2000))
	}
	args = append(args, threadID)
	if _, err := tx.ExecContext(ctx, `UPDATE threads SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...); err != nil {
		return Thread{}, err
	}
	if err := touchAgent(ctx, tx, threadID, ts); err != nil {
		return Thread{}, err
	}
	if err := tx.Commit(); err != nil {
		return Thread{}, err
	}
	return s.GetThread(ctx, threadID)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

// --- attachments ---

// CreateAttachment indexes a blob that is already in the object store. A
// message links it later (AddMessage with its id).
func (s *Store) CreateAttachment(ctx context.Context, threadID int64, author string, p Placement, name, contentType string, size int64, sum string) (Attachment, error) {
	a := Attachment{ThreadID: threadID, Author: author, Name: name, ContentType: contentType, Size: size, SHA256: sum,
		CreatedAt: now(), ExpiresAt: p.ExpiresAt, Bucket: p.Bucket, Key: p.Key}
	err := s.db.QueryRowContext(ctx, `INSERT INTO attachments (thread_id, author, bucket, key, name, content_type, size, sha256, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		threadID, author, p.Bucket, p.Key, name, contentType, size, sum, a.CreatedAt, p.ExpiresAt).Scan(&a.ID)
	if err != nil && strings.Contains(err.Error(), "FOREIGN KEY") {
		return a, ErrNotFound
	}
	return a, err
}

const attachmentCols = `id, thread_id, COALESCE(message_id, 0), author, bucket, key, name, content_type, size, sha256, created_at, expires_at`

func (s *Store) queryAttachments(ctx context.Context, where string, args ...any) ([]Attachment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+attachmentCols+` FROM attachments `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Attachment
	for rows.Next() {
		var a Attachment
		var exp sql.NullInt64
		if err := rows.Scan(&a.ID, &a.ThreadID, &a.MessageID, &a.Author, &a.Bucket, &a.Key, &a.Name, &a.ContentType, &a.Size, &a.SHA256, &a.CreatedAt, &exp); err != nil {
			return nil, err
		}
		if exp.Valid {
			a.ExpiresAt = &exp.Int64
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) GetAttachment(ctx context.Context, id int64) (Attachment, error) {
	as, err := s.queryAttachments(ctx, `WHERE id = ?`, id)
	if err != nil {
		return Attachment{}, err
	}
	if len(as) == 0 {
		return Attachment{}, ErrNotFound
	}
	return as[0], nil
}
