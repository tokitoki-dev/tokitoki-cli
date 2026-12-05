package antigravity

import (
	"database/sql"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/agentdb"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
)

// Every Antigravity product keeps its data in a directory of its own under
// ~/.gemini, and each conversation there is one SQLite database:
//
//	~/.gemini/antigravity-cli/conversations/<conversation id>.db
//
// A conversation's database holds a row per step — the prompt, each reply of
// the model, each tool it ran — and a row per request to the model. The
// columns that matter are protocol buffer blobs; proto.go reads them, and the
// field numbers named below were read off real conversations.
//
// A conversation is never read in part. Its database is small, a step's row is
// rewritten as the step proceeds, and what a later step says decides how an
// earlier prompt ended; so a database that changed is read whole, and the
// store drops the events it already holds by their ids. What makes a scan
// incremental is that a database nothing wrote to is not opened at all.

// products are the directories Antigravity's products write to, and the name
// each is reported under. The backup comes last: it holds copies, and a copy
// read after its original is dropped as already seen.
var products = []struct{ dir, client string }{
	{"antigravity-cli", "Antigravity CLI"},
	{"antigravity", "Antigravity Desktop"},
	{"antigravity-ide", "Antigravity IDE"},
	{"antigravity-acp", "Antigravity ACP"},
	{"antigravity-backup", "Antigravity"},
}

// conversationDirs are where a product keeps conversation databases: the ones
// a person started, and the ones it started for itself.
var conversationDirs = []string{"conversations", "implicit"}

// Step types and statuses, as the steps table numbers them.
const (
	stepPrompt   = 14  // what the user typed
	stepResponse = 15  // one reply of the model: one request to it
	stepNotice   = 101 // a message from the system, not from a person
	stepTool     = 132 // one tool the model ran

	statusDone  = 3
	statusError = 7
)

// source is one conversation database and the product it belongs to.
type source struct {
	path   string
	client string
}

// conversation is one database, read.
type conversation struct {
	source
	id string
	// parent is the conversation that launched this one as a subagent, or
	// empty for a conversation a person started.
	parent    string
	workspace string
	created   time.Time
	steps     []step
	requests  []request
}

// step is one row of the steps table.
type step struct {
	index    int64
	kind     uint64
	status   uint64
	created  time.Time
	started  time.Time
	finished time.Time
	// turn is the id every step answering one prompt shares.
	turn    string
	modelID uint64
	usage   message
	retries []message
	// callID, tool and arguments are set on a tool step.
	callID    string
	tool      string
	arguments string
	payload   message
}

// request is one row of gen_metadata: a request to the model, the name of
// the model it went to, and the steps it produced.
type request struct {
	index   int64
	modelID uint64
	model   string
	// effort is the thinking level the request was made at, or empty.
	effort string
	usage  message
	at     time.Time
	steps  []uint64
}

// over reports whether the step is no longer being written: it is marked
// done or failed, or carries the time it ended.
func (s step) over() bool {
	return s.status == statusDone || s.status == statusError || !s.finished.IsZero()
}

// conversationSources lists the conversation databases under the given roots.
// A root is ~/.gemini, holding a directory per product; or a product's own
// directory; or a directory of databases.
func conversationSources(roots []string) []source {
	sources := make([]source, 0)
	seen := make(map[string]bool)
	add := func(dir, client string) {
		names, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, name := range names {
			if name.IsDir() || filepath.Ext(name.Name()) != ".db" {
				continue
			}
			path := filepath.Join(dir, name.Name())
			if seen[path] {
				continue
			}
			seen[path] = true
			sources = append(sources, source{path: path, client: client})
		}
	}
	product := func(dir, client string) {
		for _, sub := range conversationDirs {
			add(filepath.Join(dir, sub), client)
		}
	}

	for _, root := range roots {
		for _, p := range products {
			product(filepath.Join(root, p.dir), p.client)
		}
		client := "Antigravity"
		for _, p := range products {
			if filepath.Base(root) == p.dir {
				client = p.client
			}
		}
		product(root, client)
		if base := filepath.Base(root); base == "conversations" || base == "implicit" {
			add(root, client)
		}
	}
	return sources
}

// loadEntries reads every conversation that changed since the previous scan.
func loadEntries(roots []string, filter usage.FileFilter) ([]usage.Entry, error) {
	entries := make([]usage.Entry, 0)
	for _, src := range conversationSources(roots) {
		if !agentdb.SQLiteChanged(src.path, filter) {
			continue
		}
		conv, err := readConversation(src)
		if err != nil {
			// One database that cannot be read — locked, cut short, or of a
			// layout not seen before — must not hide the others.
			slog.Debug("antigravity conversation skipped", "path", src.path, "error", err)
			continue
		}
		if conv == nil {
			continue
		}
		entries = append(entries, conv.entries()...)
	}
	return entries, nil
}

// readConversation reads one database. It returns nil for a database that is
// not a conversation: Antigravity keeps others beside them.
func readConversation(src source) (*conversation, error) {
	handle, err := agentdb.OpenSQLite(src.path)
	if err != nil {
		return nil, err
	}
	defer handle.Close()
	db := handle.DB
	if !agentdb.TableExists(db, "steps") {
		return nil, nil
	}

	conv := &conversation{
		source: src,
		id:     strings.TrimSuffix(filepath.Base(src.path), ".db"),
	}
	conv.readIdentity(db)
	if err := conv.readSteps(db); err != nil {
		return nil, err
	}
	if err := conv.readRequests(db); err != nil {
		return nil, err
	}
	return conv, nil
}

// readIdentity reads which conversation this is, where it ran and what
// launched it. All of it is optional: a conversation is still counted under
// its file name, with no project, when none of it is there.
func (c *conversation) readIdentity(db *sql.DB) {
	if agentdb.TableExists(db, "trajectory_meta") {
		var id sql.NullString
		if db.QueryRow(`SELECT cascade_id FROM trajectory_meta LIMIT 1`).Scan(&id) == nil {
			if value := strings.TrimSpace(id.String); value != "" {
				c.id = value
			}
		}
	}
	if !agentdb.TableExists(db, "trajectory_metadata_blob") {
		return
	}
	var data []byte
	if db.QueryRow(`SELECT data FROM trajectory_metadata_blob LIMIT 1`).Scan(&data) != nil {
		return
	}
	meta, ok := decode(data)
	if !ok {
		return
	}
	// 1.1 and 7 both hold the workspace as a file: URI; 2 is when the
	// conversation began; 6 is the conversation it belongs to — itself,
	// unless a subagent, whose 6 names the conversation that launched it.
	c.workspace = workspacePath(firstText(meta.sub(1).text(1), meta.text(7)))
	c.created = meta.time(2)
	if parent := strings.TrimSpace(meta.text(6)); parent != "" && parent != c.id {
		c.parent = parent
	}
}

func (c *conversation) readSteps(db *sql.DB) error {
	rows, err := db.Query(`SELECT idx, step_type, status, metadata, step_payload FROM steps ORDER BY idx`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			index             int64
			kind, status      sql.NullInt64
			metadata, payload []byte
		)
		if err := rows.Scan(&index, &kind, &status, &metadata, &payload); err != nil {
			return err
		}
		meta, ok := decode(metadata)
		if !ok {
			continue
		}
		// Step metadata: 1 is when the step was created, 6 when the model
		// began answering or the tool began running, 8 when it ended; 9 is
		// the usage of the request behind a reply, 28 the requests that
		// were retried before it; 11 is the model's number, 12 the id of
		// the prompt being answered, 4 the tool call of a tool step.
		s := step{
			index:    index,
			kind:     uint64(kind.Int64),
			status:   uint64(status.Int64),
			created:  meta.time(1),
			started:  meta.time(6),
			finished: meta.time(8),
			turn:     strings.TrimSpace(meta.text(12)),
			modelID:  meta.uint(11),
			usage:    meta.sub(9),
		}
		meta.each(28, func(data []byte) {
			if retry, ok := decode(data); ok {
				if spent := retry.sub(2); len(spent) > 0 {
					s.retries = append(s.retries, spent)
				}
			}
		})
		if call := meta.sub(4); s.kind == stepTool && len(call) > 0 {
			s.callID = strings.TrimSpace(call.text(1))
			s.tool = strings.TrimSpace(call.text(2))
			s.arguments = call.text(3)
		}
		if s.kind == stepTool || s.kind == stepResponse {
			s.payload, _ = decode(payload)
		}
		c.steps = append(c.steps, s)
	}
	return rows.Err()
}

func (c *conversation) readRequests(db *sql.DB) error {
	if !agentdb.TableExists(db, "gen_metadata") {
		return nil
	}
	rows, err := db.Query(`SELECT idx, data FROM gen_metadata ORDER BY idx`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			index int64
			data  []byte
		)
		if err := rows.Scan(&index, &data); err != nil {
			return err
		}
		root, ok := decode(data)
		if !ok {
			continue
		}
		// 1 is the request: 3 the model's number, 4 its usage, 9.4 when it
		// was made, 19 the model's name and 21 the name shown for it.
		// 2 lists the steps the request produced.
		chat := root.sub(1)
		c.requests = append(c.requests, request{
			index:   index,
			modelID: chat.uint(3),
			model:   modelName(chat.text(19), chat.text(21)),
			effort:  effortShown(chat.text(21)),
			usage:   chat.sub(4),
			at:      chat.sub(9).time(4),
			steps:   root.packedUints(2),
		})
	}
	return rows.Err()
}

// modelName picks what to call a model: the name the request was sent under,
// or else the name Antigravity shows for it — "Gemini 3.6 Pro (High)" —
// spelled the way a model id is.
func modelName(name, shown string) string {
	if name = strings.TrimSpace(name); name != "" {
		return name
	}
	shown = strings.ToLower(strings.TrimSpace(shown))
	if cut := strings.Index(shown, "("); cut >= 0 {
		shown = strings.TrimSpace(shown[:cut])
	}
	return strings.Join(strings.Fields(shown), "-")
}

// effortShown reads the thinking level out of the name Antigravity shows for
// a model: "Gemini 4 Neon (High)" is high, "Claude Sonnet 5.5 (Low)" is low.
// The shown name is the one place both families state it the same way — the
// name a request is sent under carries it for one ("claude-sonnet-5-5-low")
// and not for the other ("gemini-4-neon") — and the model name is reported as
// sent either way.
//
// Brackets do not always hold a level: "Orchestrator (Neon)" names the model
// behind an orchestrator. Only a word known to be a level is taken as one;
// anything else states none, which is what is reported.
func effortShown(shown string) string {
	open, end := strings.LastIndex(shown, "("), strings.LastIndex(shown, ")")
	if open < 0 || end < open {
		return ""
	}
	level := strings.ToLower(strings.TrimSpace(shown[open+1 : end]))
	if !effortLevels[level] {
		return ""
	}
	return level
}

// effortLevels are the thinking levels Antigravity's models are offered at,
// and the ones the model providers behind them define.
var effortLevels = map[string]bool{
	"minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true,
}

// workspacePath turns the file: URI a conversation records for its workspace
// into a path: file:///W:/work/app is W:\work\app, file:///home/me/app is
// /home/me/app.
func workspacePath(uri string) string {
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return ""
	}
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Scheme != "file" {
		return ""
	}
	path := parsed.Path
	if len(path) >= 3 && path[0] == '/' && path[2] == ':' {
		// A drive letter: the slash before it is the URI's, not the path's.
		path = strings.ToUpper(path[1:2]) + path[2:]
	}
	if parsed.Host != "" && parsed.Host != "localhost" {
		path = "//" + parsed.Host + path
	}
	return filepath.FromSlash(path)
}

func firstText(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
