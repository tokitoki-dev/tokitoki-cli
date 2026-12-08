package usageupload

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/agent"
	"github.com/tokitoki-dev/tokitoki-cli/internal/buildinfo"
	"github.com/tokitoki-dev/tokitoki-cli/internal/config"
	"github.com/tokitoki-dev/tokitoki-cli/internal/machineid"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usagedb"
)

const (
	// queueBatchSize is the number of events per upload request. It must stay
	// at or below the server's per-batch limit (lib/ingest.ts
	// MAX_BATCH_EVENTS = 5000); one batch is one server-side transaction.
	// Larger batches reduce network round-trips and amortize HTTP overhead.
	queueBatchSize = 5000

	// uploadLease is how long a claimed batch stays claimed.
	//
	// It must outlast a healthy upload, or a batch still being sent would be
	// reclaimed and sent twice. Callers bound an upload by DefaultUploadTimeout
	// (2 minutes), so this leaves a wide margin above it: expiring early costs
	// duplicate round-trips on every slow upload, while expiring late costs
	// delay only when a process actually died. The asymmetry says round up.
	uploadLease = 5 * time.Minute
)

type Payload struct {
	BatchID string        `json:"batch_id"`
	Device  DevicePayload `json:"device"`
	Events  []Event       `json:"events"`
}

// DevicePayload labels which machine a batch came from. It is display metadata
// only — event identity is the content hash in Event.ID, and the server dedupes
// on (user, event id). Nothing here may affect whether an event is stored.
//
// The build that sent the batch — version, OS, architecture — is in the
// User-Agent header, which is where the server reads it.
type DevicePayload struct {
	Name string `json:"name,omitempty"`
}

type Event struct {
	ID string `json:"id"`
	// Provider is what produced the event: the agent, the editor, the app. It
	// is sent once, under the name the server's column has (server migration
	// 0078). Earlier CLIs also sent a source_provider field with the same value.
	Provider   string `json:"provider"`
	SourceType string `json:"source_type,omitempty"`
	EventKind  string `json:"event_kind,omitempty"`
	Timestamp  string `json:"timestamp"`
	// The machine's IANA zone ("Asia/Tokyo"), omitted when it cannot be
	// resolved — see usage.MachineTimezone. Never a fixed abbreviation like
	// "JST": those are ambiguous across regions and cannot be re-expanded.
	//
	// The UTC offset is deliberately not sent alongside it. Timestamp is an
	// absolute instant and this is a zone, so the offset at that instant —
	// including whether DST was in effect, and half-hour zones like
	// Australia/Lord_Howe — is a pure function of the two. Sending it as well
	// would be a second copy of a derived value, and the copy is what goes
	// stale when tzdata is corrected.
	Timezone  string `json:"timezone,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	// Project and Language are always set on an agent's or an editor's event
	// — "Unknown" when nothing could be named — and never on an app's, which
	// is about no project and no file (server migration 0078).
	Project         string `json:"project,omitempty"`
	ProjectPathHash string `json:"project_path_hash,omitempty"`
	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	Language        string `json:"language,omitempty"`
	OS              string `json:"os,omitempty"`
	Client          string `json:"client,omitempty"`
	ProviderVersion string `json:"provider_version,omitempty"`
	Entity          string `json:"entity,omitempty"`
	EntityType      string `json:"entity_type,omitempty"`
	Branch          string `json:"branch,omitempty"`
	// GitRemote is the project's git remote as the checkout has it, less any
	// credentials; the server keeps it on the project, not the event.
	GitRemote string `json:"git_remote,omitempty"`
	// No `editor` field: on a heartbeat it duplicated Provider and
	// Client, on an AI event it was never set, and the server stopped storing
	// it (server migration 0060). The server still accepts it from older CLIs.
	Category                 string             `json:"category,omitempty"`
	IsWrite                  *bool              `json:"is_write,omitempty"`
	LinesAdded               uint64             `json:"lines_added,omitempty"`
	LinesRemoved             uint64             `json:"lines_removed,omitempty"`
	Files                    []usage.FileChange `json:"files,omitempty"`
	Raw                      map[string]any     `json:"raw,omitempty"`
	InputTokens              uint64             `json:"input_tokens,omitempty"`
	OutputTokens             uint64             `json:"output_tokens,omitempty"`
	CachedInputTokens        uint64             `json:"cached_input_tokens,omitempty"`
	CacheCreationInputTokens uint64             `json:"cache_creation_input_tokens,omitempty"`
	// The TTL-tiered subsets of CacheCreationInputTokens (Anthropic only;
	// zero elsewhere). Absent and zero mean the same thing — no tokens in
	// that tier — so omitempty loses nothing.
	CacheCreation5mInputTokens uint64 `json:"cache_creation_5m_input_tokens,omitempty"`
	CacheCreation1hInputTokens uint64 `json:"cache_creation_1h_input_tokens,omitempty"`
	CacheReadInputTokens       uint64 `json:"cache_read_input_tokens,omitempty"`
	ReasoningOutputTokens      uint64 `json:"reasoning_output_tokens,omitempty"`
	TotalTokens                uint64 `json:"total_tokens,omitempty"`
	// Tool is the tool_call / tool_result payload. Sent as stored: no paths
	// in it to make relative, and nothing in it that identifies a machine.
	Tool *usage.ToolCall `json:"tool,omitempty"`
	// Prompt is the prompt / prompt_end payload. Ids and timings only.
	Prompt *usage.PromptTurn `json:"prompt,omitempty"`
}

type Response struct {
	OK        bool     `json:"ok"`
	BatchID   string   `json:"batch_id"`
	Accepted  []string `json:"accepted"`
	Duplicate []string `json:"duplicate"`
	Rejected  []Reject `json:"rejected"`
}

type Reject struct {
	ID     string `json:"id,omitempty"`
	Reason string `json:"reason"`
}

// Upload sends one batch of events to the server. Callers are expected to
// keep batches at or below queueBatchSize.
func Upload(ctx context.Context, settings agent.Settings, events []usage.Entry) (Response, error) {
	if len(events) == 0 {
		return Response{OK: true}, nil
	}
	return uploadBatch(ctx, settings, events)
}

// SyncPending uploads events queued in db, newest first, in batches. Priority order:
// 1. Never-attempted (pending)  - highest priority
// 2. Failed (with backoff)       - medium priority
// 3. Rejected                    - never retried (status stays rejected)
// 4. Uploaded/Duplicate          - ignored (already processed)
//
// SyncPending continues until all pending+failed events are sent or an error occurs.
func SyncPending(ctx context.Context, settings agent.Settings, db *usagedb.DB) error {
	return syncPending(ctx, settings, db, 0)
}

// SyncPendingBatches drains at most maxBatches batches instead of continuing
// until the queue is empty.
//
// A drain running beside a scan needs this: the scan keeps adding events, so
// an unbounded drain follows it down to whatever arrived in the last few
// milliseconds and spends a request on each handful. Stopping after a bounded
// number of batches lets the queue refill into full requests between passes.
func SyncPendingBatches(ctx context.Context, settings agent.Settings, db *usagedb.DB, maxBatches int) error {
	return syncPending(ctx, settings, db, maxBatches)
}

func syncPending(ctx context.Context, settings agent.Settings, db *usagedb.DB, maxBatches int) error {
	for sent := 0; maxBatches <= 0 || sent < maxBatches; sent++ {
		// Claiming rather than reading marks this batch as ours, so a second
		// uploader running at the same time takes a different one instead of
		// re-sending this.
		events, err := db.ClaimEvents(time.Now(), queueBatchSize, uploadLease)
		if err != nil {
			return err
		}
		if len(events) == 0 {
			return nil
		}

		response, err := uploadBatch(ctx, settings, events)
		if err != nil {
			// Upload error (network/timeout). Mark as failed with exponential backoff.
			// Will be retried next sync.
			if markErr := db.MarkEventsUploadFailed(eventIDs(events), err.Error()); markErr != nil {
				return errors.Join(err, markErr)
			}
			return err
		}

		slog.Info("usage batch uploaded", "events", len(events), "accepted", len(response.Accepted),
			"duplicate", len(response.Duplicate), "rejected", len(response.Rejected))

		// Accepted: newly inserted events (never seen before). Mark as uploaded.
		if len(response.Accepted) > 0 {
			if err := db.MarkEventsUploaded(response.Accepted); err != nil {
				return err
			}
		}

		// Duplicates are events the server already has: nothing was lost, so they
		// count as uploaded.
		if len(response.Duplicate) > 0 {
			if err := db.MarkEventsUploaded(response.Duplicate); err != nil {
				return err
			}
		}

		// Rejected events are data the server threw away. Recording them as
		// uploaded hid that: a server that refused every event from a whole
		// provider looked exactly like a successful sync, and the reason it gave
		// was discarded. They still are not retried — the queue keeps them as
		// rejected, with the server's reason, so the loss is visible.
		if len(response.Rejected) > 0 {
			reasons := make(map[string]string, len(response.Rejected))
			for _, rejected := range response.Rejected {
				if rejected.ID != "" {
					reasons[rejected.ID] = rejected.Reason
				}
			}
			if err := db.MarkEventsRejected(reasons); err != nil {
				return err
			}
			logRejections(response.Rejected)
		}

		// Sanity check: server must acknowledge every event as accepted/duplicate/rejected.
		// If not, it's a server bug or response parsing error.
		totalAcknowledged := len(response.Accepted) + len(response.Duplicate) + len(response.Rejected)
		if totalAcknowledged != len(events) {
			// Whatever went unaccounted for is still claimed. Releasing it
			// puts it back in the queue for the next pass; left alone it would
			// be invisible to both the pending count and the next claim until
			// its lease expired.
			releaseErr := db.ReleaseClaims(unacknowledged(events, response))
			return errors.Join(fmt.Errorf("usage upload incomplete: server acknowledged %d/%d events (accepted=%d, duplicate=%d, rejected=%d)",
				totalAcknowledged, len(events), len(response.Accepted), len(response.Duplicate), len(response.Rejected)), releaseErr)
		}
	}
	// Reached the batch limit with events still queued; the caller drains the
	// rest on its next pass.
	return nil
}

// logRejections reports what the server refused. Rejections repeat: a server
// that rejects one event from a provider rejects all of them, so the reasons
// are counted rather than printed one per event.
func logRejections(rejected []Reject) {
	counts := make(map[string]int, len(rejected))
	for _, r := range rejected {
		reason := strings.TrimSpace(r.Reason)
		if reason == "" {
			reason = "no reason given"
		}
		counts[reason]++
	}
	for reason, count := range counts {
		slog.Warn("usage events rejected by server", "reason", reason, "events", count)
	}
}

// unacknowledged returns the ids the server said nothing about — neither
// accepted, duplicate, nor rejected.
func unacknowledged(events []usage.Entry, response Response) []string {
	seen := make(map[string]bool, len(response.Accepted)+len(response.Duplicate)+len(response.Rejected))
	for _, id := range response.Accepted {
		seen[id] = true
	}
	for _, id := range response.Duplicate {
		seen[id] = true
	}
	for _, rejected := range response.Rejected {
		seen[rejected.ID] = true
	}

	missing := make([]string, 0)
	for _, event := range events {
		if event.ID != "" && !seen[event.ID] {
			missing = append(missing, event.ID)
		}
	}
	return missing
}

func eventIDs(events []usage.Entry) []string {
	ids := make([]string, 0, len(events))
	for _, event := range events {
		if event.ID != "" {
			ids = append(ids, event.ID)
		}
	}
	return ids
}

func uploadBatch(ctx context.Context, settings agent.Settings, events []usage.Entry) (Response, error) {
	payload := Payload{
		BatchID: "usage-" + time.Now().UTC().Format("20060102T150405.000000000Z"),
		Device: DevicePayload{
			Name: DeviceName(settings),
		},
		Events: make([]Event, 0, len(events)),
	}
	// A property of the machine, not of any one event, so it is resolved once
	// per upload rather than per event.
	zoneName := usage.MachineTimezone()
	for _, entry := range events {
		payload.Events = append(payload.Events, convertEvent(entry, zoneName))
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return Response{}, err
	}

	// Compress the payload with gzip to reduce network bandwidth.
	var compressedBody bytes.Buffer
	gzipWriter := gzip.NewWriter(&compressedBody)
	if _, err := gzipWriter.Write(body); err != nil {
		return Response{}, fmt.Errorf("gzip compression failed: %w", err)
	}
	if err := gzipWriter.Close(); err != nil {
		return Response{}, fmt.Errorf("gzip close failed: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadEndpoint(), &compressedBody)
	if err != nil {
		return Response{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("User-Agent", buildinfo.UserAgent())
	// Which machine is uploading. The server decides whose workspace a
	// machine's events belong to, and the hostname in the body cannot answer
	// that: it is a label the user may rename or share between two machines.
	machineid.SetHeader(req)
	if settings.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+settings.APIKey)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return Response{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return Response{}, &StatusError{Code: resp.StatusCode, Status: resp.Status, Detail: strings.TrimSpace(string(detail))}
	}

	var decoded Response
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return Response{}, err
	}
	return decoded, nil
}

// StatusError is an upload the server answered with something other than 2xx.
//
// It is a type, not just text, because callers treat it differently from
// every other failure: the server saw this request and has its own record of
// what went wrong, so on this side it is a warning to retry past, not a fault
// in the install. The text is unchanged from when it was a plain error — it is
// what the queue stores as last_error.
type StatusError struct {
	Code   int
	Status string
	Detail string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("usage upload failed: server returned %s: %s", e.Status, e.Detail)
}

func uploadEndpoint() string {
	return BaseURL() + "/api/usage-events/batch"
}

// BaseURL is the Tokitoki server every subsystem talks to — usage uploads and
// update checks alike: config.ServerURL, which is production unless the data
// directory's config/server_url names another. Nothing in the environment
// changes it.
func BaseURL() string {
	return strings.TrimRight(strings.TrimSpace(config.ServerURL), "/")
}

// convertEvent maps one loaded entry onto the wire format.
//
// `zoneName` is this machine's IANA zone, or "" when it could not be resolved.
// It is passed in rather than looked up here so the lookup happens once per
// upload instead of once per event.
//
// A caveat worth stating plainly, because the field name cannot: the agent logs
// this reads store their timestamps in UTC, so the zone an event was *recorded*
// in is not recoverable from them. What is reported is the zone of the machine
// doing the reading. For the ordinary case — you code and upload on the same
// laptop — those are the same thing. For a backfill of logs copied from another
// machine, or from a machine you have since moved, they are not, and the server
// should treat this as "where the user was, approximately" rather than as an
// exact per-event fact.
func convertEvent(entry usage.Entry, zoneName string) Event {
	return Event{
		ID:              entry.ID,
		Provider:        string(entry.Provider),
		SourceType:      entry.SourceType,
		EventKind:       entry.EventKind,
		Timestamp:       entry.Timestamp.UTC().Format(time.RFC3339Nano),
		Timezone:        zoneName,
		SessionID:       entry.SessionID,
		Project:         entry.Project,
		ProjectPathHash: hashProjectPath(entry.ProjectPath),
		Model:           entry.Model,
		ReasoningEffort: entry.ReasoningEffort,
		// As queued: the queue already spells a missing language "Unknown".
		Language:                   entry.Language,
		OS:                         entry.OS,
		Client:                     entry.Client,
		ProviderVersion:            entry.ProviderVersion,
		Entity:                     relativeEntity(entry.ProjectPath, entry.Entity),
		EntityType:                 entry.EntityType,
		Branch:                     entry.Branch,
		GitRemote:                  entry.GitRemote,
		Category:                   entry.Category,
		IsWrite:                    entry.IsWrite,
		LinesAdded:                 entry.LinesAdded,
		LinesRemoved:               entry.LinesRemoved,
		Files:                      relativeFiles(entry.ProjectPath, entry.Files),
		Raw:                        entry.Raw,
		InputTokens:                entry.Usage.InputTokens,
		OutputTokens:               entry.Usage.OutputTokens,
		CachedInputTokens:          entry.Usage.CachedInputTokens,
		CacheCreationInputTokens:   entry.Usage.CacheCreationInputTokens,
		CacheCreation5mInputTokens: entry.Usage.CacheCreation5mInputTokens,
		CacheCreation1hInputTokens: entry.Usage.CacheCreation1hInputTokens,
		CacheReadInputTokens:       entry.Usage.CacheReadInputTokens,
		ReasoningOutputTokens:      entry.Usage.ReasoningOutputTokens,
		TotalTokens:                entry.Usage.TotalTokens,
		Tool:                       entry.Tool,
		Prompt:                     entry.Prompt,
	}
}

// HostnameEnv overrides the machine label for this process. It outranks the
// stored override because it is the only handle in the environments that
// need one: a container or CI runner whose os.Hostname() is a random id and
// whose data directory does not outlive the job.
const HostnameEnv = "TOKITOKI_HOSTNAME"

// DeviceName is the label this machine's uploads carry — the machine
// dimension on the dashboard. It only ever travels to the user's own server.
//
// An override is used verbatim: a name someone chose is the name. The system
// hostname is cut at its first dot, because what follows is the network, not
// the machine — macOS reports "studio.lan" on one Wi-Fi and "studio.local"
// on the next, and a Linux box configured with an FQDN reports the domain
// too — and one machine must not become three slices. "" when nothing names
// the machine; the server shows that as unknown, which beats a name that is
// not one.
func DeviceName(settings agent.Settings) string {
	for _, name := range []string{os.Getenv(HostnameEnv), settings.Hostname} {
		if name = strings.TrimSpace(name); name != "" {
			return name
		}
	}
	name, _ := os.Hostname()
	name, _, _ = strings.Cut(name, ".")
	return strings.TrimSpace(name)
}

func hashProjectPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:])
}

// relativeEntity strips the local filesystem prefix from an entity path for
// the same reason the project path is uploaded as a hash: the server sees the
// file's place inside the project, never the machine's directory layout.
func relativeEntity(projectPath, entity string) string {
	entity = strings.TrimSpace(entity)
	if entity == "" {
		return ""
	}
	if projectPath = strings.TrimSpace(projectPath); projectPath != "" {
		if rel, err := filepath.Rel(projectPath, entity); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.Base(entity)
}

// relativeFiles applies the same machine-layout stripping to the per-file
// breakdown that relativeEntity applies to the entity.
func relativeFiles(projectPath string, files []usage.FileChange) []usage.FileChange {
	if len(files) == 0 {
		return nil
	}
	out := make([]usage.FileChange, len(files))
	for i, file := range files {
		out[i] = file
		out[i].Path = relativeEntity(projectPath, file.Path)
	}
	return out
}
