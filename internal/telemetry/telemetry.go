// Package telemetry reports that this machine has Tokitoki installed and
// whether an API key is configured. This is the only signal the server gets
// about installs that never upload anything — without it, a user who installs
// and never configures a key is invisible.
//
// The ping carries an HMAC of the OS machine id (see machineid), the
// platform, the version, and one boolean. No hostname, no paths, no events.
// While no API key is configured it is anonymous. Once a key is set, the ping
// authenticates with it — the same Bearer header every upload already sends —
// so the server may tie the install to the account it already knows from
// those uploads; this reveals nothing the uploads have not.
// TOKITOKI_NO_TELEMETRY disables it entirely.
package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/buildinfo"
	"github.com/tokitoki-dev/tokitoki-cli/internal/machineid"
	"github.com/tokitoki-dev/tokitoki-cli/internal/store"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usagedb"
)

const (
	pingInterval = 24 * time.Hour
	pingTimeout  = 10 * time.Second
	stampKey     = "ping"

	// OptOutEnv disables the install ping when set to any non-empty value.
	OptOutEnv = "TOKITOKI_NO_TELEMETRY"
)

type payload struct {
	MachineID  string `json:"machine_id"`
	Platform   string `json:"platform"`
	Arch       string `json:"arch"`
	AppVersion string `json:"app_version"`
	HasAPIKey  bool   `json:"has_api_key"`
}

// MaybePing reports this install at most once per pingInterval across
// processes. The claim is made before the attempt, so network failures are
// throttled the same as successes. An install that never pinged pings
// immediately.
func MaybePing(logger *slog.Logger, baseURL string) {
	pingEvery(logger, baseURL, pingInterval)
}

// Ping reports this install now, ignoring the throttle, and resets it. Used
// after `set key`: the whole point of has_api_key is telling configured
// installs from abandoned ones, so the flip must not wait a day to arrive.
func Ping(logger *slog.Logger, baseURL string) {
	pingEvery(logger, baseURL, 0)
}

// pingEvery never reports failure to the caller: telemetry that can fail a
// user's command is worse than no telemetry.
func pingEvery(logger *slog.Logger, baseURL string, every time.Duration) {
	if os.Getenv(OptOutEnv) != "" {
		return
	}
	dir, err := store.InitializeDataDir()
	if err != nil {
		return
	}
	db, err := usagedb.Open(store.UsageDBPath(dir))
	if err != nil {
		return
	}
	due, err := db.Due(stampKey, every)
	_ = db.Close()
	if err != nil || !due {
		return
	}
	ping(logger, dir, baseURL)
}

func ping(logger *slog.Logger, dir, baseURL string) {
	apiKey := ""
	if fileStore, err := store.Open(dir); err == nil {
		if settings, err := fileStore.LoadSettings(); err == nil {
			apiKey = settings.APIKey
		}
	}
	hasKey := apiKey != ""

	body, err := json.Marshal(payload{
		MachineID:  machineid.ID(),
		Platform:   usage.NormalizeOS(runtime.GOOS),
		Arch:       runtime.GOARCH,
		AppVersion: buildinfo.Resolved(),
		HasAPIKey:  hasKey,
	})
	if err != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/telemetry/ping", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", buildinfo.UserAgent())
	// Same header the uploader sends: a configured install identifies itself,
	// so the admin funnel can name who each configured machine belongs to.
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		logger.Debug("tokitoki install ping failed", "error", err)
		return
	}
	resp.Body.Close()
}
