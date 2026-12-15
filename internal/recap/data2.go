package recap

import (
	"math"
	"regexp"
	"sort"
	"time"
)

var terminalClient = regexp.MustCompile(`\bcli\b|cli_|_cli|^cli$|terminal`)

// ---- get_ai_usage ---------------------------------------------------------

type AgentUse struct {
	Agent    string `json:"agent"`
	Tokens   int64  `json:"tokens"`
	Sessions int    `json:"sessions"`
}

type ModelUse struct {
	Model    string `json:"model"`
	Tokens   int64  `json:"tokens"`
	SharePct int    `json:"share_pct"`
}

type ToolUse struct {
	Tool  string `json:"tool"`
	Calls int    `json:"calls"`
}

type AIUsage struct {
	Window   Window     `json:"window"`
	Agents   []AgentUse `json:"agents"`
	Models   []ModelUse `json:"models"`
	Prompts  int        `json:"prompts"`
	TopTools []ToolUse  `json:"top_tools"`
}

func (d *data) aiUsage(w Window) AIUsage {
	type agg struct {
		tokens   int64
		sessions map[string]bool
	}
	agents := map[string]*agg{}
	var agentOrder []string
	models := map[string]int64{}
	var modelOrder []string
	for i := range d.events.Events {
		e := &d.events.Events[i]
		if !d.inWindow(e.At, w) {
			continue
		}
		if e.SourceType == "ai" {
			a := agents[e.Provider]
			if a == nil {
				a = &agg{sessions: map[string]bool{}}
				agents[e.Provider] = a
				agentOrder = append(agentOrder, e.Provider)
			}
			a.tokens += e.TotalTokens
			if e.Session != "" {
				a.sessions[e.Session] = true
			}
		}
		if e.Model != "" {
			if _, ok := models[e.Model]; !ok {
				modelOrder = append(modelOrder, e.Model)
			}
			models[e.Model] += e.TotalTokens
		}
	}
	out := AIUsage{Window: w, Agents: []AgentUse{}, Models: []ModelUse{}, TopTools: []ToolUse{}}
	sort.SliceStable(agentOrder, func(i, j int) bool { return agents[agentOrder[i]].tokens > agents[agentOrder[j]].tokens })
	for _, name := range agentOrder {
		out.Agents = append(out.Agents, AgentUse{Agent: name, Tokens: agents[name].tokens, Sessions: len(agents[name].sessions)})
	}
	sort.SliceStable(modelOrder, func(i, j int) bool { return models[modelOrder[i]] > models[modelOrder[j]] })
	if len(modelOrder) > 8 {
		modelOrder = modelOrder[:8]
	}
	var totalModel int64
	for _, m := range modelOrder {
		totalModel += models[m]
	}
	for _, m := range modelOrder {
		out.Models = append(out.Models, ModelUse{Model: m, Tokens: models[m], SharePct: pct(float64(models[m]), float64(totalModel))})
	}
	for _, at := range d.events.Prompts {
		if d.inWindow(at, w) {
			out.Prompts++
		}
	}
	calls := map[string]int{}
	var callOrder []string
	for _, c := range d.events.ToolCalls {
		if !d.inWindow(c.At, w) || c.Tool == "" {
			continue
		}
		if _, ok := calls[c.Tool]; !ok {
			callOrder = append(callOrder, c.Tool)
		}
		calls[c.Tool]++
	}
	sort.SliceStable(callOrder, func(i, j int) bool {
		if calls[callOrder[i]] != calls[callOrder[j]] {
			return calls[callOrder[i]] > calls[callOrder[j]]
		}
		return callOrder[i] < callOrder[j]
	})
	if len(callOrder) > 10 {
		callOrder = callOrder[:10]
	}
	for _, t := range callOrder {
		out.TopTools = append(out.TopTools, ToolUse{Tool: t, Calls: calls[t]})
	}
	return out
}

// ---- get_highlights -------------------------------------------------------

type Session struct {
	Date  string  `json:"date"`
	Start string  `json:"start"`
	End   string  `json:"end"`
	Hours float64 `json:"hours"`
}

type Break struct {
	LastActiveBefore string  `json:"last_active_before"`
	BackOn           string  `json:"back_on"`
	DaysOff          int     `json:"days_off"`
	HoursOnReturnDay float64 `json:"hours_on_return_day"`
}

type DateProjects struct {
	Date     string `json:"date"`
	Projects int    `json:"projects"`
}

type Highlights struct {
	Window              Window        `json:"window"`
	LongestSession      *Session      `json:"longest_session"`
	LongestBreak        *Break        `json:"longest_break"`
	BusiestMonth        *MonthHours   `json:"busiest_month"`
	QuietestActiveMonth *MonthHours   `json:"quietest_active_month"`
	EarliestMorning     *TimeDate     `json:"earliest_morning"`
	LatestNight         *TimeDate     `json:"latest_night"`
	MostProjectsInADay  *DateProjects `json:"most_projects_in_a_day"`
	WeekendHours        float64       `json:"weekend_hours"`
	WeekdayHours        float64       `json:"weekday_hours"`
	WeekendSharePct     int           `json:"weekend_share_pct"`
}

// stretch is one run of events with no gap over the idle timeout (a day's
// first event starts one): marked in tools.ts.
type stretch struct {
	first, last row
	ms          int64 // credited time within it
}

func stretches(rows []row) []stretch {
	var out []stretch
	for _, r := range rows {
		if r.gap < 0 || r.gap > idleTimeoutMS || len(out) == 0 {
			out = append(out, stretch{first: r, last: r})
			continue
		}
		s := &out[len(out)-1]
		s.last = r
		s.ms += r.ms
	}
	return out
}

func (d *data) highlights(w Window) Highlights {
	rows := d.credited(w)
	out := Highlights{Window: w}
	var best *stretch
	all := stretches(sortedByTime(rows))
	for i := range all {
		s := &all[i]
		if best == nil || s.last.At.Sub(s.first.At) > best.last.At.Sub(best.first.At) {
			best = s
		}
	}
	if best != nil {
		out.LongestSession = &Session{
			Date:  best.first.day,
			Start: clock(best.first.local),
			End:   clock(best.last.local),
			Hours: hoursF(best.last.At.Sub(best.first.At).Seconds()),
		}
	}
	days := dayTotals(rows)
	sortedDays := append([]string(nil), days.keys...)
	sort.Strings(sortedDays)
	bestGap := -1
	for i := 1; i < len(sortedDays); i++ {
		gap := daysBetween(sortedDays[i-1], sortedDays[i])
		if gap > bestGap {
			bestGap = gap
			out.LongestBreak = &Break{
				LastActiveBefore: sortedDays[i-1],
				BackOn:           sortedDays[i],
				DaysOff:          gap - 1,
				HoursOnReturnDay: hours(days.ms[sortedDays[i]]),
			}
		}
	}
	months := newTally()
	for _, r := range rows {
		months.add(r.day[:7], r.ms)
	}
	if ranked := months.sorted(); len(ranked) > 0 {
		out.BusiestMonth = &MonthHours{ranked[0], hours(months.ms[ranked[0]])}
		if len(ranked) > 1 {
			q := ranked[len(ranked)-1]
			out.QuietestActiveMonth = &MonthHours{q, hours(months.ms[q])}
		}
	}
	out.EarliestMorning = earliest(rows)
	out.LatestNight = latest(rows)
	perDay := map[string]map[string]bool{}
	for _, r := range rows {
		if perDay[r.day] == nil {
			perDay[r.day] = map[string]bool{}
		}
		perDay[r.day][r.Project] = true
	}
	for _, day := range days.keys {
		if out.MostProjectsInADay == nil || len(perDay[day]) > out.MostProjectsInADay.Projects {
			out.MostProjectsInADay = &DateProjects{day, len(perDay[day])}
		}
	}
	var weekend, weekday int64
	for _, r := range rows {
		if isoDow(r.day) >= 6 {
			weekend += r.ms
		} else {
			weekday += r.ms
		}
	}
	out.WeekendHours, out.WeekdayHours = hours(weekend), hours(weekday)
	out.WeekendSharePct = pct(float64(weekend)/1000, float64(weekend+weekday)/1000)
	return out
}

func sortedByTime(rows []row) []row {
	out := append([]row(nil), rows...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// ---- get_busiest_day ------------------------------------------------------

type Stretch struct {
	Start   string  `json:"start"`
	End     string  `json:"end"`
	Hours   float64 `json:"hours"`
	Longest bool    `json:"longest"`
}

type NameHours struct {
	Name  string  `json:"name"`
	Hours float64 `json:"hours"`
}

type BusiestDayDetail struct {
	Date            string      `json:"date"`
	Hours           float64     `json:"hours"`
	First           *string     `json:"first"`
	Last            *string     `json:"last"`
	Stretches       []Stretch   `json:"stretches"`
	ProjectsTouched int         `json:"projects_touched"`
	TopProjects     []NameHours `json:"top_projects"`
}

type BusiestDay struct {
	Window     Window            `json:"window"`
	BusiestDay *BusiestDayDetail `json:"busiest_day"`
}

func (d *data) busiestDay(w Window) BusiestDay {
	rows := d.credited(w)
	days := dayTotals(rows)
	out := BusiestDay{Window: w}
	if len(days.keys) == 0 {
		return out
	}
	// ORDER BY hours DESC, day: the earliest of the busiest.
	top := ""
	for _, k := range days.keys {
		if top == "" || days.ms[k] > days.ms[top] || (days.ms[k] == days.ms[top] && k < top) {
			top = k
		}
	}
	var dayRows []row
	projects := newTally()
	for _, r := range rows {
		if r.day == top {
			dayRows = append(dayRows, r)
			projects.add(r.Project, r.ms)
		}
	}
	runs := stretches(dayRows)
	detail := &BusiestDayDetail{Date: top, Hours: hours(days.ms[top]), Stretches: []Stretch{}, TopProjects: []NameHours{}}
	if len(runs) > 0 {
		detail.First = strp(clock(runs[0].first.local))
		detail.Last = strp(clock(runs[len(runs)-1].last.local))
	}
	for _, s := range runs {
		if h := hours(s.ms); h >= 0.1 {
			detail.Stretches = append(detail.Stretches, Stretch{Start: clock(s.first.local), End: clock(s.last.local), Hours: h})
		}
	}
	longest := -1
	for i, s := range detail.Stretches {
		if longest < 0 || s.Hours > detail.Stretches[longest].Hours {
			longest = i
		}
	}
	if longest >= 0 {
		detail.Stretches[longest].Longest = true
	}
	ranked := projects.sorted()
	detail.ProjectsTouched = len(ranked)
	for i, name := range ranked {
		if i == 3 {
			break
		}
		detail.TopProjects = append(detail.TopProjects, NameHours{name, hours(projects.ms[name])})
	}
	out.BusiestDay = detail
	return out
}

// ---- get_holidays ---------------------------------------------------------

type HolidayDay struct {
	Date        string  `json:"date"`
	Name        string  `json:"name"`
	Kind        string  `json:"kind"`
	ActiveHours float64 `json:"active_hours"`
	MainProject *string `json:"main_project"`
}

type Holidays struct {
	Window              Window       `json:"window"`
	Country             *string      `json:"country"`
	Holidays            []HolidayDay `json:"holidays"`
	HolidaysTotal       int          `json:"holidays_total"`
	HolidaysActive      int          `json:"holidays_active"`
	HolidaysActiveNamed int          `json:"holidays_active_named"`
}

func (d *data) holidays(w Window) (Holidays, error) {
	list, err := d.help.Holidays(d.reader.Country, d.reader.Locale, w.From, w.To)
	if err != nil {
		return Holidays{}, err
	}
	rows := d.credited(w)
	days := dayTotals(rows)
	top := map[string]*tally{}
	for _, r := range rows {
		if top[r.day] == nil {
			top[r.day] = newTally()
		}
		top[r.day].add(r.Project, r.ms)
	}
	out := Holidays{Window: w, Country: d.reader.Country, Holidays: []HolidayDay{}}
	named := map[string]bool{}
	for _, h := range list {
		day := HolidayDay{Date: h.Date, Name: h.Name, Kind: h.Kind}
		if ms, ok := days.ms[h.Date]; ok {
			day.ActiveHours = hours(ms)
			day.MainProject = strp(top[h.Date].top())
		}
		if day.ActiveHours > 0 {
			out.HolidaysActive++
			named[h.Name] = true
		}
		out.Holidays = append(out.Holidays, day)
	}
	out.HolidaysTotal = len(out.Holidays)
	out.HolidaysActiveNamed = len(named)
	return out, nil
}

// ---- get_ai_shift ---------------------------------------------------------

type ShiftMonth struct {
	Month              string   `json:"month"`
	AIHours            float64  `json:"ai_hours"`
	ManualHours        float64  `json:"manual_hours"`
	AISharePct         *int     `json:"ai_share_pct"`
	AILines            int64    `json:"ai_lines"`
	Prompts            int      `json:"prompts"`
	ToolCalls          int      `json:"tool_calls"`
	ToolCallsPerPrompt *float64 `json:"tool_calls_per_prompt"`
}

type ShiftSpan struct {
	Months             []string `json:"months"`
	AISharePct         *int     `json:"ai_share_pct"`
	ToolCallsPerPrompt *float64 `json:"tool_calls_per_prompt"`
}

type AIShift struct {
	Window                 Window       `json:"window"`
	HasManualData          bool         `json:"has_manual_data"`
	ManualTrackedSince     *string      `json:"manual_tracked_since"`
	AIShareSinceTrackedPct *int         `json:"ai_share_since_tracked_pct"`
	Months                 []ShiftMonth `json:"months"`
	FirstThreeMonths       *ShiftSpan   `json:"first_three_months"`
	LastThreeMonths        *ShiftSpan   `json:"last_three_months"`
}

func intp(v int) *int           { return &v }
func floatp(v float64) *float64 { return &v }

func perPrompt(calls, prompts int) *float64 {
	if prompts == 0 {
		return nil
	}
	return floatp(round1(float64(calls) / float64(prompts)))
}

func (d *data) aiShift(w Window) AIShift {
	rows := d.credited(w)
	ai, manual := map[string]int64{}, map[string]int64{}
	var months []string
	seen := map[string]bool{}
	for _, r := range rows {
		m := r.day[:7]
		if !seen[m] {
			seen[m] = true
			months = append(months, m)
		}
		switch r.SourceType {
		case "ai":
			ai[m] += r.ms
		case "ide", "wakatime":
			manual[m] += r.ms
		}
	}
	sort.Strings(months)
	month := func(at time.Time) string { return at.In(d.reader.Location).Format("2006-01") }
	lines := map[string]int64{}
	for i := range d.events.Events {
		e := &d.events.Events[i]
		if e.SourceType == "ai" && d.inWindow(e.At, w) {
			lines[month(e.At)] += e.LinesAdded
		}
	}
	prompts, calls := map[string]int{}, map[string]int{}
	for _, at := range d.events.Prompts {
		if d.inWindow(at, w) {
			prompts[month(at)]++
		}
	}
	for _, c := range d.events.ToolCalls {
		if d.inWindow(c.At, w) {
			calls[month(c.At)]++
		}
	}
	tracked := ""
	for _, m := range months {
		if manual[m] > 0 {
			tracked = m
			break
		}
	}
	out := AIShift{Window: w, ManualTrackedSince: strp(tracked), Months: []ShiftMonth{}}
	for _, m := range months {
		sm := ShiftMonth{
			Month:              m,
			AIHours:            hours(ai[m]),
			ManualHours:        hours(manual[m]),
			AILines:            lines[m],
			Prompts:            prompts[m],
			ToolCalls:          calls[m],
			ToolCallsPerPrompt: perPrompt(calls[m], prompts[m]),
		}
		if tracked != "" && m >= tracked {
			sm.AISharePct = intp(pct(float64(ai[m])/1000, float64(ai[m]+manual[m])/1000))
		}
		out.Months = append(out.Months, sm)
	}
	span := func(part []ShiftMonth) *ShiftSpan {
		s := &ShiftSpan{Months: []string{}}
		var aiH, manualH float64
		measured, p, c := 0, 0, 0
		for _, m := range part {
			s.Months = append(s.Months, m.Month)
			if m.AISharePct != nil {
				measured++
				aiH += m.AIHours
				manualH += m.ManualHours
			}
			p += m.Prompts
			c += m.ToolCalls
		}
		if measured > 0 {
			s.AISharePct = intp(pct(aiH, aiH+manualH))
		}
		s.ToolCallsPerPrompt = perPrompt(c, p)
		return s
	}
	var manualTotal, measuredAI, measuredAll float64
	measured := 0
	for _, m := range out.Months {
		manualTotal += m.ManualHours
		if m.AISharePct != nil {
			measured++
			measuredAI += m.AIHours
			measuredAll += m.AIHours + m.ManualHours
		}
	}
	out.HasManualData = manualTotal >= 1
	if measured > 0 {
		out.AIShareSinceTrackedPct = intp(pct(measuredAI, measuredAll))
	}
	if len(out.Months) >= 6 {
		out.FirstThreeMonths = span(out.Months[:3])
		out.LastThreeMonths = span(out.Months[len(out.Months)-3:])
	}
	return out
}

// ---- get_persona ----------------------------------------------------------

type Trait struct {
	Trait    string         `json:"trait"`
	Evidence map[string]any `json:"evidence"`
}

// Signals are lib/character/pick.ts's: what the card's role is picked from.
type Signals struct {
	NightSharePct      *int     `json:"nightSharePct"`
	TopProjectSharePct *int     `json:"topProjectSharePct"`
	Projects           *int     `json:"projects"`
	Languages          int      `json:"languages"`
	Agents             int      `json:"agents"`
	ToolCallsPerPrompt *float64 `json:"toolCallsPerPrompt"`
	AISharePct         *int     `json:"aiSharePct"`
}

type Persona struct {
	Window  Window  `json:"window"`
	Traits  []Trait `json:"traits"`
	Signals Signals `json:"signals"`
}

func (d *data) persona(w Window) (Persona, error) {
	o := d.overview(w)
	r := d.rhythm(w)
	h := d.highlights(w)
	p := d.projects(w, 1)
	l := d.languages(w, 20)
	a := d.aiUsage(w)
	s := d.aiShift(w)
	peak := r.ByHour[0]
	var total, morning float64
	for _, x := range r.ByHour {
		if x.Hours > peak.Hours {
			peak = x
		}
		total += x.Hours
		if x.Hour >= 5 && x.Hour < 10 {
			morning += x.Hours
		}
	}
	morningPct := pct(morning, total)
	traits := []Trait{}
	add := func(trait string, evidence map[string]any) {
		traits = append(traits, Trait{trait, evidence})
	}
	switch {
	case r.NightSharePct >= 30:
		add("night_owl", map[string]any{"night_share_pct": r.NightSharePct, "peak_hour": peak.Hour, "latest_night": r.LatestNight})
	case morningPct >= 20:
		add("early_bird", map[string]any{"morning_share_pct": morningPct, "peak_hour": peak.Hour})
	default:
		add("daytime", map[string]any{"peak_hour": peak.Hour})
	}
	if h.WeekendSharePct >= 35 {
		add("weekend_builder", map[string]any{"weekend_share_pct": h.WeekendSharePct})
	}
	var top *Project
	if len(p.Projects) > 0 {
		top = &p.Projects[0]
	}
	switch {
	case top != nil && top.SharePct >= 40:
		add("deep_diver", map[string]any{"project": top.Name, "share_pct": top.SharePct})
	case o.Projects >= 30:
		add("explorer", map[string]any{"projects": o.Projects, "most_in_a_day": h.MostProjectsInADay})
	default:
		add("balanced", map[string]any{"projects": o.Projects})
	}
	var main []Language
	for _, x := range l.Languages {
		if x.SharePct >= 5 {
			main = append(main, x)
		}
	}
	if len(main) >= 4 {
		names := []string{}
		for _, x := range main[:4] {
			names = append(names, x.Name)
		}
		add("polyglot", map[string]any{"languages_over_5_pct": len(main), "top": names})
	} else if len(l.Languages) > 0 {
		add("specialist", map[string]any{"language": l.Languages[0].Name, "share_pct": l.Languages[0].SharePct})
	}
	var agents []string
	for _, x := range a.Agents {
		if x.Sessions >= 3 {
			agents = append(agents, x.Agent)
		}
	}
	if len(agents) >= 2 {
		add("multi_agent", map[string]any{"agents": agents})
	}
	var lastRate *float64
	if s.LastThreeMonths != nil {
		lastRate = s.LastThreeMonths.ToolCallsPerPrompt
	}
	if lastRate != nil && *lastRate >= 10 {
		var first any
		if s.FirstThreeMonths != nil && s.FirstThreeMonths.ToolCallsPerPrompt != nil {
			first = *s.FirstThreeMonths.ToolCallsPerPrompt
		}
		add("delegator", map[string]any{"tool_calls_per_prompt_recent": *lastRate, "first_months": first})
	}
	if s.HasManualData && s.AIShareSinceTrackedPct != nil {
		share := *s.AIShareSinceTrackedPct
		trait := "hand_crafter"
		if share >= 70 {
			trait = "ai_native"
		} else if share >= 30 {
			trait = "hybrid"
		}
		add(trait, map[string]any{"ai_share_pct": share, "measured_since": s.ManualTrackedSince})
	}
	if o.LongestStreakDays >= 21 {
		add("marathoner", map[string]any{"longest_streak_days": o.LongestStreakDays})
	}
	names := []string{}
	for _, x := range main {
		names = append(names, x.Name)
	}
	code, err := d.help.CodeLanguages(names)
	if err != nil {
		return Persona{}, err
	}
	signals := Signals{
		NightSharePct: intp(r.NightSharePct),
		Projects:      intp(o.Projects),
		Languages:     len(code),
		Agents:        len(agents),
	}
	if top != nil {
		signals.TopProjectSharePct = intp(top.SharePct)
	}
	if lastRate != nil {
		signals.ToolCallsPerPrompt = floatp(*lastRate)
	}
	if s.HasManualData && s.AIShareSinceTrackedPct != nil {
		signals.AISharePct = intp(*s.AIShareSinceTrackedPct)
	}
	return Persona{Window: w, Traits: traits, Signals: signals}, nil
}

// ---- get_last_year --------------------------------------------------------

type Figure struct {
	Figure    string `json:"figure"`
	Now       any    `json:"now"`
	Then      any    `json:"then"`
	ChangePct *int   `json:"change_pct"`
}

type LastYear struct {
	Window              Window   `json:"window"`
	EarlierWindow       Window   `json:"earlier_window"`
	EarlierYearRecorded bool     `json:"earlier_year_recorded"`
	Figures             []Figure `json:"figures"`
	TopLanguageNow      *string  `json:"top_language_now"`
	TopLanguageThen     *string  `json:"top_language_then"`
}

func yearBefore(day string) string {
	y := day[:4]
	var n int
	for _, c := range y {
		n = n*10 + int(c-'0')
	}
	rest := day[4:]
	if rest == "-02-29" {
		rest = "-02-28"
	}
	return itoa4(n-1) + rest
}

func itoa4(n int) string {
	return string([]byte{byte('0' + n/1000%10), byte('0' + n/100%10), byte('0' + n/10%10), byte('0' + n%10)})
}

func (d *data) lastYear(w Window) LastYear {
	before := Window{From: yearBefore(w.From), To: yearBefore(w.To)}
	now, then := d.overview(w), d.overview(before)
	langNow, langThen := d.languages(w, 1), d.languages(before, 1)
	figure := func(name string, a, b float64) Figure {
		f := Figure{Figure: name, Now: num(a), Then: num(b)}
		if b > 0 {
			f.ChangePct = intp(int(math.Floor((a-b)/b*100 + 0.5)))
		}
		return f
	}
	out := LastYear{
		Window:              w,
		EarlierWindow:       before,
		EarlierYearRecorded: then.ActiveDays > 0,
		Figures: []Figure{
			figure("active_hours", now.ActiveHours, then.ActiveHours),
			figure("active_days", float64(now.ActiveDays), float64(then.ActiveDays)),
			figure("longest_streak_days", float64(now.LongestStreakDays), float64(then.LongestStreakDays)),
			figure("projects", float64(now.Projects), float64(then.Projects)),
			figure("languages", float64(now.Languages), float64(then.Languages)),
			figure("ai_tokens", float64(now.AITokens), float64(then.AITokens)),
			figure("lines_added", float64(now.LinesAdded), float64(then.LinesAdded)),
		},
	}
	if len(langNow.Languages) > 0 {
		out.TopLanguageNow = strp(langNow.Languages[0].Name)
	}
	if len(langThen.Languages) > 0 {
		out.TopLanguageThen = strp(langThen.Languages[0].Name)
	}
	return out
}

// num is a figure as JSON writes it: a whole number without a fraction.
func num(x float64) any {
	if x == math.Trunc(x) && math.Abs(x) < 1<<53 {
		return int64(x)
	}
	return x
}

// ---- All of it ------------------------------------------------------------

// Data is every data tool's result over the window, keyed by the tool's
// name, as the web app's readData returns it.
func Data(events *Events, reader Reader, help Helpers, w Window) (map[string]any, error) {
	d := &data{events: events, reader: reader, help: help}
	holidays, err := d.holidays(w)
	if err != nil {
		return nil, err
	}
	persona, err := d.persona(w)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"get_overview":    d.overview(w),
		"get_last_year":   d.lastYear(w),
		"get_persona":     persona,
		"get_ai_shift":    d.aiShift(w),
		"get_highlights":  d.highlights(w),
		"get_holidays":    holidays,
		"get_busiest_day": d.busiestDay(w),
		"get_rhythm":      d.rhythm(w),
		"get_daily":       d.daily(w),
		"get_monthly":     d.monthly(w),
		"get_projects":    d.projects(w, 10),
		"get_languages":   d.languages(w, 10),
		"get_dev_tools":   d.devTools(w),
		"get_ai_usage":    d.aiUsage(w),
	}, nil
}
