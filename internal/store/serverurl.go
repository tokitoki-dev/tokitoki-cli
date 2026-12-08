package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tokitoki-dev/tokitoki-cli/internal/config"
)

// ServerURLFile, under the data directory's config/, names the server this
// install reports to in place of production: one URL, nothing else, like
// api_key beside it. A development or test install writes it; a user's
// install has none.
const ServerURLFile = "server_url"

// ServerURLOverride returns the server dataDir's config/server_url names, or
// "" when there is no such file or it is empty. A file that names something
// other than an http(s) URL is an error, not a fall back to production: who
// wrote it meant to report somewhere else.
func ServerURLOverride(dataDir string) (string, error) {
	path := filepath.Join(dataDir, configDirName, ServerURLFile)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	value := strings.TrimSpace(string(raw))
	if value == "" {
		return "", nil
	}
	if err := config.ValidServerURL(value); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return value, nil
}
