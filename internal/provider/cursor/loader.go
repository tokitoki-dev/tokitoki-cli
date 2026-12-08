package cursor

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/agentdata"
	"github.com/tokitoki-dev/tokitoki-cli/internal/agentdb"
	"github.com/tokitoki-dev/tokitoki-cli/internal/langdetect"
	"github.com/tokitoki-dev/tokitoki-cli/internal/shellcmd"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageprovider"
)

// What Cursor keeps, and what is read from it.
//
// Everything is in one SQLite database, state.vscdb, in the app's global
// storage directory. Its table cursorDiskKV is a key-value store, and three
// kinds of key matter here:
//
//   - composerData:<conversation> — one conversation: when it was created,
//     the folder it works in, the model picked for it and that model's
//     parameters, the reasoning level among them.
//   - bubbleId:<conversation>:<bubble> — one piece of the conversation. A
//     bubble of type 1 is something the user sent and opens a turn; its id is
//     the turn's. Bubbles of type 2 are what the agent did in answer: a
//     stretch of thinking or of text, under "<turn>/s:<n>", or one tool call
//     with its arguments and its outcome, under "<turn>/t:<call id>".
//   - composer.content.<hash> — the text of a file before or after an edit,
//     which an edit's result names.
//
// What Cursor does not keep is what any of it cost. Every bubble has a
// tokenCount and it is zero on every one of them; the counts live on Cursor's
// servers. So a call from here carries its model, its level and its moment,
// and no tokens — and the field is left unread rather than guessed at, since
// nothing written there has ever been seen to say what a non-zero value
// would mean.
//
// Events:
//
//   - a prompt for each user bubble, and its end where the reply's last
//     bubble records how long the turn took;
//   - a call for each answer of the model within a turn (see calls);
//   - the two halves of each tool call;
//   - a file edit for each edit that completed, its lines counted from the
//     file's text before and after.
//
// No event carries anything the user typed or the model wrote.

const (
	provider = usage.ProviderCursor
	client   = "Cursor"

	databaseFile = "state.vscdb"
	table        = "cursorDiskKV"

	bubbleUser      = 1
	bubbleAssistant = 2
)

// composer is one conversation's row.
type composer struct {
	id      string
	created int64 // Unix milliseconds
	cwd     string
	// parent is the conversation that ran this one as a subagent, or "".
	parent string
	model  string
	// efforts is the reasoning level picked for each model the conversation
	// has parameters for.
	efforts map[string]string
}

// bubble is one bubble's row, placed in its conversation.
type bubble struct {
	composer string
	id       string
	turn     string
	step     int
	rowid    int64
	kind     int
	at       time.Time
	data     map[string]any
	tool     map[string]any
}

func loadEntries(paths []string, filter usage.FileFilter, cursors usage.RowCursors) ([]usage.Entry, error) {
	var skipped usage.UnreadableFiles
	entries := make([]usage.Entry, 0)
	for _, path := range agentdb.SqliteDBPaths(paths, databaseFile, nil) {
		loaded, err := loadDatabase(path, filter, cursors)
		if err != nil {
			skipped.Add(path, err)
			continue
		}
		entries = append(entries, loaded...)
	}
	return entries, skipped.Err()
}

// loadDatabase reads one database. With cursors it reads only the
// conversations written to since the previous scan, each of them whole: a
// conversation's events are worked out from all of its bubbles together — a
// call is several bubbles, a moved conversation leaves out what it copied —
// so the conversation is the smallest piece that can be read on its own.
// What it yields again is ignored by its id.
func loadDatabase(path string, filter usage.FileFilter, cursors usage.RowCursors) ([]usage.Entry, error) {
	// The write-ahead log counts as the database: Cursor leaves its newest
	// rows there for as long as it runs.
	if !agentdb.SQLiteChanged(path, filter) {
		return nil, nil
	}
	handle, err := agentdb.OpenSQLite(path)
	if err != nil {
		return nil, err
	}
	defer handle.Close()
	db := handle.DB
	if !agentdb.TableExists(db, table) {
		return nil, nil
	}

	// Two passes, so that what is held at once is one conversation, not the
	// database. The first reads every bubble's outline — which conversation,
	// which turn, what kind, when — and that decides what each conversation
	// owns: a bubble copied into a moved conversation is counted where it was
	// made, which takes all of them to tell. The second reads each
	// conversation's bubbles whole, makes its events and lets them go. On the
	// first scan, and the first of each day, that is every bubble in a file
	// that can run to gigabytes.
	bubbles, err := readBubbles(db, changedComposers(db, path, cursors, time.Now()), false)
	if err != nil {
		return nil, err
	}
	byComposer := make(map[string][]*bubble)
	sent := make(map[string]time.Time)
	for _, bubble := range bubbles {
		byComposer[bubble.composer] = append(byComposer[bubble.composer], bubble)
		if bubble.kind == bubbleUser {
			sent[bubble.turn] = bubble.at
		}
	}
	composers := make([]composer, 0, len(byComposer))
	for id := range byComposer {
		composers = append(composers, readComposer(db, id))
	}
	// Oldest first, so that of two conversations holding the same bubble the
	// one it was made in is read first.
	sort.Slice(composers, func(i, j int) bool {
		if composers[i].created != composers[j].created {
			return composers[i].created < composers[j].created
		}
		return composers[i].id < composers[j].id
	})

	entries := make([]usage.Entry, 0, len(bubbles))
	seen := make(map[string]bool, len(bubbles))
	for _, composer := range composers {
		owned := make(map[string]int, len(byComposer[composer.id]))
		for _, bubble := range byComposer[composer.id] {
			if copiedIntoMove(bubble, composer) || seen[bubble.id] {
				continue
			}
			seen[bubble.id] = true
			owned[bubble.id] = len(owned)
		}
		own, err := ownBubbles(db, composer.id, owned)
		if err != nil {
			return nil, err
		}
		entries = append(entries, composerEntries(db, path, composer, own, sent)...)
	}
	return entries, nil
}

// ownBubbles reads one conversation's bubbles whole, keeping those it owns,
// in the order the outline listed them. A bubble gone since the outline was
// read is simply missing; one written since is left for the next scan, whose
// cursor starts below it.
func ownBubbles(db *sql.DB, composer string, owned map[string]int) ([]*bubble, error) {
	if len(owned) == 0 {
		return []*bubble{}, nil
	}
	whole, err := readBubbles(db, []string{composer}, true)
	if err != nil {
		return nil, err
	}
	own := make([]*bubble, 0, len(owned))
	for _, bubble := range whole {
		if _, ok := owned[bubble.id]; ok {
			own = append(own, bubble)
		}
	}
	sort.SliceStable(own, func(i, j int) bool { return owned[own[i].id] < owned[own[j].id] })
	return own, nil
}

// copiedIntoMove reports whether a bubble is a copy of one made in another
// conversation. Moving an agent to another folder starts a new conversation
// there and copies the old one's bubbles into it under the ids they had,
// keeping the time each was made — so a bubble older than the conversation
// that holds it was not made there. It is counted where it was.
func copiedIntoMove(bubble *bubble, composer composer) bool {
	return composer.created > 0 && bubble.at.UnixMilli() < composer.created
}

// changedComposers names the conversations with a bubble written since the
// previous scan, and moves the cursor up to the last row there now. Without
// cursors, and for a database read for the first time, that is every
// conversation: nil.
//
// The table replaces a row to update it, and a replaced row takes a new row
// id past every other, so the rows above the last id read are exactly those
// written since. Two things could make that false, and the cursor's mark
// guards against both. A database swapped for another: the mark holds the
// installation's own id, kept in the same file. And an id used twice — when
// the newest rows are deleted, the rows written next take their ids, at or
// below a cursor taken before: the mark holds the day too, so the first scan
// of each day reads everything, and whatever was passed over is picked up
// then.
func changedComposers(db *sql.DB, path string, cursors usage.RowCursors, now time.Time) []string {
	if cursors == nil {
		return nil
	}
	var last sql.NullInt64
	if err := db.QueryRow(`SELECT MAX(rowid) FROM ` + table).Scan(&last); err != nil || !last.Valid {
		return nil
	}
	key := agentdb.CursorKey(path, table)
	previous, _ := cursors.Load(key)
	next := usage.RowCursor{Position: last.Int64, Mark: cursorMark(db, now)}
	if next.Mark == "" || previous.Mark != next.Mark || previous.Position <= 0 || previous.Position > next.Position {
		cursors.Save(key, next)
		return nil
	}

	rows, err := db.Query(`SELECT key FROM `+table+` WHERE rowid > ? AND key >= 'bubbleId:' AND key < 'bubbleId;'`, previous.Position)
	if err != nil {
		return nil
	}
	defer rows.Close()
	ids := make([]string, 0)
	for rows.Next() {
		var key string
		if rows.Scan(&key) != nil {
			continue
		}
		if composer, _, ok := bubbleKey(key); ok {
			ids = append(ids, composer)
		}
	}
	if rows.Err() != nil {
		return nil
	}
	cursors.Save(key, next)
	sort.Strings(ids)
	// Not nil: no conversation changed is not every conversation.
	return append([]string{}, agentdata.UniqueStrings(ids)...)
}

// cursorMark is what must still hold for a cursor to mean what it did: the
// same installation, on the same day. Empty when the database does not say
// whose it is.
func cursorMark(db *sql.DB, now time.Time) string {
	var machine any
	if err := db.QueryRow(`SELECT value FROM ItemTable WHERE key = 'storage.serviceMachineId'`).Scan(&machine); err != nil {
		return ""
	}
	id := agentdb.SqlString(machine)
	if id == "" {
		return ""
	}
	hash := sha256.Sum256([]byte(id))
	return hex.EncodeToString(hash[:8]) + "@" + now.UTC().Format("2006-01-02")
}

// bubbleKey splits "bubbleId:<conversation>:<bubble>".
func bubbleKey(key string) (composer, id string, ok bool) {
	rest, found := strings.CutPrefix(key, "bubbleId:")
	if !found {
		return "", "", false
	}
	composer, id, found = strings.Cut(rest, ":")
	return composer, id, found && composer != "" && id != ""
}

// readBubbles reads the bubbles of the named conversations, or of all of
// them when composers is nil. Without whole it keeps each bubble's outline
// only, dropping the decoded content that is most of its size.
func readBubbles(db *sql.DB, composers []string, whole bool) ([]*bubble, error) {
	bubbles := make([]*bubble, 0)
	read := func(from, to string) error {
		rows, err := db.Query(`SELECT rowid, key, value FROM `+table+` WHERE key >= ? AND key < ?`, from, to)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				rowid int64
				key   string
				value any
			)
			if rows.Scan(&rowid, &key, &value) != nil {
				continue
			}
			if bubble, ok := parseBubble(rowid, key, agentdb.SqlString(value)); ok {
				if !whole {
					bubble.data, bubble.tool = nil, nil
				}
				bubbles = append(bubbles, bubble)
			}
		}
		return rows.Err()
	}
	if composers == nil {
		// ';' is the character after ':'.
		return bubbles, read("bubbleId:", "bubbleId;")
	}
	for _, id := range composers {
		if err := read("bubbleId:"+id+":", "bubbleId:"+id+";"); err != nil {
			return nil, err
		}
	}
	return bubbles, nil
}

// parseBubble reads one row. A bubble that does not say when it was made
// cannot be placed in time, and is left out.
func parseBubble(rowid int64, key, value string) (*bubble, bool) {
	composerID, id, ok := bubbleKey(key)
	if !ok {
		return nil, false
	}
	data := agentdata.DecodeJSONObjectString(value)
	if data == nil {
		return nil, false
	}
	at, ok := agentdata.ParseTimestamp(data["createdAt"])
	if !ok {
		return nil, false
	}
	parsed := &bubble{
		composer: composerID,
		id:       id,
		turn:     id,
		step:     -1,
		rowid:    rowid,
		kind:     int(agentdata.UintValue(data["type"])),
		at:       at,
		data:     data,
		tool:     agentdata.ObjectAt(data["toolFormerData"]),
	}
	// Whatever follows the turn's id says which piece of the reply this is;
	// only a stretch of thinking or text is numbered.
	if turn, piece, found := strings.Cut(id, "/"); found {
		parsed.turn = turn
		if step, numbered := strings.CutPrefix(piece, "s:"); numbered {
			if n, err := strconv.Atoi(step); err == nil {
				parsed.step = n
			}
		}
	}
	return parsed, true
}

// readComposer reads a conversation's own row. A conversation without one is
// still read: its bubbles say what happened, if not where.
func readComposer(db *sql.DB, id string) composer {
	read := composer{id: id}
	var value any
	if err := db.QueryRow(`SELECT value FROM `+table+` WHERE key = ?`, "composerData:"+id).Scan(&value); err != nil {
		return read
	}
	data := agentdata.DecodeJSONObjectString(agentdb.SqlString(value))
	if data == nil {
		return read
	}
	if created, ok := agentdata.ParseTimestamp(data["createdAt"]); ok {
		read.created = created.UnixMilli()
	}
	read.cwd = workspaceFolder(agentdata.ObjectAt(data["workspaceIdentifier"]))
	read.parent = agentdata.StringField(agentdata.ObjectAt(data["subagentInfo"]), "parentComposerId")

	config := agentdata.ObjectAt(data["modelConfig"])
	read.model = agentdata.StringField(config, "modelName")
	read.efforts = make(map[string]string)
	for _, selected := range agentdata.ArrayAt(config["selectedModels"]) {
		model := agentdata.ObjectAt(selected)
		for _, parameter := range agentdata.ArrayAt(model["parameters"]) {
			if parameter := agentdata.ObjectAt(parameter); agentdata.StringField(parameter, "id") == "reasoning_effort" {
				read.efforts[agentdata.StringField(model, "modelId")] = usage.NormalizeEffort(agentdata.StringField(parameter, "value"))
			}
		}
	}
	return read
}

var windowsDrivePath = regexp.MustCompile(`^/[A-Za-z]:/`)

// workspaceFolder is the folder a conversation works in, from the URI the
// app keeps of it. The URI's path is used rather than its fsPath, which
// lower-cases a Windows drive letter the rest of the system writes in upper
// case. A conversation in no folder, or in one on another machine, has none.
func workspaceFolder(identifier map[string]any) string {
	uri := agentdata.ObjectAt(identifier["uri"])
	if scheme := agentdata.StringField(uri, "scheme"); scheme != "" && scheme != "file" {
		return ""
	}
	path := agentdata.StringField(uri, "path")
	if windowsDrivePath.MatchString(path) {
		return strings.ReplaceAll(path[1:], "/", `\`)
	}
	return path
}

// composerEntries turns one conversation's bubbles into events. sent is when
// each turn's prompt was sent, from every bubble read, copies included.
//
// A prompt the user edits and sends again keeps its id, takes the time it
// was sent again, and its reply is rewritten under the ids the first reply
// had. Both happened, and both are events: so the time a prompt was sent is
// part of its id, and of its calls'. Anything rewritten in place keeps its
// time, and with it its id.
func composerEntries(db *sql.DB, source string, composer composer, bubbles []*bubble, sent map[string]time.Time) []usage.Entry {
	sort.SliceStable(bubbles, func(i, j int) bool {
		a, b := bubbles[i], bubbles[j]
		if !a.at.Equal(b.at) {
			return a.at.Before(b.at)
		}
		if a.step >= 0 && b.step >= 0 && a.step != b.step {
			return a.step < b.step
		}
		return a.rowid < b.rowid
	})

	project, projectPath := usage.UnknownProject, ""
	if path, name, ok := usage.ProjectFromCWD(composer.cwd); ok {
		project, projectPath = name, path
	}
	event := func(kind, id string, at time.Time) usage.Entry {
		entry := usageprovider.BaseEntry(provider, at, project, projectPath, composer.id, "", client, usage.TokenUsage{})
		entry.EventKind = kind
		// The conversation is no part of the id: a bubble keeps its id when
		// its conversation is moved, and must stay the one event it was.
		entry.ID = usageprovider.EventID(provider, kind, id)
		usageprovider.SetSource(&entry, source, 0, 0, 0)
		return entry
	}

	promptID := func(turn string) string {
		if at, ok := sent[turn]; ok {
			return turn + "@" + strconv.FormatInt(at.UnixMilli(), 10)
		}
		return turn
	}

	contents := readContents(db, bubbles)
	entries := make([]usage.Entry, 0, len(bubbles))
	// The model of a turn is the one its prompt was sent to. A turn whose
	// prompt is not here — the rest of one that began before the
	// conversation was moved — ran on the conversation's.
	models := make(map[string]string)
	for _, bubble := range bubbles {
		if bubble.kind != bubbleUser {
			continue
		}
		models[bubble.turn] = agentdata.StringField(agentdata.ObjectAt(bubble.data["modelInfo"]), "modelName")
		// A subagent's one prompt is the task its parent handed it, which is
		// part of the prompt that launched it.
		if composer.parent != "" {
			continue
		}
		prompt := event(usage.EventKindPrompt, promptID(bubble.turn), bubble.at)
		prompt.Prompt = &usage.PromptTurn{PromptID: promptID(bubble.turn)}
		entries = append(entries, prompt)
	}

	for _, call := range calls(bubbles) {
		first := call[0]
		model := agentdata.FirstNonEmpty(models[first.turn], composer.model)

		entry := event(usage.EventKindAPICall, first.id+"@"+strconv.FormatInt(first.at.UnixMilli(), 10), first.at)
		entry.Model = model
		entry.ReasoningEffort = composer.efforts[model]
		candidates := make([]langdetect.Candidate, 0)

		for _, bubble := range call {
			if duration := agentdata.UintValue(bubble.data["turnDurationMs"]); duration > 0 && composer.parent == "" {
				end := event(usage.EventKindPromptEnd, promptID(bubble.turn), millisOr(bubble.data["completedAtMs"], bubble.at))
				took := int64(duration)
				end.Prompt = &usage.PromptTurn{PromptID: promptID(bubble.turn), Outcome: usage.PromptCompleted, DurationMS: &took}
				entries = append(entries, end)
			}
			if bubble.tool == nil {
				continue
			}
			name := agentdata.StringField(bubble.tool, "name")
			if name == "" {
				continue
			}
			callID := toolCallID(bubble)
			params := agentdata.DecodeJSONObjectString(agentdata.StringField(bubble.tool, "params"))
			started := millisOr(bubble.data["startedAtMs"], bubble.at)

			invoked := event(usage.EventKindToolCall, callID, started)
			invoked.Model = model
			invoked.Tool = toolInvocation(callID, name, params)
			entries = append(entries, invoked)

			status, ended := toolStatus(bubble.tool)
			if ended {
				result := event(usage.EventKindToolResult, callID, millisOr(bubble.data["completedAtMs"], started))
				result.Tool = &usage.ToolCall{CallID: callID, Status: status}
				entries = append(entries, result)
			}

			switch {
			case isEdit(name):
				path := usage.ResolvePath(composer.cwd, agentdata.FirstStringField(params, "relativeWorkspacePath", "targetFile", "path"))
				if path == "" || status != usage.ToolStatusOK {
					break
				}
				candidates = append(candidates, langdetect.Candidate{Path: path, Weight: writeWeight})
				edit := event(usage.EventKindFileEdit, callID, millisOr(bubble.data["completedAtMs"], started))
				edit.Model = model
				edit.ApplyFileChange(editChange(path, bubble.tool, contents))
				edit.Language = usage.NormalizeLanguage(langdetect.FromPath(path))
				entries = append(entries, edit)
			case isRead(name):
				if path := usage.ResolvePath(composer.cwd, agentdata.FirstStringField(params, "targetFile", "effectiveUri", "path", "relativeWorkspacePath")); path != "" {
					candidates = append(candidates, langdetect.Candidate{Path: path, Weight: readWeight})
				}
			case isShell(name):
				for _, path := range langdetect.PathsFromText(agentdata.StringField(params, "command")) {
					candidates = append(candidates, langdetect.Candidate{Path: path, Weight: textWeight})
				}
			}
		}
		entry.Language = usage.NormalizeLanguage(langdetect.Dominant(candidates))
		entries = append(entries, entry)
	}
	return entries
}

// Weights for the paths a call touched: writing a file says far more about
// what is being worked on than reading one, and a path merely mentioned in a
// shell command says least of all.
const (
	writeWeight = 4
	readWeight  = 2
	textWeight  = 1
)

// calls groups a conversation's assistant bubbles into the model's answers.
//
// Cursor writes no record of an answer as such — only its pieces, one bubble
// each: the thinking, then any text, then each tool call it asked for. The
// next answer comes once those tools have run, and starts over with thinking
// or text. So within a turn a new answer begins:
//
//   - at thinking that follows text or a tool call;
//   - at text that follows a tool call;
//   - at a tool call the model asked for in another answer than the one
//     before it — the last part of a call's id names the answer and the
//     call's place in it, "fc_<answer>_<n>".
//
// bubbles are in the order they happened.
func calls(bubbles []*bubble) [][]*bubble {
	groups := make([][]*bubble, 0)
	var (
		turn        string
		spoke, used bool
		answer      string
	)
	for _, bubble := range bubbles {
		if bubble.kind != bubbleAssistant {
			continue
		}
		thinking := hasThinking(bubble)
		text := strings.TrimSpace(agentdata.StringField(bubble.data, "text")) != ""
		tool := bubble.tool != nil
		if !thinking && !text && !tool {
			continue
		}
		toolAnswer := ""
		if tool {
			toolAnswer = answerOf(bubble)
		}

		fresh := len(groups) == 0 || bubble.turn != turn
		switch {
		case fresh:
		case tool:
			fresh = used && toolAnswer != answer
		case thinking:
			fresh = spoke || used
		case text:
			fresh = used
		}
		if fresh {
			groups = append(groups, nil)
			turn, spoke, used, answer = bubble.turn, false, false, ""
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], bubble)
		switch {
		case tool:
			used, answer = true, toolAnswer
		case text:
			spoke = true
		}
	}
	return groups
}

func hasThinking(bubble *bubble) bool {
	switch thinking := bubble.data["thinking"].(type) {
	case map[string]any:
		return len(thinking) > 0
	case string:
		return strings.TrimSpace(thinking) != ""
	}
	return false
}

// toolCallID is the id the app gave a tool call: the first line of
// toolCallId, "call-<uuid>-<n>". A call without one is known by its bubble.
func toolCallID(bubble *bubble) string {
	id, _, _ := strings.Cut(agentdata.StringField(bubble.tool, "toolCallId"), "\n")
	return agentdata.FirstNonEmpty(strings.TrimSpace(id), bubble.id)
}

// answerOf names the answer a tool call was asked for in: the second line of
// its id is "fc_<answer>_<n>". A call whose id has no such line is in an
// answer of its own, so two of them are never taken for one.
func answerOf(bubble *bubble) string {
	_, function, found := strings.Cut(agentdata.StringField(bubble.tool, "toolCallId"), "\n")
	function = strings.TrimSpace(function)
	if cut := strings.LastIndex(function, "_"); found && cut > 0 {
		return function[:cut]
	}
	return "bubble:" + bubble.id
}

// toolInvocation is the invocation half of a tool call. An MCP tool is
// stored under "mcp-<server>-<tool>", with the two parts spelled out apart
// in its arguments.
func toolInvocation(callID, name string, params map[string]any) *usage.ToolCall {
	call := &usage.ToolCall{CallID: callID, Name: name}
	if strings.HasPrefix(name, "mcp-") {
		for _, tool := range agentdata.ArrayAt(params["tools"]) {
			tool := agentdata.ObjectAt(tool)
			if server, toolName := agentdata.StringField(tool, "serverName"), agentdata.StringField(tool, "name"); server != "" && toolName != "" {
				call.MCPServer, call.Name = server, toolName
				break
			}
		}
	}
	if isShell(name) {
		call.Programs = programs(params)
	}
	return call
}

// programs are the command names a shell call ran, as Cursor parsed them —
// it knows which shell the command was written for — and as shellcmd reads
// the command where Cursor recorded no parse. Never the arguments.
//
// Cursor's parse of a PowerShell command lists more than commands: the
// variable an assignment is made to ("$bytes"), a member read off one
// ("$text.Length"), a quoted string standing as an expression — a file's
// path, as likely as not. Only what is spelled like a command is kept.
func programs(params map[string]any) []string {
	parsed := agentdata.ArrayAt(agentdata.ObjectAt(params["parsingResult"])["executableCommands"])
	if len(parsed) == 0 {
		return shellcmd.Programs(agentdata.StringField(params, "command"))
	}
	names := make([]string, 0, len(parsed))
	for _, command := range parsed {
		if name := agentdata.StringField(agentdata.ObjectAt(command), "name"); commandName.MatchString(name) {
			names = append(names, name)
		}
	}
	return agentdata.UniqueStrings(names)
}

// commandName is how a command is spelled: a cmdlet, an alias, a program —
// with no path, no quote and no "$".
var commandName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.+-]*$`)

// toolStatus reads how a tool call ended. One still running has not ended.
// A call the user turned down or stopped did not do its work, which is what
// an error means everywhere else.
//
// "completed" says the tool ran, not that what it ran worked. Cursor keeps
// its own verdict beside the status — additionalData.status, "success" for a
// command that did — and the result of a shell call says whether it was
// turned down, cut short, or exited non-zero.
func toolStatus(tool map[string]any) (string, bool) {
	switch agentdata.StringField(tool, "status") {
	case "completed":
		if verdict := agentdata.StringField(agentdata.ObjectAt(tool["additionalData"]), "status"); verdict != "" && verdict != "success" {
			return usage.ToolStatusError, true
		}
		result := agentdata.DecodeJSONObjectString(agentdata.StringField(tool, "result"))
		if rejected, _ := result["rejected"].(bool); rejected {
			return usage.ToolStatusError, true
		}
		if whole, said := result["notInterrupted"].(bool); said && !whole {
			return usage.ToolStatusError, true
		}
		if code, said := result["exitCode"]; said && code != nil && agentdata.StringValue(code) != "0" {
			return usage.ToolStatusError, true
		}
		return usage.ToolStatusOK, true
	case "error", "cancelled", "rejected":
		return usage.ToolStatusError, true
	}
	return "", false
}

func isEdit(name string) bool { return name == "edit_file" || name == "edit_file_v2" }
func isRead(name string) bool { return name == "read_file" || name == "read_file_v2" }
func isShell(name string) bool {
	return name == "run_terminal_command_v2" || name == "run_terminal_cmd"
}

// millisOr reads a time kept as Unix milliseconds, or gives the fallback.
func millisOr(value any, fallback time.Time) time.Time {
	if millis := agentdata.UintValue(value); millis > 0 {
		return time.UnixMilli(int64(millis)).UTC()
	}
	return fallback
}

// readContents fetches the file texts the edits among bubbles name.
func readContents(db *sql.DB, bubbles []*bubble) map[string]string {
	ids := make([]string, 0)
	for _, bubble := range bubbles {
		if bubble.tool == nil || !isEdit(agentdata.StringField(bubble.tool, "name")) {
			continue
		}
		result := agentdata.DecodeJSONObjectString(agentdata.StringField(bubble.tool, "result"))
		for _, field := range []string{"beforeContentId", "afterContentId"} {
			if id := agentdata.StringField(result, field); id != "" {
				ids = append(ids, id)
			}
		}
	}
	contents := make(map[string]string, len(ids))
	_ = agentdb.Only(agentdata.UniqueStrings(ids)).Each(db, `SELECT key, value FROM `+table+` WHERE %s`, "key", func(rows *sql.Rows) {
		var (
			key   string
			value any
		)
		if rows.Scan(&key, &value) == nil {
			contents[key] = contentText(value)
		}
	})
	return contents
}

// contentText is a stored file text exactly as written: unlike every other
// value read here, its leading and trailing whitespace are part of it.
func contentText(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case []byte:
		return string(typed)
	}
	return ""
}

// editChange is the change one completed edit made. Its lines are counted
// from the file's text before and after, which the edit's result names; an
// edit whose texts are gone is still an edit, with no lines recorded.
func editChange(path string, tool map[string]any, contents map[string]string) usage.FileChange {
	change := usage.FileChange{Path: path}
	result := agentdata.DecodeJSONObjectString(agentdata.StringField(tool, "result"))
	before, hasBefore := contents[agentdata.StringField(result, "beforeContentId")]
	after, hasAfter := contents[agentdata.StringField(result, "afterContentId")]
	if hasBefore && hasAfter {
		change.LinesAdded, change.LinesRemoved = lineDiff(before, after)
	}
	return change
}

// lineDiffCells bounds the table lineDiff fills: past it, a change is counted
// as every line between the unchanged head and tail replaced.
const lineDiffCells = 4 << 20

// lineDiff counts the lines added and removed between two texts: the lines
// of each that are not in their longest common subsequence.
func lineDiff(before, after string) (added, removed uint64) {
	a, b := splitLines(before), splitLines(after)
	for len(a) > 0 && len(b) > 0 && a[0] == b[0] {
		a, b = a[1:], b[1:]
	}
	for len(a) > 0 && len(b) > 0 && a[len(a)-1] == b[len(b)-1] {
		a, b = a[:len(a)-1], b[:len(b)-1]
	}
	if len(a) == 0 || len(b) == 0 || len(a)*len(b) > lineDiffCells {
		return uint64(len(b)), uint64(len(a))
	}
	previous := make([]int, len(b)+1)
	current := make([]int, len(b)+1)
	for i := range a {
		for j := range b {
			switch {
			case a[i] == b[j]:
				current[j+1] = previous[j] + 1
			case previous[j+1] >= current[j]:
				current[j+1] = previous[j+1]
			default:
				current[j+1] = current[j]
			}
		}
		previous, current = current, previous
	}
	common := previous[len(b)]
	return uint64(len(b) - common), uint64(len(a) - common)
}

// splitLines splits a text into its lines the way usage.CountLines counts
// them: a trailing newline does not open another.
func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(strings.ReplaceAll(text, "\r\n", "\n"), "\n"), "\n")
}
