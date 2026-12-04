package opencode

import (
	"fmt"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/agentdata"
	"github.com/tokitoki-dev/tokitoki-cli/internal/shellcmd"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageprovider"
)

// Tools and prompts in an OpenCode database.
//
// A tool call is a part of the assistant message that made it. 1.x and 2.x
// spell it differently — "tool" and "callID" against "name" and "id", times
// under the state against times on the part — but it is the same record: the
// call id the model issued, the tool's name, and a status that ends as
// "completed" or "error".
//
// A prompt is a user row. How it ended is recorded in two ways:
//
//   - 2.x writes an idle row when the session comes to rest, with the outcome
//     ("succeeded", "interrupted"), and stamps each reply with the moment its
//     first token arrived;
//   - 1.x writes neither. Its replies name the prompt they answer (parentID),
//     and the last of them says how the turn ended: a finish reason, or the
//     error that stopped it.
//
// Neither half of a prompt carries anything the user typed.
//
// A session a subagent ran in emits no prompts: its one user row is the task
// its parent handed it, which is part of the prompt that launched it.

// eventEntry is the base of a tool's or a prompt's half: the session, project
// and client of the row it came from, under an id of its own, with no tokens
// and no file changes — the call that made it carries those.
func eventEntry(from usage.Entry, kind, id string, at time.Time) usage.Entry {
	entry := usageprovider.BaseEntry(usage.ProviderOpenCode, at, from.Project, from.ProjectPath, from.SessionID, "", from.Client, usage.TokenUsage{})
	entry.EventKind = kind
	// The session is part of the id: OpenCode passes on whatever call id the
	// model's provider issued, and some issue the same short ids every time.
	entry.ID = usage.StableID(string(usage.ProviderOpenCode), kind, from.SessionID, id)
	entry.SourceFile = from.SourceFile
	entry.ProviderVersion = from.ProviderVersion
	return entry
}

// toolEntries reads the tools one message ran. from is that message's entry.
func toolEntries(from usage.Entry, message *message) []usage.Entry {
	entries := make([]usage.Entry, 0)
	for _, part := range message.parts {
		if agentdata.StringField(part, "type") != "tool" {
			continue
		}
		callID := agentdata.FirstNonEmpty(agentdata.StringField(part, "callID"), agentdata.StringField(part, "id"))
		name := toolName(part)
		if callID == "" || name == "" {
			continue
		}
		state := agentdata.ObjectAt(part["state"])
		stateTime := agentdata.ObjectAt(state["time"])
		partTime := agentdata.ObjectAt(part["time"])

		started := firstTime(from.Timestamp, stateTime["start"], partTime["created"], partTime["ran"])
		call := eventEntry(from, usage.EventKindToolCall, callID, started)
		call.Model = from.Model
		call.Language = from.Language
		call.Tool = &usage.ToolCall{CallID: callID, Name: name}
		if name == "bash" || name == "shell" {
			call.Tool.Programs = shellcmd.Programs(agentdata.StringField(agentdata.ObjectAt(state["input"]), "command"))
		}
		entries = append(entries, call)

		status, ok := toolStatus(state)
		if !ok {
			continue
		}
		result := eventEntry(from, usage.EventKindToolResult, callID, firstTime(started, stateTime["end"], partTime["completed"]))
		result.Language = from.Language
		result.Tool = &usage.ToolCall{CallID: callID, Status: status}
		entries = append(entries, result)
	}
	return entries
}

// toolStatus reads how a call ended. A call still pending or running has not
// ended. A shell command that ran and exited non-zero is recorded by OpenCode
// as completed — the tool worked — but the command failed, and that is what a
// tool's status means everywhere else.
func toolStatus(state map[string]any) (string, bool) {
	switch agentdata.StringField(state, "status") {
	case "completed":
		if exit, ok := agentdata.ObjectAt(state["metadata"])["exit"]; ok && exit != nil && fmt.Sprint(exit) != "0" {
			return usage.ToolStatusError, true
		}
		return usage.ToolStatusOK, true
	case "error":
		return usage.ToolStatusError, true
	}
	return "", false
}

// firstTime is the first of the candidates that is a timestamp.
func firstTime(fallback time.Time, candidates ...any) time.Time {
	for _, candidate := range candidates {
		if candidate == nil {
			continue
		}
		if at, ok := agentdata.ParseTimestamp(candidate); ok {
			return at
		}
	}
	return fallback
}

func messageTime(message *message, field string) (time.Time, bool) {
	if raw := agentdata.ObjectAt(message.data["time"])[field]; raw != nil {
		return agentdata.ParseTimestamp(raw)
	}
	if field == "created" && message.created > 0 {
		return time.UnixMilli(message.created).UTC(), true
	}
	return time.Time{}, false
}

// promptEntries reads a session's prompts. messages are in the order they
// happened.
func promptEntries(source string, session session, messages []*message) []usage.Entry {
	if session.parentID != "" {
		return nil
	}

	// 1.x: the last reply to each prompt.
	lastReply := make(map[string]*message)
	for _, message := range messages {
		if message.v2 || message.kind != "assistant" {
			continue
		}
		if parent := agentdata.StringField(message.data, "parentID"); parent != "" {
			lastReply[parent] = message
		}
	}

	entries := make([]usage.Entry, 0)
	// 2.x: the prompt the session is working on, until an idle row ends it.
	var open *message
	var openAt time.Time
	var firstToken *int64

	for _, message := range messages {
		at, ok := messageTime(message, "created")
		if !ok {
			continue
		}
		base, ok := newEntry(source, session, message, usage.TokenUsage{})
		if !ok {
			continue
		}
		start := func(origin string) {
			entry := eventEntry(base, usage.EventKindPrompt, message.id, at)
			entry.Prompt = &usage.PromptTurn{PromptID: message.id, Origin: origin}
			entries = append(entries, entry)
		}

		switch {
		case !message.v2 && message.kind == "user":
			if isCompaction(message) {
				continue
			}
			start("")
			if end, ok := replyEnd(base, message.id, at, lastReply[message.id]); ok {
				entries = append(entries, end)
			}

		case message.v2 && message.kind == "user":
			start("")
			open, openAt, firstToken = message, at, nil

		case message.v2 && message.kind == "synthetic":
			// What a background subagent reports back sets the session
			// working again, as a prompt nobody typed. A fork's notice is
			// synthetic too, and starts nothing.
			if agentdata.StringField(agentdata.ObjectAt(message.data["metadata"]), "source") == "" {
				continue
			}
			start("task_notification")
			open, openAt, firstToken = message, at, nil

		case message.v2 && message.kind == "assistant":
			if open == nil || firstToken != nil {
				continue
			}
			if arrived, ok := messageTime(message, "firstToken"); ok && !arrived.Before(openAt) {
				ms := arrived.Sub(openAt).Milliseconds()
				firstToken = &ms
			}

		case message.v2 && message.kind == "idle":
			if open == nil {
				continue
			}
			entry := eventEntry(base, usage.EventKindPromptEnd, open.id, at)
			duration := at.Sub(openAt).Milliseconds()
			entry.Prompt = &usage.PromptTurn{
				PromptID:     open.id,
				Outcome:      idleOutcome(agentdata.StringField(message.data, "outcome")),
				DurationMS:   &duration,
				FirstTokenMS: firstToken,
			}
			entries = append(entries, entry)
			open, firstToken = nil, nil
		}
	}
	return entries
}

// isCompaction reports whether a 1.x user row is a /compact rather than a
// prompt. 2.x records the same thing as a row of its own kind.
func isCompaction(message *message) bool {
	for _, part := range message.parts {
		if agentdata.StringField(part, "type") == "compaction" {
			return true
		}
	}
	return false
}

// replyEnd builds a 1.x prompt's end from the last reply to it. A reply that
// stopped to call tools is not the end: the turn is still running, or its
// process died, and either way nothing says how it ended.
func replyEnd(from usage.Entry, promptID string, startedAt time.Time, reply *message) (usage.Entry, bool) {
	if reply == nil {
		return usage.Entry{}, false
	}
	at, ok := messageTime(reply, "completed")
	if !ok {
		return usage.Entry{}, false
	}
	outcome := ""
	if failure := agentdata.ObjectAt(reply.data["error"]); failure != nil {
		outcome = usage.PromptFailed
		if agentdata.StringField(failure, "name") == "MessageAbortedError" {
			outcome = usage.PromptAborted
		}
	} else if finish := agentdata.StringField(reply.data, "finish"); finish != "" && finish != "tool-calls" {
		outcome = usage.PromptCompleted
	}
	if outcome == "" {
		return usage.Entry{}, false
	}
	entry := eventEntry(from, usage.EventKindPromptEnd, promptID, at)
	duration := at.Sub(startedAt).Milliseconds()
	entry.Prompt = &usage.PromptTurn{PromptID: promptID, Outcome: outcome}
	if duration >= 0 {
		entry.Prompt.DurationMS = &duration
	}
	return entry, true
}

// idleOutcome maps what OpenCode says about how a session came to rest. An
// outcome it does not name, or one this does not know, is left unsaid.
func idleOutcome(outcome string) string {
	switch outcome {
	case "succeeded":
		return usage.PromptCompleted
	case "interrupted":
		return usage.PromptAborted
	case "failed", "error":
		return usage.PromptFailed
	}
	return ""
}
