package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/tokitoki-dev/tokitoki-cli/internal/client"
	"github.com/tokitoki-dev/tokitoki-cli/internal/recap"
	"github.com/tokitoki-dev/tokitoki-cli/internal/store"
	machinezone "github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usagedb"
)

const wrapUsage = `Usage: tokitoki wrap [OPTIONS]

Writes your developer year in review — the same page the Tokitoki web app
writes — as one HTML file, from the events on this machine and with your own
model. Nothing is sent to Tokitoki; the events and the prompt go only to the
model API you choose.

Model (flags win over the environment):
  --provider anthropic|openai   TOKITOKI_WRAP_PROVIDER   (default: from the URL and model)
  --base-url URL                TOKITOKI_WRAP_BASE_URL   (default: the provider's own API)
  --model ID                    TOKITOKI_WRAP_MODEL      (default for anthropic: %s)
                                TOKITOKI_WRAP_API_KEY    (or ANTHROPIC_API_KEY / OPENAI_API_KEY)
                                TOKITOKI_WRAP_MAX_TOKENS the longest answer (default 64000 / 32000)
                                TOKITOKI_WRAP_EXTRA_BODY JSON added to each OpenAI-compatible request

  openai is any OpenAI-compatible API: OpenAI, DeepSeek, Sakura AI Engine,
  OpenRouter, a local Ollama or LM Studio (no key needed on localhost).

Recap:
  --lang zh|zh-TW|ja|en         the page's language (default: the system's)
  --theme KEY                   which recap, e.g. year-2026 (default: this year's)
  --out FILE                    where to write it (default: tokitoki-wrapped-<year>.html)
  --name NAME                   the name on the closing card (default: git user.name)
  --timezone ZONE               your IANA timezone (default: this machine's)
  --no-scan                     skip reading the newest agent logs first
  --dry-run                     work out the data and stop before the model

Examples:
  TOKITOKI_WRAP_API_KEY=sk-ant-... tokitoki wrap
  tokitoki wrap --base-url https://api.ai.sakura.ad.jp/v1 --model preview/DeepSeek-V4.1-Flash-1017
  tokitoki wrap --base-url http://localhost:11434/v1 --model qwen3-coder
`

func runWrap(args []string) int {
	flags := flag.NewFlagSet("tokitoki wrap", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flags.Usage = func() { fmt.Fprintf(os.Stderr, wrapUsage, recap.DefaultAnthropicModel) }
	provider := flags.String("provider", "", "")
	baseURL := flags.String("base-url", "", "")
	model := flags.String("model", "", "")
	lang := flags.String("lang", "", "")
	theme := flags.String("theme", "", "")
	out := flags.String("out", "", "")
	name := flags.String("name", "", "")
	timezone := flags.String("timezone", "", "")
	noScan := flags.Bool("no-scan", false, "")
	dryRun := flags.Bool("dry-run", false, "")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "tokitoki wrap does not accept positional arguments (see tokitoki wrap --help)")
		return 2
	}

	locale, err := recapLocale(*lang)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	zone := *timezone
	if zone == "" {
		zone = machinezone.MachineTimezone()
	}
	if zone == "" {
		zone = "UTC"
	}

	var modelConfig recap.ModelConfig
	if !*dryRun {
		modelConfig, err = recap.ModelFromEnv(*provider, *baseURL, *model)
		if err != nil {
			fmt.Fprintf(os.Stderr, "tokitoki wrap: %v\n\n", err)
			fmt.Fprintf(os.Stderr, wrapUsage, recap.DefaultAnthropicModel)
			return 2
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	logger := defaultLogger()
	if !*noScan {
		// The newest work is still in the agents' own logs until a sync reads
		// it: read it now, into the local queue, uploading nothing.
		c, err := client.New(client.Options{Logger: logger})
		if err == nil {
			if err := c.Scan(client.SyncOptions{ProviderDirs: client.DefaultProviderDirs()}); err != nil && !errors.Is(err, client.ErrNoScanDirectories) {
				fmt.Fprintf(os.Stderr, "Reading the newest agent logs failed (%v); going on with what is stored.\n", err)
			}
		}
	}

	dataDir, err := store.InitializeDataDir()
	if err != nil {
		return fail(logger, err)
	}
	db, err := usagedb.Open(store.UsageDBPath(dataDir))
	if err != nil {
		return fail(logger, err)
	}
	defer db.Close()

	username, fullName := recapIdentity()
	if *name != "" {
		fullName = *name
	}
	res, err := recap.Write(ctx, db, recap.Options{
		Theme:    *theme,
		Locale:   locale,
		Out:      *out,
		Name:     fullName,
		Username: username,
		Timezone: zone,
		Model:    modelConfig,
		DryRun:   *dryRun,
		Log:      os.Stderr,
	})
	if err != nil {
		if errors.Is(err, recap.ErrNotEnoughData) {
			fmt.Fprintf(os.Stderr, "tokitoki wrap: %v\nA wrap needs at least 7 active days and 5 active hours on this machine.\n", err)
			return 1
		}
		fmt.Fprintf(os.Stderr, "tokitoki wrap: %v\n", err)
		return 1
	}
	if *dryRun {
		fmt.Fprintf(os.Stderr, "Enough data for %s: %d sections can be drawn; the card's role is %s.\n", res.Theme, len(res.Ready.Drawn), res.Role)
		return 0
	}
	path := res.Path
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	fmt.Fprintf(os.Stderr, "Written by %s (%d tokens in, %d out).\n", res.Model, res.InputTokens, res.OutputTokens)
	fmt.Println(path)
	return 0
}

// recapLocale is the page's language: the flag, else the system's — an
// explicit LC_ALL or LC_MESSAGES first, then the language the OS itself is
// shown in (macOS, Windows), then $LANGUAGE and $LANG.
func recapLocale(flagValue string) (string, error) {
	if flagValue != "" {
		if l := pageLocale(flagValue); l != "" {
			return l, nil
		}
		return "", fmt.Errorf("--lang %q: zh, zh-TW, ja or en", flagValue)
	}
	candidates := []string{os.Getenv("LC_ALL"), os.Getenv("LC_MESSAGES"), osLanguage(),
		strings.SplitN(os.Getenv("LANGUAGE"), ":", 2)[0], os.Getenv("LANG")}
	for _, v := range candidates {
		if v == "" || v == "C" || v == "POSIX" || strings.HasPrefix(v, "C.") {
			continue
		}
		// The system's language decides, even one the recap is not written
		// in: that one gets English.
		if l := pageLocale(v); l != "" {
			return l, nil
		}
		return "en", nil
	}
	return "en", nil
}

// pageLocale is the recap language a locale name asks for ("zh_CN.UTF-8",
// "zh-Hant-TW", "ja-JP"), or "" for one it is not written in.
func pageLocale(name string) string {
	v := strings.ToLower(strings.NewReplacer("_", "-").Replace(strings.SplitN(strings.SplitN(name, ".", 2)[0], "@", 2)[0]))
	switch {
	case v == "zh-tw" || v == "zh-hk" || v == "zh-mo" || strings.HasPrefix(v, "zh-hant") ||
		strings.HasPrefix(v, "zh-tw-") || strings.HasPrefix(v, "zh-hk-"):
		return "zh-TW"
	case v == "zh" || strings.HasPrefix(v, "zh-"):
		return "zh"
	case v == "ja" || strings.HasPrefix(v, "ja-"):
		return "ja"
	case v == "en" || strings.HasPrefix(v, "en-"):
		return "en"
	}
	return ""
}

// recapIdentity is who signs the card: their git name, else the OS user.
func recapIdentity() (username, name string) {
	if u, err := user.Current(); err == nil {
		username = u.Username
		name = strings.TrimSpace(strings.SplitN(u.Name, ",", 2)[0])
	}
	if out, err := exec.Command("git", "config", "--global", "user.name").Output(); err == nil {
		if n := strings.TrimSpace(string(out)); n != "" {
			name = n
		}
	}
	if username == "" {
		username = "me"
	}
	return username, name
}
