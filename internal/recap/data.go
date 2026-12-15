package recap

import (
	"math"
	"sort"
	"strings"
	"time"
)

// The recap's data, worked out from the local events: each of the web
// app's data tools (tokitoki-nextjs lib/recap/tools.ts) as a function here,
// answering with the same object the tool returns, field for field, so the
// bundle reads it exactly as it reads the server's. The SQL there is the
// specification; each function below names the query it follows.
//
// Time is active time by the one idle rule: within a local day, the gap
// since the previous event counts when it is at most idleTimeout, and each
// active day gets dayFloor once. Sums are kept in milliseconds, exactly, as
// the database keeps them exact, and rounded only where the tool rounds.

const (
	idleTimeoutMS = 15 * 60 * 1000
	dayFloorMS    = 60 * 1000
)

// Window is the span the data is read over: ISO dates, inclusive.
type Window struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// Helpers are what the data needs from the bundle: the holidays in a window
// and which languages people code in, as the web app decides them.
type Helpers interface {
	Holidays(country *string, locale, from, to string) ([]Holiday, error)
	CodeLanguages(names []string) ([]string, error)
}

// Holiday is one day of lib/recap/holidays.ts's holidaysBetween.
type Holiday struct {
	Date string `json:"date"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// Reader is whose data it is: their zone, country and the page's locale.
type Reader struct {
	Location *time.Location
	Country  *string
	Locale   string
	// Today is the reader's date now, the end of a window still running.
	Today string
	// UTCToday is today's date in UTC, which get_monthly compares months with.
	UTCToday string
}

// row is one event of the window with its credited milliseconds: cr in
// tools.ts.
type row struct {
	*Event
	local time.Time
	day   string
	gap   int64 // -1 for the day's first event (NULL)
	ms    int64
}

type data struct {
	events *Events
	reader Reader
	help   Helpers
}

// bounds are a window's first and last instants in the reader's zone.
func (d *data) bounds(w Window) (time.Time, time.Time) {
	from, _ := time.ParseInLocation("2006-01-02", w.From, d.reader.Location)
	to, _ := time.ParseInLocation("2006-01-02", w.To, d.reader.Location)
	return from, to.AddDate(0, 0, 1)
}

func (d *data) inWindow(at time.Time, w Window) bool {
	from, to := d.bounds(w)
	return !at.Before(from) && at.Before(to)
}

// credited is the CTE every tool builds on.
func (d *data) credited(w Window) []row {
	var rows []row
	lastByDay := map[string]time.Time{}
	for i := range d.events.Events {
		e := &d.events.Events[i]
		if !d.inWindow(e.At, w) {
			continue
		}
		local := e.At.In(d.reader.Location)
		day := local.Format("2006-01-02")
		r := row{Event: e, local: local, day: day, gap: -1}
		if prev, ok := lastByDay[day]; ok {
			r.gap = e.At.Sub(prev).Milliseconds()
			if r.gap <= idleTimeoutMS {
				r.ms = r.gap
			}
		}
		lastByDay[day] = e.At
		rows = append(rows, r)
	}
	return rows
}

// hours and pct round as tools.ts does (Math.round: half up).
func hours(ms int64) float64 {
	return math.Floor(float64(ms)/1000/3600*10+0.5) / 10
}

func hoursF(seconds float64) float64 { return math.Floor(seconds/3600*10+0.5) / 10 }

func pct(part, whole float64) int {
	if whole <= 0 {
		return 0
	}
	return int(math.Floor(part/whole*100 + 0.5))
}

func round1(x float64) float64 { return math.Floor(x*10+0.5) / 10 }

// tally sums milliseconds by key, keeping keys in the order first seen.
type tally struct {
	keys []string
	ms   map[string]int64
}

func newTally() *tally { return &tally{ms: map[string]int64{}} }

func (t *tally) add(key string, ms int64) {
	if _, ok := t.ms[key]; !ok {
		t.keys = append(t.keys, key)
	}
	t.ms[key] += ms
}

// top is the key with the most time (the first, on a tie); "" for none.
func (t *tally) top() string {
	best, bestMS := "", int64(-1)
	for _, k := range t.keys {
		if t.ms[k] > bestMS {
			best, bestMS = k, t.ms[k]
		}
	}
	return best
}

// sorted is the keys by time, most first; ties keep their order.
func (t *tally) sorted() []string {
	keys := append([]string(nil), t.keys...)
	sort.SliceStable(keys, func(i, j int) bool { return t.ms[keys[i]] > t.ms[keys[j]] })
	return keys
}

// dayTotals is days with their floor: the days CTE.
func dayTotals(rows []row) *tally {
	t := newTally()
	for _, r := range rows {
		t.add(r.day, r.ms)
	}
	for _, k := range t.keys {
		t.ms[k] += dayFloorMS
	}
	return t
}

func isoDow(day string) int {
	t, _ := time.Parse("2006-01-02", day)
	wd := int(t.Weekday())
	if wd == 0 {
		return 7
	}
	return wd
}

func clock(t time.Time) string { return t.Format("15:04") }

// timeOfDay orders by local::time.
func timeOfDay(t time.Time) time.Duration {
	return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute +
		time.Duration(t.Second())*time.Second + time.Duration(t.Nanosecond())
}

func daysBetween(a, b string) int {
	ta, _ := time.Parse("2006-01-02", a)
	tb, _ := time.Parse("2006-01-02", b)
	return int(tb.Sub(ta).Hours() / 24)
}

func strp(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ---- get_overview ---------------------------------------------------------

type DateHours struct {
	Date  string  `json:"date"`
	Hours float64 `json:"hours"`
}

type Overview struct {
	Window            Window     `json:"window"`
	ActiveHours       float64    `json:"active_hours"`
	ActiveDays        int        `json:"active_days"`
	LongestStreakDays int        `json:"longest_streak_days"`
	BusiestDay        *DateHours `json:"busiest_day"`
	FirstActiveDay    *string    `json:"first_active_day"`
	LastActiveDay     *string    `json:"last_active_day"`
	Projects          int        `json:"projects"`
	Languages         int        `json:"languages"`
	AITokens          int64      `json:"ai_tokens"`
	LinesAdded        int64      `json:"lines_added"`
	LinesRemoved      int64      `json:"lines_removed"`
}

func (d *data) overview(w Window) Overview {
	rows := d.credited(w)
	days := dayTotals(rows)
	o := Overview{Window: w, ActiveDays: len(days.keys)}
	var total int64
	for _, k := range days.keys {
		total += days.ms[k]
	}
	o.ActiveHours = hours(total)
	if len(days.keys) > 0 {
		busiest := days.top()
		o.BusiestDay = &DateHours{Date: busiest, Hours: hours(days.ms[busiest])}
		sortedDays := append([]string(nil), days.keys...)
		sort.Strings(sortedDays)
		o.FirstActiveDay = strp(sortedDays[0])
		o.LastActiveDay = strp(sortedDays[len(sortedDays)-1])
		run, best := 0, 0
		for i, day := range sortedDays {
			if i > 0 && daysBetween(sortedDays[i-1], day) == 1 {
				run++
			} else {
				run = 1
			}
			best = max(best, run)
		}
		o.LongestStreakDays = best
	}
	projects, languages := map[string]bool{}, map[string]bool{}
	for _, r := range rows {
		projects[r.Project] = true
		if r.Language != "Unknown" {
			languages[r.Language] = true
		}
		o.AITokens += r.TotalTokens
		o.LinesAdded += r.LinesAdded
		o.LinesRemoved += r.LinesRemoved
	}
	o.Projects, o.Languages = len(projects), len(languages)
	return o
}

// ---- get_rhythm -----------------------------------------------------------

type HourHours struct {
	Hour  int     `json:"hour"`
	Hours float64 `json:"hours"`
}

type WeekdayHours struct {
	Weekday string  `json:"weekday"`
	Hours   float64 `json:"hours"`
}

type TimeDate struct {
	Time string `json:"time"`
	Date string `json:"date"`
}

type Rhythm struct {
	Window        Window         `json:"window"`
	ByHour        []HourHours    `json:"by_hour"`
	ByWeekday     []WeekdayHours `json:"by_weekday"`
	NightSharePct int            `json:"night_share_pct"`
	LatestNight   *TimeDate      `json:"latest_night"`
}

func (d *data) rhythm(w Window) Rhythm {
	rows := d.credited(w)
	var byHour [24]int64
	var byDow [8]int64
	for _, r := range rows {
		byHour[r.local.Hour()] += r.ms
		byDow[isoDow(r.day)] += r.ms
	}
	var total, night int64
	for h, ms := range byHour {
		total += ms
		if h >= 22 || h < 4 {
			night += ms
		}
	}
	out := Rhythm{Window: w, NightSharePct: pct(float64(night)/1000, float64(total)/1000)}
	for h := 0; h < 24; h++ {
		out.ByHour = append(out.ByHour, HourHours{Hour: h, Hours: hours(byHour[h])})
	}
	for i, name := range []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"} {
		out.ByWeekday = append(out.ByWeekday, WeekdayHours{Weekday: name, Hours: hours(byDow[i+1])})
	}
	out.LatestNight = latest(rows)
	return out
}

// latest is the latest moment before 05:00, by time of day.
func latest(rows []row) *TimeDate {
	var best *row
	for i := range rows {
		r := &rows[i]
		if r.local.Hour() >= 5 {
			continue
		}
		if best == nil || timeOfDay(r.local) > timeOfDay(best.local) {
			best = r
		}
	}
	if best == nil {
		return nil
	}
	return &TimeDate{Time: clock(best.local), Date: best.day}
}

// earliest is the earliest moment from 05:00 on, by time of day.
func earliest(rows []row) *TimeDate {
	var best *row
	for i := range rows {
		r := &rows[i]
		if r.local.Hour() < 5 {
			continue
		}
		if best == nil || timeOfDay(r.local) < timeOfDay(best.local) {
			best = r
		}
	}
	if best == nil {
		return nil
	}
	return &TimeDate{Time: clock(best.local), Date: best.day}
}

// ---- get_daily ------------------------------------------------------------

type Daily struct {
	Window Window      `json:"window"`
	Days   []DateHours `json:"days"`
}

func (d *data) daily(w Window) Daily {
	days := dayTotals(d.credited(w))
	keys := append([]string(nil), days.keys...)
	sort.Strings(keys)
	out := Daily{Window: w, Days: []DateHours{}}
	for _, k := range keys {
		out.Days = append(out.Days, DateHours{Date: k, Hours: hours(days.ms[k])})
	}
	return out
}

// ---- get_monthly ----------------------------------------------------------

type Month struct {
	Month       string  `json:"month"`
	Hours       float64 `json:"hours"`
	TopProject  *string `json:"top_project"`
	TopLanguage *string `json:"top_language"`
}

type MonthHours struct {
	Month string  `json:"month"`
	Hours float64 `json:"hours"`
}

type MonthContrast struct {
	Busiest  MonthHours `json:"busiest"`
	Quietest MonthHours `json:"quietest"`
	Times    float64    `json:"times"`
}

type Monthly struct {
	Window            Window         `json:"window"`
	Months            []Month        `json:"months"`
	BusiestVsQuietest *MonthContrast `json:"busiest_vs_quietest"`
}

func (d *data) monthly(w Window) Monthly {
	rows := d.credited(w)
	months := newTally()
	projects := map[string]*tally{}
	languages := map[string]*tally{}
	for _, r := range rows {
		m := r.day[:7]
		months.add(m, r.ms)
		if projects[m] == nil {
			projects[m], languages[m] = newTally(), newTally()
		}
		projects[m].add(r.Project, r.ms)
		if r.Language != "Unknown" {
			languages[m].add(r.Language, r.ms)
		}
	}
	keys := append([]string(nil), months.keys...)
	sort.Strings(keys)
	out := Monthly{Window: w, Months: []Month{}}
	var times []monthTime
	for _, m := range keys {
		out.Months = append(out.Months, Month{
			Month:       m,
			Hours:       hours(months.ms[m]),
			TopProject:  strp(projects[m].top()),
			TopLanguage: strp(languages[m].top()),
		})
		times = append(times, monthTime{m, float64(months.ms[m]) / 1000})
	}
	out.BusiestVsQuietest = monthContrast(times, w, d.reader.UTCToday)
	return out
}

type monthTime struct {
	month   string
	seconds float64
}

func lastDay(month string) string {
	t, _ := time.Parse("2006-01", month)
	return t.AddDate(0, 1, -1).Format("2006-01-02")
}

// monthContrast is lib/recap/months.ts's.
func monthContrast(months []monthTime, w Window, today string) *MonthContrast {
	if len(months) == 0 {
		return nil
	}
	busiest := months[0]
	for _, m := range months[1:] {
		if m.seconds > busiest.seconds {
			busiest = m
		}
	}
	var whole []monthTime
	for _, m := range months {
		if m.month != busiest.month && m.month+"-01" >= w.From && lastDay(m.month) <= w.To &&
			lastDay(m.month) < today && hoursF(m.seconds) > 0 {
			whole = append(whole, m)
		}
	}
	if len(whole) == 0 {
		return nil
	}
	quietest := whole[0]
	for _, m := range whole[1:] {
		if m.seconds < quietest.seconds {
			quietest = m
		}
	}
	ratio := busiest.seconds / quietest.seconds
	if ratio < 2 {
		return nil
	}
	times := round1(ratio)
	if ratio >= 10 {
		times = math.Floor(ratio + 0.5)
	}
	return &MonthContrast{
		Busiest:  MonthHours{busiest.month, hoursF(busiest.seconds)},
		Quietest: MonthHours{quietest.month, hoursF(quietest.seconds)},
		Times:    times,
	}
}

// ---- get_projects ---------------------------------------------------------

type Project struct {
	Name           string  `json:"name"`
	Hours          float64 `json:"hours"`
	SharePct       int     `json:"share_pct"`
	ActiveDays     int     `json:"active_days"`
	FirstActiveDay string  `json:"first_active_day"`
	LastActiveDay  string  `json:"last_active_day"`
	MainLanguage   *string `json:"main_language"`
	NewThisPeriod  bool    `json:"new_this_period"`
}

type Projects struct {
	Window   Window    `json:"window"`
	Projects []Project `json:"projects"`
}

func (d *data) projects(w Window, limit int) Projects {
	rows := d.credited(w)
	per := newTally()
	days := map[string]map[string]bool{}
	first, last := map[string]string{}, map[string]string{}
	langs := map[string]*tally{}
	for _, r := range rows {
		per.add(r.Project, r.ms)
		if days[r.Project] == nil {
			days[r.Project] = map[string]bool{}
			langs[r.Project] = newTally()
			first[r.Project] = r.day
		}
		days[r.Project][r.day] = true
		if r.day < first[r.Project] {
			first[r.Project] = r.day
		}
		if r.day > last[r.Project] {
			last[r.Project] = r.day
		}
		if r.Language != "Unknown" {
			langs[r.Project].add(r.Language, r.ms)
		}
	}
	var total int64
	for _, k := range per.keys {
		total += per.ms[k]
	}
	start, _ := d.bounds(w)
	out := Projects{Window: w, Projects: []Project{}}
	for i, name := range per.sorted() {
		if i >= limit {
			break
		}
		seen, ok := d.events.FirstSeen[name]
		out.Projects = append(out.Projects, Project{
			Name:           name,
			Hours:          hours(per.ms[name]),
			SharePct:       pct(float64(per.ms[name])/1000, float64(total)/1000),
			ActiveDays:     len(days[name]),
			FirstActiveDay: first[name],
			LastActiveDay:  last[name],
			MainLanguage:   strp(langs[name].top()),
			NewThisPeriod:  ok && !seen.Before(start),
		})
	}
	return out
}

// ---- get_languages --------------------------------------------------------

type Language struct {
	Name      string  `json:"name"`
	Hours     float64 `json:"hours"`
	SharePct  int     `json:"share_pct"`
	FirstUsed string  `json:"first_used"`
}

type Languages struct {
	Window    Window     `json:"window"`
	Languages []Language `json:"languages"`
}

func (d *data) languages(w Window, limit int) Languages {
	per := newTally()
	first := map[string]string{}
	for _, r := range d.credited(w) {
		if r.Language == "Unknown" {
			continue
		}
		per.add(r.Language, r.ms)
		if f, ok := first[r.Language]; !ok || r.day < f {
			first[r.Language] = r.day
		}
	}
	var total int64
	for _, k := range per.keys {
		total += per.ms[k]
	}
	out := Languages{Window: w, Languages: []Language{}}
	for i, name := range per.sorted() {
		if i >= limit {
			break
		}
		out.Languages = append(out.Languages, Language{
			Name:      name,
			Hours:     hours(per.ms[name]),
			SharePct:  pct(float64(per.ms[name])/1000, float64(total)/1000),
			FirstUsed: first[name],
		})
	}
	return out
}

// ---- get_dev_tools --------------------------------------------------------

type ToolTime struct {
	Name       string  `json:"name"`
	Hours      float64 `json:"hours"`
	SharePct   int     `json:"share_pct"`
	ActiveDays int     `json:"active_days"`
}

type DevTools struct {
	Window       Window     `json:"window"`
	Environments []ToolTime `json:"environments"`
	Agents       []ToolTime `json:"agents"`
}

func (d *data) devTools(w Window) DevTools {
	rows := d.credited(w)
	var total int64
	for _, r := range rows {
		total += r.ms
	}
	rank := func(pick func(r row) string) []ToolTime {
		by := newTally()
		days := map[string]map[string]bool{}
		// Per (source, provider, client, day), as the query groups them: a
		// day counts for a name when one of its groups that day has time.
		groups := map[string]int64{}
		var order []string
		names := map[string]string{}
		gday := map[string]string{}
		for _, r := range rows {
			name := pick(r)
			if name == "" {
				continue
			}
			key := r.SourceType + "\x00" + r.Provider + "\x00" + r.Client + "\x00" + r.day
			if _, ok := groups[key]; !ok {
				order = append(order, key)
				names[key], gday[key] = name, r.day
			}
			groups[key] += r.ms
		}
		for _, key := range order {
			name := names[key]
			by.add(name, groups[key])
			if days[name] == nil {
				days[name] = map[string]bool{}
			}
			if groups[key] > 0 {
				days[name][gday[key]] = true
			}
		}
		out := []ToolTime{}
		for _, name := range by.sorted() {
			if hours(by.ms[name]) <= 0 {
				continue
			}
			if len(out) == 8 {
				break
			}
			out = append(out, ToolTime{
				Name:       name,
				Hours:      hours(by.ms[name]),
				SharePct:   pct(float64(by.ms[name])/1000, float64(total)/1000),
				ActiveDays: len(days[name]),
			})
		}
		return out
	}
	return DevTools{
		Window:       w,
		Environments: rank(func(r row) string { return environmentName(r.Client, r.Provider) }),
		Agents: rank(func(r row) string {
			if r.SourceType == "ai" {
				return r.Provider
			}
			return ""
		}),
	}
}

// environmentName is tools.ts's.
func environmentName(client, provider string) string {
	c := strings.ToLower(client)
	capitalize := func(s string) string {
		if s == "" {
			return ""
		}
		return strings.ToUpper(s[:1]) + s[1:]
	}
	switch {
	case strings.Contains(c, "vscode") || c == "vs code":
		return "VS Code"
	case strings.Contains(c, "cursor"):
		return "Cursor"
	case strings.Contains(c, "windsurf"):
		return "Windsurf"
	case strings.Contains(c, "intellij") || provider == "intellij":
		return "IntelliJ IDEA"
	case strings.Contains(c, "xcode"):
		return "Xcode"
	case strings.Contains(c, "desktop"):
		return strings.TrimSpace(capitalize(provider) + " Desktop")
	case terminalClient.MatchString(c):
		return "Terminal"
	case client != "":
		return client
	case provider != "":
		return capitalize(provider)
	}
	return ""
}
