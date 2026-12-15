// Package recap writes the developer year in review — the same page the
// web app writes — on this machine, from the local event queue and with the
// user's own model: no account, and nothing sent to Tokitoki.
//
// The data is worked out here (data.go, from the rules the server stores
// and reads events by); everything else is the web app's own code, bundled
// (engine.go): the prompt, the write-and-review loop, the pictures filled
// from the data, and the page served around the model's HTML. The page is
// one self-contained HTML file; it has no share button, being a file.
package recap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/usagedb"
)

// Options is one recap to write.
type Options struct {
	// Theme is the recap's key ("year-2026"); empty for the current one.
	Theme string
	// Locale is the page's language: zh, zh-TW, ja or en.
	Locale string
	// Out is the file to write.
	Out string
	// Name and Username sign the closing card.
	Name, Username string
	// Timezone is the reader's IANA zone.
	Timezone string
	Model    ModelConfig
	// DryRun works out the data and stops before the model.
	DryRun bool
	// Log hears progress, a line at a time.
	Log io.Writer
}

// Result is what was written.
type Result struct {
	Path         string
	Theme        string
	Model        string
	InputTokens  int
	OutputTokens int
	Ready        Readiness
	Role         string
}

// Readiness is the bundle's recapReadiness: is there enough data.
type Readiness struct {
	OK          bool     `json:"ok"`
	Reason      *string  `json:"reason"`
	ActiveDays  int      `json:"activeDays"`
	ActiveHours float64  `json:"activeHours"`
	Drawn       []string `json:"drawn"`
}

// ErrNotEnoughData is a recap there is too little data for.
var ErrNotEnoughData = errors.New("not enough data for a recap")

type theme struct {
	Key      string `json:"key"`
	Headline string `json:"headline"`
	From     string `json:"from"`
	To       string `json:"to"`
}

// Write writes one recap.
func Write(ctx context.Context, db *usagedb.DB, opts Options) (Result, error) {
	logf := func(format string, args ...any) {
		if opts.Log != nil {
			fmt.Fprintf(opts.Log, format+"\n", args...)
		}
	}
	turns := 0
	engine, err := NewEngine(func(req Completion) (Turn, error) {
		turns++
		if turns == 1 {
			logf("Writing the page with %s (this takes a few minutes)…", opts.Model.Model)
		} else {
			logf("Rewriting it (round %d)…", turns)
		}
		started := time.Now()
		turn, err := opts.Model.Complete(ctx, req)
		if err == nil {
			logf("  answered in %s: %d tokens in, %d out", time.Since(started).Round(time.Second), turn.InputTokens, turn.OutputTokens)
		}
		return turn, err
	}, func(line string) { logf("  sent back: %s", clip(line, 300)) })
	if err != nil {
		return Result{}, err
	}

	loc, err := time.LoadLocation(opts.Timezone)
	if err != nil {
		return Result{}, fmt.Errorf("timezone %q: %w", opts.Timezone, err)
	}
	now := time.Now()
	today := now.In(loc).Format("2006-01-02")

	var themes []theme
	if err := engine.call("themes", nil, &themes); err != nil {
		return Result{}, err
	}
	t, err := pickTheme(themes, opts.Theme, today)
	if err != nil {
		return Result{}, err
	}
	if opts.Out == "" {
		opts.Out = "tokitoki-wrapped-" + strings.TrimPrefix(t.Key, "year-") + ".html"
	}

	collector := NewCollector()
	if err := db.EachPayload(func(p []byte) error { collector.Add(p); return nil }); err != nil {
		return Result{}, fmt.Errorf("read the local events: %w", err)
	}
	events := collector.Events()
	logf("Read %d local events.", len(events.Events))

	var win struct {
		From    string  `json:"from"`
		To      string  `json:"to"`
		Country *string `json:"country"`
	}
	if err := engine.call("window", map[string]any{"theme": t.Key, "timezone": opts.Timezone, "today": today}, &win); err != nil {
		return Result{}, err
	}
	holidays := "none"
	if win.Country != nil {
		holidays = *win.Country
	}
	logf("Language %s; timezone %s, so %s holidays.", opts.Locale, opts.Timezone, holidays)
	reader := Reader{Location: loc, Country: win.Country, Locale: opts.Locale, Today: today, UTCToday: now.UTC().Format("2006-01-02")}
	data, err := Data(events, reader, engine, Window{From: win.From, To: win.To})
	if err != nil {
		return Result{}, err
	}
	res := Result{Theme: t.Key}
	if err := engine.call("readiness", map[string]any{"data": data, "locale": opts.Locale}, &res.Ready); err != nil {
		return res, err
	}
	logf("%s to %s: %.1f active hours over %d days.", win.From, win.To, res.Ready.ActiveHours, res.Ready.ActiveDays)
	if !res.Ready.OK {
		reason := ""
		if res.Ready.Reason != nil {
			reason = *res.Ready.Reason
		}
		return res, fmt.Errorf("%w: %s", ErrNotEnoughData, strings.TrimPrefix(reason, "not enough data: "))
	}
	persona := data["get_persona"].(Persona)
	if err := engine.call("role", persona.Signals, &res.Role); err != nil {
		return res, err
	}
	if opts.DryRun {
		return res, nil
	}

	memberSince := t.From
	if len(events.Events) > 0 {
		if first := events.Events[0].At.In(loc).Format("2006-01-02"); first > memberSince {
			memberSince = first
		}
	}
	var name any
	if opts.Name != "" {
		name = opts.Name
	}
	var prompt string
	if err := engine.call("prompt", map[string]any{
		"theme": t.Key, "locale": opts.Locale, "timezone": opts.Timezone, "today": today,
		"name": name, "memberSince": memberSince, "data": data,
	}, &prompt); err != nil {
		return res, err
	}
	var written struct {
		HTML         *string  `json:"html"`
		Problem      *string  `json:"problem"`
		Rejected     *string  `json:"rejected"`
		Repairs      []string `json:"repairs"`
		Model        string   `json:"model"`
		InputTokens  int      `json:"inputTokens"`
		OutputTokens int      `json:"outputTokens"`
	}
	if err := engine.call("write", map[string]any{
		"theme": t.Key, "locale": opts.Locale, "timezone": opts.Timezone, "prompt": prompt, "data": data,
	}, &written); err != nil {
		return res, err
	}
	res.Model, res.InputTokens, res.OutputTokens = written.Model, written.InputTokens, written.OutputTokens
	if written.HTML == nil {
		problem := "the page did not pass review"
		if written.Problem != nil {
			problem = *written.Problem
		}
		if written.Rejected != nil {
			draft := strings.TrimSuffix(opts.Out, filepath.Ext(opts.Out)) + ".rejected.html"
			if os.WriteFile(draft, []byte(*written.Rejected), 0o644) == nil {
				logf("The last draft is in %s.", draft)
			}
		}
		return res, fmt.Errorf("the model's page did not pass review: %s", clip(problem, 600))
	}
	var page string
	if err := engine.call("serve", map[string]any{
		"html": *written.HTML, "theme": t.Key, "role": res.Role,
		"seed": seed(opts.Username, t.Key), "name": first(opts.Name, opts.Username), "username": opts.Username,
	}, &page); err != nil {
		return res, err
	}
	if dir := filepath.Dir(opts.Out); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return res, err
		}
	}
	if err := os.WriteFile(opts.Out, []byte(page), 0o644); err != nil {
		return res, err
	}
	res.Path = opts.Out
	return res, nil
}

// pickTheme is the theme asked for, or the one today falls in, or the latest.
func pickTheme(themes []theme, key, today string) (theme, error) {
	if len(themes) == 0 {
		return theme{}, errors.New("the recap bundle has no themes")
	}
	if key != "" {
		for _, t := range themes {
			if t.Key == key {
				return t, nil
			}
		}
		keys := []string{}
		for _, t := range themes {
			keys = append(keys, t.Key)
		}
		return theme{}, fmt.Errorf("no recap %q (there is %s)", key, strings.Join(keys, ", "))
	}
	for _, t := range themes {
		if t.From <= today && today <= t.To {
			return t, nil
		}
	}
	latest := themes[0]
	for _, t := range themes[1:] {
		if t.To > latest.To {
			latest = t
		}
	}
	return latest, nil
}

// seed stands in for the server's recap id and email: it picks the
// persona's line, the face and the character, the same each time for one
// person's recap.
func seed(username, theme string) string {
	sum := sha256.Sum256([]byte(username + "\x00" + theme))
	return hex.EncodeToString(sum[:8])
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
