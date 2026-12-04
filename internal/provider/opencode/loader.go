package opencode

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/agentdata"
	"github.com/tokitoki-dev/tokitoki-cli/internal/agentdb"
	"github.com/tokitoki-dev/tokitoki-cli/internal/langdetect"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageprovider"

	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
)

// OpenCode stores everything in one SQLite database: sessions own messages,
// messages own parts. Tokens live on the message, the working directory lives
// on both the session and the message, and file edits live in the parts. All
// three tables are read together because an entry needs all three.
//
// OpenCode 2 moved to new tables in the same file — session_v2 and
// session_message — and left the old ones in place. A database upgraded from
// 1.x holds its old sessions in both; one created by 2.x holds them only in
// the new tables. Both sets are read, and a message present in both yields the
// same entry ID, so it is stored once.
type session struct {
	directory string
	version   string
	model     string
	// parentID is set on a session a subagent ran in.
	parentID string
}

// message is one row of either message table. kind says what the row is: a
// 1.x row is "user" or "assistant" (its role); a 2.x row is whatever
// session_message.type says — user, assistant, idle, compaction, synthetic,
// system, model-switched.
type message struct {
	id        string
	sessionID string
	kind      string
	v2        bool
	seq       int64
	created   int64
	data      map[string]any
	parts     []map[string]any
}

func loadEntries(paths []string, filter usage.FileFilter) ([]usage.Entry, error) {
	entriesByID := make(map[string]usage.Entry)
	for _, root := range paths {
		rootEntries, err := loadRoot(root, filter)
		if err != nil {
			return nil, err
		}
		for _, entry := range rootEntries {
			if entry.ID == "" {
				entry.ID = usageprovider.StableEntryID(entry)
			}
			if _, exists := entriesByID[entry.ID]; !exists {
				entriesByID[entry.ID] = entry
			}
		}
	}
	entries := make([]usage.Entry, 0, len(entriesByID))
	for _, entry := range entriesByID {
		entries = append(entries, entry)
	}
	usageprovider.SortEntries(entries)
	return entries, nil
}

func loadRoot(root string, filter usage.FileFilter) ([]usage.Entry, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, nil
	}
	if !info.IsDir() {
		switch strings.ToLower(filepath.Ext(root)) {
		case ".db":
			return loadDatabase(root)
		case ".json":
			return loadLegacyFile(root)
		}
		return nil, nil
	}

	entries := make([]usage.Entry, 0)
	seenIDs := make(map[string]bool)
	for _, dbPath := range dbPaths(root) {
		dbEntries, err := loadDatabase(dbPath)
		if err != nil {
			return nil, err
		}
		for _, entry := range dbEntries {
			if entry.ID != "" {
				seenIDs[entry.ID] = true
			}
			entries = append(entries, entry)
		}
	}

	// Older OpenCode releases wrote one JSON file per message instead of the
	// database. Their users keep those files, so keep reading them.
	files := agentdata.CollectExt(filepath.Join(root, "storage", "message"), ".json")
	sort.Strings(files)
	files = agentdata.FilterFiles(files, filter)
	for _, file := range files {
		stem := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
		if seenIDs[stableMessageID(stem)] {
			continue
		}
		legacy, err := loadLegacyFile(file)
		if err != nil {
			return nil, err
		}
		for _, entry := range legacy {
			if entry.ID != "" && seenIDs[entry.ID] {
				continue
			}
			if entry.ID != "" {
				seenIDs[entry.ID] = true
			}
			entries = append(entries, entry)
		}
	}
	usageprovider.SortEntries(entries)
	return entries, nil
}

// dbPaths lists the databases in a data root. OpenCode ships release
// channels side by side ("opencode.db", "opencode-nightly.db"), each a full
// database of its own.
func dbPaths(root string) []string {
	matches, err := filepath.Glob(filepath.Join(root, "opencode*.db"))
	if err != nil {
		return nil
	}
	paths := make([]string, 0, len(matches))
	for _, candidate := range matches {
		if agentdb.ExistingSQLiteFile(candidate) {
			paths = append(paths, candidate)
		}
	}
	sort.Strings(paths)
	return paths
}

func loadDatabase(path string) ([]usage.Entry, error) {
	db, err := agentdb.OpenSQLite(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	sessions := querySessions(db)
	messages := queryMessages(db)
	attachParts(db, messages)
	// The old tables come first: where a message is in both, theirs is the
	// copy that carries the parts, and so the file edits.
	v2 := queryV2Messages(db)
	attachV2Parts(db, v2)
	messages = append(messages, v2...)
	if len(messages) == 0 {
		return nil, nil
	}

	// A session upgraded from 1.x has its messages in both tables under the
	// same ids. One copy is enough, and the first is the old one.
	bySession := make(map[string][]*message)
	seen := make(map[string]bool, len(messages))
	for _, message := range messages {
		key := message.sessionID + "\x00" + message.id
		if seen[key] {
			continue
		}
		seen[key] = true
		bySession[message.sessionID] = append(bySession[message.sessionID], message)
	}

	entries := make([]usage.Entry, 0, len(messages))
	for sessionID, sessionMessages := range bySession {
		sort.SliceStable(sessionMessages, func(i, j int) bool {
			if sessionMessages[i].created != sessionMessages[j].created {
				return sessionMessages[i].created < sessionMessages[j].created
			}
			if sessionMessages[i].seq != sessionMessages[j].seq {
				return sessionMessages[i].seq < sessionMessages[j].seq
			}
			return sessionMessages[i].id < sessionMessages[j].id
		})
		entries = append(entries, sessionEntries(path, sessions[sessionID], sessionMessages)...)
	}
	return entries, nil
}

func querySessions(db *sql.DB) map[string]session {
	sessions := make(map[string]session)
	// session_v2 is OpenCode 2's table; a session it created is nowhere else.
	for _, table := range []string{"session", "session_v2"} {
		readSessions(db, table, sessions)
	}
	for _, table := range []string{"session", "session_v2"} {
		readParents(db, table, sessions)
	}
	return sessions
}

// readParents marks the sessions a subagent ran in. The column is asked for
// on its own so that a database without it still yields its sessions.
func readParents(db *sql.DB, table string, sessions map[string]session) {
	rows, err := db.Query(`SELECT id, parent_id FROM ` + table + ` WHERE parent_id IS NOT NULL AND parent_id != ''`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent string
		if err := rows.Scan(&id, &parent); err != nil {
			continue
		}
		known := sessions[id]
		known.parentID = parent
		sessions[id] = known
	}
}

func readSessions(db *sql.DB, table string, sessions map[string]session) {
	// The model column arrived in a later OpenCode release. Asking for it on an
	// older database fails the whole query, so fall back to the columns that
	// have always been there rather than lose the directory too.
	rows, err := db.Query(`SELECT id, COALESCE(directory, ''), COALESCE(version, ''), COALESCE(model, '') FROM ` + table)
	if err != nil {
		rows, err = db.Query(`SELECT id, COALESCE(directory, ''), COALESCE(version, ''), '' FROM ` + table)
	}
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id, directory, version, model string
		if err := rows.Scan(&id, &directory, &version, &model); err != nil {
			continue
		}
		// The session's model is stored as a JSON object, unlike the message's
		// flat modelID.
		block := agentdata.DecodeJSONObjectString(model)
		// A session in both tables keeps what the first said; the second only
		// fills in what the first left empty.
		known := sessions[id]
		sessions[id] = session{
			directory: agentdata.FirstNonEmpty(known.directory, directory),
			version:   agentdata.FirstNonEmpty(known.version, version),
			model: agentdata.FirstNonEmpty(
				known.model,
				agentdata.StringField(block, "id"),
				agentdata.StringField(block, "modelID"),
			),
			parentID: known.parentID,
		}
	}
}

// queryV2Messages reads OpenCode 2's session_message table.
//
// It is a log of everything that happened in a session — prompts, replies,
// idle markers, compactions — and a row is a request exactly when it carries a
// token block: the assistant rows, and the compaction rows, whose summary is a
// request of its own. The other rows are kept too: a user row opens a prompt
// and an idle row closes it.
//
// A forked session starts with a copy of its parent's rows under new message
// ids, tokens and all, so the copies would be billed again as the fork's own
// calls. session_v2.fork_boundary names the parent message the copy ran
// through, and the copy keeps each row's seq, so everything at or before that
// seq in the fork is left out. OpenCode does the same: the fork's session row
// counts only what came after.
func queryV2Messages(db *sql.DB) []*message {
	rows, err := db.Query(`SELECT id, session_id, COALESCE(type, ''), COALESCE(seq, 0), COALESCE(time_created, 0), CAST(data AS TEXT) FROM session_message`)
	if err != nil {
		return nil
	}
	defer rows.Close()

	type row struct {
		id, sessionID, kind, data string
		seq, created              int64
	}
	all := make([]row, 0)
	seqByID := make(map[string]int64)
	forkMarker := make(map[string]int64)
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.sessionID, &r.kind, &r.seq, &r.created, &r.data); err != nil {
			continue
		}
		all = append(all, r)
		seqByID[r.id] = r.seq
		if r.kind == "synthetic" {
			if seq, seen := forkMarker[r.sessionID]; !seen || r.seq < seq {
				forkMarker[r.sessionID] = r.seq
			}
		}
	}

	copiedThrough := make(map[string]int64)
	if forks, err := db.Query(`SELECT id, COALESCE(CAST(fork_boundary AS TEXT), '') FROM session_v2 WHERE fork_session_id IS NOT NULL AND fork_session_id != ''`); err == nil {
		defer forks.Close()
		for forks.Next() {
			var id, boundary string
			if err := forks.Scan(&id, &boundary); err != nil {
				continue
			}
			messageID := agentdata.StringField(agentdata.DecodeJSONObjectString(boundary), "messageID")
			if seq, ok := seqByID[messageID]; ok {
				copiedThrough[id] = seq
			} else if seq, ok := forkMarker[id]; ok {
				// The parent was deleted. The fork writes a marker row
				// between the copies and its own messages.
				copiedThrough[id] = seq - 1
			}
		}
	}

	messages := make([]*message, 0)
	for _, r := range all {
		if through, forked := copiedThrough[r.sessionID]; forked && r.seq <= through {
			continue
		}
		record := agentdata.DecodeJSONObjectString(r.data)
		if record == nil {
			continue
		}
		messages = append(messages, &message{
			id:        r.id,
			sessionID: r.sessionID,
			kind:      r.kind,
			v2:        true,
			seq:       r.seq,
			created:   r.created,
			data:      record,
		})
	}
	return messages
}

// attachV2Parts hangs OpenCode 2's session_part rows on their messages: the
// tool calls, in the order the model made them. A message copied over from
// 1.x has no rows there — its parts sit inside the message itself, under
// "content", in the same shape.
func attachV2Parts(db *sql.DB, messages []*message) {
	byID := make(map[string]*message, len(messages))
	for _, message := range messages {
		byID[message.id] = message
	}
	if rows, err := db.Query(`SELECT message_id, CAST(data AS TEXT) FROM session_part ORDER BY message_id ASC, ordinal ASC`); err == nil {
		defer rows.Close()
		for rows.Next() {
			var messageID, data string
			if err := rows.Scan(&messageID, &data); err != nil {
				continue
			}
			target := byID[messageID]
			record := agentdata.DecodeJSONObjectString(data)
			if target == nil || record == nil {
				continue
			}
			target.parts = append(target.parts, record)
		}
	}
	for _, message := range messages {
		if len(message.parts) > 0 {
			continue
		}
		content, _ := message.data["content"].([]any)
		for _, raw := range content {
			if part := agentdata.ObjectAt(raw); part != nil {
				message.parts = append(message.parts, part)
			}
		}
	}
}

func queryMessages(db *sql.DB) []*message {
	rows, err := db.Query(`SELECT id, session_id, time_created, CAST(data AS TEXT) FROM message`)
	if err != nil {
		return nil
	}
	defer rows.Close()

	messages := make([]*message, 0)
	for rows.Next() {
		var id, sessionID, data string
		var created int64
		if err := rows.Scan(&id, &sessionID, &created, &data); err != nil {
			continue
		}
		record := agentdata.DecodeJSONObjectString(data)
		if record == nil {
			continue
		}
		messages = append(messages, &message{
			id:        agentdata.FirstNonEmpty(agentdata.StringField(record, "id"), id),
			sessionID: agentdata.FirstNonEmpty(agentdata.StringField(record, "sessionID"), sessionID),
			kind:      agentdata.StringField(record, "role"),
			created:   created,
			data:      record,
		})
	}
	return messages
}

func attachParts(db *sql.DB, messages []*message) {
	byID := make(map[string][]*message, len(messages))
	for _, message := range messages {
		byID[message.id] = append(byID[message.id], message)
	}

	rows, err := db.Query(`SELECT message_id, CAST(data AS TEXT) FROM part ORDER BY time_created ASC, id ASC`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var messageID, data string
		if err := rows.Scan(&messageID, &data); err != nil {
			continue
		}
		targets := byID[messageID]
		if len(targets) == 0 {
			continue
		}
		record := agentdata.DecodeJSONObjectString(data)
		if record == nil {
			continue
		}
		for _, target := range targets {
			target.parts = append(target.parts, record)
		}
	}
}

// sessionEntries turns one session's rows into events: a call for each row
// that reports tokens, the two halves of each tool it ran, and the two halves
// of each prompt.
func sessionEntries(source string, session session, messages []*message) []usage.Entry {
	entries := make([]usage.Entry, 0, len(messages))
	for _, message := range messages {
		entry, ok := newEntry(source, session, message, usage.TokenUsage{})
		if !ok {
			continue
		}
		// A tool ran whether or not its request was ever billed — an
		// interrupted reply reports no tokens and still ran its tools.
		entries = append(entries, toolEntries(entry, message)...)
		if billed, ok := billTokens(tokens(message.data)); ok {
			entry.Usage = billed
			entries = append(entries, entry)
		}
	}
	return append(entries, promptEntries(source, session, messages)...)
}

// tokens reads a message's token block exactly as OpenCode wrote it.
//
// Every field is what that one request cost. An assistant message is one
// request — a turn that calls tools is several messages — and the whole
// context is sent, and paid for, on each of them, mostly at the cache-read
// rate. That is why input and cache.read stay large from message to message:
// they are not running totals. OpenCode's own session row, which it shows the
// user as the session's usage, is the plain sum of its messages' blocks.
func tokens(record map[string]any) usage.TokenUsage {
	block := agentdata.ObjectAt(record["tokens"])
	if block == nil {
		return usage.TokenUsage{}
	}
	cache := agentdata.ObjectAt(block["cache"])
	return usage.TokenUsage{
		InputTokens:              agentdata.UintField(block, "input"),
		OutputTokens:             agentdata.UintField(block, "output"),
		ReasoningOutputTokens:    agentdata.UintField(block, "reasoning"),
		CacheCreationInputTokens: agentdata.UintField(cache, "write"),
		CacheReadInputTokens:     agentdata.UintField(cache, "read"),
	}
}

// billTokens charges a message what it reports. A block of zeros is a user
// message or a request still in flight, and is not a call.
func billTokens(reported usage.TokenUsage) (usage.TokenUsage, bool) {
	if !usageprovider.NonZero(reported) {
		return usage.TokenUsage{}, false
	}
	return usageprovider.ApplyTotalFallback(reported, 0), true
}

// modelName resolves which model answered a turn. OpenCode records it three
// ways depending on the message: assistant messages carry a flat modelID, user
// messages nest it under "model", and the session holds the one it was started
// with. An entry keeps its tokens even when none of them is set — losing a
// turn's usage is worse than not knowing its model.
func modelName(record map[string]any, session session) string {
	return agentdata.FirstNonEmpty(
		agentdata.StringField(record, "modelID"),
		agentdata.StringField(agentdata.ObjectAt(record["model"]), "modelID"),
		agentdata.StringField(agentdata.ObjectAt(record["model"]), "id"),
		session.model,
	)
}

func newEntry(source string, session session, message *message, tokens usage.TokenUsage) (usage.Entry, bool) {
	record := message.data
	model := modelName(record, session)

	timestamp := time.UnixMilli(message.created).UTC()
	if parsed, ok := agentdata.ParseTimestamp(agentdata.ObjectAt(record["time"])["created"]); ok {
		timestamp = parsed
	}

	// The message records the directory the agent actually ran in; the session
	// directory covers messages written before that field existed.
	cwd := agentdata.FirstNonEmpty(
		agentdata.StringField(agentdata.ObjectAt(record["path"]), "cwd"),
		agentdata.StringField(agentdata.ObjectAt(record["path"]), "root"),
		session.directory,
	)
	project, projectPath := usage.UnknownProject, ""
	if path, name, ok := usage.ProjectFromCWD(cwd); ok {
		project, projectPath = name, path
	}

	sessionID := agentdata.FirstNonEmpty(message.sessionID, usage.UnknownProject)
	entry := usageprovider.BaseEntry(usage.ProviderOpenCode, timestamp, project, projectPath, sessionID, model, "OpenCode", tokens)
	usageprovider.SetSource(&entry, source, 0, 0, 0)
	// OpenCode stamps a session with the build that created it and nothing
	// finer: a session carried on under a later build keeps the first one's.
	entry.ProviderVersion = strings.TrimSpace(session.version)
	entry.ID = stableMessageID(message.id)
	if entry.ID == "" {
		entry.ID = usageprovider.StableEntryID(entry)
	}

	candidates := make([]langdetect.Candidate, 0)
	for _, part := range message.parts {
		for _, change := range partChanges(part, cwd) {
			entry.ApplyFileChange(change)
		}
		candidates = append(candidates, languageCandidates(part, cwd)...)
	}
	entry.Language = usage.NormalizeLanguage(langdetect.Dominant(candidates))
	return entry, true
}

// Weights for the paths a turn touched. Writing a file says far more about
// what is being worked on than reading one, and a path merely mentioned in a
// shell command says least of all.
const (
	writeWeight = 4
	readWeight  = 2
	textWeight  = 1
)

// languageCandidates collects the file paths one part touched, weighted by how
// strongly each says what language the turn was spent on.
func languageCandidates(part map[string]any, cwd string) []langdetect.Candidate {
	if agentdata.StringField(part, "type") != "tool" {
		return nil
	}
	state := agentdata.ObjectAt(part["state"])
	if agentdata.StringField(state, "status") != "completed" {
		return nil
	}
	input := agentdata.ObjectAt(state["input"])

	switch toolName(part) {
	case "edit", "write", "patch", "apply_patch":
		candidates := make([]langdetect.Candidate, 0)
		for _, change := range partChanges(part, cwd) {
			candidates = append(candidates, langdetect.Candidate{Path: change.Path, Weight: writeWeight})
		}
		return candidates
	case "read":
		path := usage.ResolvePath(cwd, inputPath(input))
		if path == "" {
			return nil
		}
		return []langdetect.Candidate{{Path: path, Weight: readWeight}}
	case "bash", "shell":
		// A shell command names the files it runs against; they are a weak but
		// real signal when a turn neither read nor wrote anything.
		return pathCandidates(agentdata.StringField(input, "command"), textWeight)
	case "glob", "grep":
		return pathCandidates(agentdata.StringField(input, "pattern"), textWeight)
	default:
		return nil
	}
}

func pathCandidates(text string, weight int) []langdetect.Candidate {
	paths := langdetect.PathsFromText(text)
	candidates := make([]langdetect.Candidate, 0, len(paths))
	for _, path := range paths {
		candidates = append(candidates, langdetect.Candidate{Path: path, Weight: weight})
	}
	return candidates
}

// partChanges extracts the file edits one message part performed.
// Only tool calls count: a "patch" part is a git snapshot of the whole
// worktree, which lists files nobody edited (.DS_Store, build output) and
// carries no line counts, so treating it as agent work invents writes.
func partChanges(part map[string]any, cwd string) []usage.FileChange {
	if agentdata.StringField(part, "type") != "tool" {
		return nil
	}

	state := agentdata.ObjectAt(part["state"])
	if agentdata.StringField(state, "status") != "completed" {
		return nil
	}
	input := agentdata.ObjectAt(state["input"])
	metadata := agentdata.ObjectAt(state["metadata"])

	switch toolName(part) {
	case "edit":
		return editChanges(input, metadata, cwd)
	case "write":
		return writeChanges(input, metadata, cwd)
	case "patch", "apply_patch":
		return applyPatchChanges(input, metadata, cwd)
	default:
		return nil
	}
}

// editChanges prefers the diff OpenCode computed. Without it the
// replaced and replacing strings still bound the change.
func editChanges(input, metadata map[string]any, cwd string) []usage.FileChange {
	path := usage.ResolvePath(cwd, inputPath(input))

	// OpenCode 2 lists what the edit did per file. An edit is one file, and
	// the list names it relative to the working directory, so the path the
	// tool was given is the better one.
	if changes := listedChanges(metadata, cwd); len(changes) > 0 {
		if len(changes) == 1 && path != "" {
			changes[0].Path = path
		}
		return changes
	}

	if diff := agentdata.ObjectAt(metadata["filediff"]); diff != nil {
		added := agentdata.UintField(diff, "additions")
		removed := agentdata.UintField(diff, "deletions")
		if diffPath := agentdata.FirstNonEmpty(agentdata.StringField(diff, "filePath"), agentdata.StringField(diff, "file")); diffPath != "" {
			path = usage.ResolvePath(cwd, diffPath)
		}
		if added != 0 || removed != 0 {
			return []usage.FileChange{{Path: path, LinesAdded: added, LinesRemoved: removed}}
		}
	}

	added := usage.CountLines(agentdata.StringField(input, "newString"))
	removed := usage.CountLines(agentdata.StringField(input, "oldString"))
	if path == "" && added == 0 && removed == 0 {
		return nil
	}
	return []usage.FileChange{{Path: path, LinesAdded: added, LinesRemoved: removed}}
}

// writeChanges counts a write as adding its whole content. Overwriting
// an existing file replaces lines this record does not describe, so only the
// added side is known.
func writeChanges(input, metadata map[string]any, cwd string) []usage.FileChange {
	path := usage.ResolvePath(cwd, agentdata.FirstNonEmpty(
		inputPath(input),
		agentdata.StringField(metadata, "filepath"),
	))
	if path == "" {
		return nil
	}

	// Every line of the written content is an added line. Overwriting also
	// displaces the file's previous lines, but the old content is not recorded
	// anywhere, so those stay uncounted rather than guessed at.
	return []usage.FileChange{{
		Path:       path,
		LinesAdded: usage.CountLines(agentdata.StringField(input, "content")),
	}}
}

// applyPatchChanges prefers the per-file summary OpenCode attaches and
// falls back to counting the raw patch envelope itself.
func applyPatchChanges(input, metadata map[string]any, cwd string) []usage.FileChange {
	if changes := listedChanges(metadata, cwd); len(changes) > 0 {
		return changes
	}

	patchText := agentdata.FirstNonEmpty(
		agentdata.StringField(input, "patchText"),
		agentdata.StringField(input, "patch"),
		agentdata.StringField(metadata, "patch"),
	)
	return parsePatchEnvelope(patchText, cwd)
}

// listedChanges reads the per-file summary a tool attaches to its result.
func listedChanges(metadata map[string]any, cwd string) []usage.FileChange {
	files, _ := metadata["files"].([]any)
	changes := make([]usage.FileChange, 0, len(files))
	for _, raw := range files {
		file := agentdata.ObjectAt(raw)
		if file == nil {
			continue
		}
		path := usage.ResolvePath(cwd, agentdata.FirstNonEmpty(agentdata.StringField(file, "filePath"), agentdata.StringField(file, "file")))
		if path == "" {
			continue
		}
		changes = append(changes, usage.FileChange{
			Path:         path,
			LinesAdded:   agentdata.UintField(file, "additions"),
			LinesRemoved: agentdata.UintField(file, "deletions"),
		})
	}
	return changes
}

// toolName is the tool a part ran: "tool" in 1.x, "name" in 2.x.
func toolName(part map[string]any) string {
	return agentdata.FirstNonEmpty(agentdata.StringField(part, "tool"), agentdata.StringField(part, "name"))
}

// inputPath is the file a tool was pointed at: "filePath" in 1.x, "path" in
// 2.x.
func inputPath(input map[string]any) string {
	return agentdata.FirstNonEmpty(agentdata.StringField(input, "filePath"), agentdata.StringField(input, "path"))
}

// parsePatchEnvelope counts the added and removed lines of each file in
// an apply_patch envelope. One envelope can carry any number of files.
func parsePatchEnvelope(patchText, cwd string) []usage.FileChange {
	if strings.TrimSpace(patchText) == "" {
		return nil
	}

	changes := make([]usage.FileChange, 0)
	current := usage.FileChange{}
	flush := func() {
		if current.Path != "" {
			changes = append(changes, current)
		}
		current = usage.FileChange{}
	}

	for _, line := range strings.Split(patchText, "\n") {
		switch {
		case strings.HasPrefix(line, "*** Move to: "):
			// A rename keeps the diff it already accumulated, under the new name.
			if current.Path != "" {
				current.Path = usage.ResolvePath(cwd, strings.TrimPrefix(line, "*** Move to: "))
			}
		case strings.HasPrefix(line, "*** Add File: "),
			strings.HasPrefix(line, "*** Update File: "),
			strings.HasPrefix(line, "*** Delete File: "):
			flush()
			current.Path = usage.ResolvePath(cwd, patchHeaderPath(line))
		case strings.HasPrefix(line, "*** End Patch"):
			flush()
		case current.Path == "":
		case strings.HasPrefix(line, "+"):
			current.LinesAdded++
		case strings.HasPrefix(line, "-"):
			current.LinesRemoved++
		}
	}
	flush()
	if len(changes) == 0 {
		return nil
	}
	return changes
}

func patchHeaderPath(line string) string {
	for _, prefix := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: "} {
		if path, ok := strings.CutPrefix(line, prefix); ok {
			return strings.TrimSpace(path)
		}
	}
	return ""
}

// loadLegacyFile reads one message from the pre-database storage layout,
// where the message and its parts each lived in their own JSON file.
func loadLegacyFile(path string) ([]usage.Entry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var record map[string]any
	if err := decoder.Decode(&record); err != nil {
		return nil, nil
	}

	message := &message{
		id:        agentdata.StringField(record, "id"),
		sessionID: agentdata.StringField(record, "sessionID"),
		data:      record,
		parts:     readLegacyParts(path, agentdata.StringField(record, "id")),
	}
	tokens, ok := billTokens(tokens(record))
	if !ok {
		return nil, nil
	}
	entry, ok := newEntry(path, session{}, message, tokens)
	if !ok {
		return nil, nil
	}
	entry.SourceLine = 1
	return []usage.Entry{entry}, nil
}

// readLegacyParts loads the part files stored alongside a legacy
// message: storage/message/<session>/<message>.json pairs with
// storage/part/<message>/*.json.
func readLegacyParts(messagePath, messageID string) []map[string]any {
	if messageID == "" {
		return nil
	}
	storage := filepath.Dir(filepath.Dir(filepath.Dir(messagePath)))
	files := agentdata.CollectExt(filepath.Join(storage, "part", messageID), ".json")
	sort.Strings(files)

	parts := make([]map[string]any, 0, len(files))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		var record map[string]any
		if err := decoder.Decode(&record); err != nil {
			continue
		}
		parts = append(parts, record)
	}
	return parts
}

// stableMessageID keys an entry to the message id OpenCode assigned.
// The id travels with the message no matter which database file or storage
// layout holds it, so re-ingesting the same message never double-counts.
func stableMessageID(messageID string) string {
	if strings.TrimSpace(messageID) == "" {
		return ""
	}
	return usage.StableID("opencode", strings.TrimSpace(messageID))
}
