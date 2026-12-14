package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
)

// ---------- set-time / get-time: NTP, часовий пояс, перехід на літній час ----------
// Шляхи — за документацією CR-02BD: /network/ntp, /network/timezone, /network/dst (GET і POST).

// Допустимі часові пояси (документація BAS-IP).
var timezones = []string{
	"UTC-12:00", "UTC-11:00", "UTC-10:00", "UTC-09:30", "UTC-09:00", "UTC-08:00", "UTC-07:00",
	"UTC-06:00", "UTC-05:00", "UTC-04:00", "UTC-03:30", "UTC-03:00", "UTC-02:00", "UTC-01:00",
	"UTC+00:00", "UTC+01:00", "UTC+02:00", "UTC+03:00", "UTC+03:30", "UTC+04:00", "UTC+04:30",
	"UTC+05:00", "UTC+05:30", "UTC+05:45", "UTC+06:00", "UTC+06:30", "UTC+07:00", "UTC+08:00",
	"UTC+08:45", "UTC+09:00", "UTC+09:30", "UTC+10:00", "UTC+10:30", "UTC+11:00", "UTC+12:00",
	"UTC+12:45", "UTC+13:00", "UTC+14:00",
}

// Допустимі значення дня для правил DST (документація BAS-IP).
var dstDays = []string{
	"last_thursday", "last_friday", "friday_before_last_sunday", "first_saturday", "last_saturday",
	"saturday_before_last_sunday", "first_sunday", "second_sunday", "fourth_sunday", "last_sunday",
}

type ntpCfg struct {
	Server  string `json:"custom_server"`
	Enabled bool   `json:"enabled"`
}

type tzCfg struct {
	Current string   `json:"current_timezone"`
	List    []string `json:"timezones_list,omitempty"`
}

type dstRule struct {
	Month int    `json:"month"`
	Day   string `json:"day"`
	Hour  int    `json:"hour"`
}

type dstCfg struct {
	Enabled bool    `json:"is_enabled"`
	Starts  dstRule `json:"starts"`
	Ends    dstRule `json:"ends"`
}

// Правило DST за замовчуванням (Україна, місцевий час до переведення годинника).
var (
	dstDefaultStart = dstRule{Month: 3, Day: "last_sunday", Hour: 3}
	dstDefaultEnd   = dstRule{Month: 10, Day: "last_sunday", Hour: 4}
)

func (r dstRule) text() string  { return fmt.Sprintf("%d %s %d:00", r.Month, r.Day, r.Hour) }
func (r dstRule) short() string { return fmt.Sprintf("%d/%s/%d", r.Month, r.Day, r.Hour) }

func (d *dstCfg) text() string {
	if d == nil {
		return "DST —"
	}
	if !d.Enabled {
		return "DST вимк."
	}
	return "DST " + d.Starts.text() + " → " + d.Ends.text()
}

func (d *dstCfg) short() string {
	if d == nil {
		return "DST —"
	}
	if !d.Enabled {
		return "DST вимк."
	}
	return "DST " + d.Starts.short() + " → " + d.Ends.short()
}

func (n *ntpCfg) text() string {
	switch {
	case n == nil:
		return "NTP —"
	case !n.Enabled && n.Server != "":
		return "NTP вимк. (" + n.Server + ")"
	case !n.Enabled:
		return "NTP вимк."
	}
	return "NTP " + dash(n.Server) + " (увімк.)"
}

func (n *ntpCfg) short() string {
	switch {
	case n == nil:
		return "NTP —"
	case !n.Enabled:
		return "NTP вимк."
	}
	return "NTP " + dash(n.Server)
}

func (t *tzCfg) text() string {
	if t == nil {
		return "—"
	}
	return dash(t.Current)
}

// parseDSTRule розбирає «місяць,день,година», наприклад 3,last_sunday,3.
func parseDSTRule(s string) (dstRule, error) {
	var r dstRule
	p := strings.Split(s, ",")
	if len(p) != 3 {
		return r, errors.New("формат «місяць,день,година», наприклад 3,last_sunday,3")
	}
	m, err := strconv.Atoi(strings.TrimSpace(p[0]))
	if err != nil || m < 1 || m > 12 {
		return r, errors.New("місяць — число від 1 до 12")
	}
	day := strings.TrimSpace(p[1])
	ok := false
	for _, d := range dstDays {
		if strings.EqualFold(d, day) {
			day, ok = d, true
		}
	}
	if !ok {
		return r, fmt.Errorf("невідомий день %q, допустимі: %s", day, strings.Join(dstDays, ", "))
	}
	h, err := strconv.Atoi(strings.TrimSpace(p[2]))
	if err != nil || h < 0 || h > 23 {
		return r, errors.New("година — число від 0 до 23")
	}
	return dstRule{Month: m, Day: day, Hour: h}, nil
}

// readTime читає поточні налаштування часу (лише читання — з повторами при мережевому збої).
// Помилки повертаються окремо для кожного пункту.
func readTime(c *Client) (n *ntpCfg, t *tzCfg, d *dstCfg, errs [3]error) {
	c.retry = true
	defer func() { c.retry = false }()
	get := func(op string, v any) error {
		data, err := c.CallJSON(op, nil, nil, nil)
		if err != nil {
			return err
		}
		if json.Unmarshal(data, v) != nil {
			return errors.New("некоректна відповідь пристрою")
		}
		return nil
	}
	var nv ntpCfg
	if errs[0] = get("ntp_get", &nv); errs[0] == nil {
		n = &nv
	}
	var tv tzCfg
	if errs[1] = get("timezone_get", &tv); errs[1] == nil {
		t = &tv
	}
	var dv dstCfg
	if errs[2] = get("dst_get", &dv); errs[2] == nil {
		d = &dv
	}
	return
}

// timeState — прочитані налаштування пристрою (для групування та звіту CSV).
type timeState struct {
	NTP *ntpCfg
	TZ  *tzCfg
	DST *dstCfg
}

func (s *timeState) key() string {
	return s.TZ.text() + ", " + s.DST.short() + ", " + s.NTP.short()
}

func (s *timeState) reportHeader() []string { return []string{"ntp", "пояс", "dst"} }
func (s *timeState) reportValues() []string {
	return []string{s.NTP.text(), s.TZ.text(), s.DST.text()}
}

// ---------- get-time ----------

func cmdGetTime(a *App) int {
	a.printHeader("Налаштування часу")
	res := a.RunAll(func(d *Device) Result {
		c, fail := a.connect(d)
		if fail != nil {
			return *fail
		}
		n, t, ds, errs := readTime(c)
		if n == nil && t == nil && ds == nil {
			if errors.Is(errs[0], errNoOp) && errors.Is(errs[1], errNoOp) && errors.Is(errs[2], errNoOp) {
				return Result{Status: StUnsupported, Detail: "налаштування часу недоступні на цьому пристрої"}
			}
			return Result{Status: StError, Detail: errs[0].Error()}
		}
		for i, e := range errs {
			if e != nil {
				logf("%s: читання %s: %v", d.IP, []string{"NTP", "часового поясу", "DST"}[i], e)
			}
		}
		st := &timeState{NTP: n, TZ: t, DST: ds}
		return Result{Status: StOK, Detail: n.text() + " | " + t.text() + " | " + ds.text(), Data: st}
	})
	groups := map[string]int{}
	for _, r := range res {
		if st, ok := r.Data.(*timeState); ok {
			groups[st.key()]++
		}
	}
	if len(groups) > 0 {
		keys := make([]string, 0, len(groups))
		for k := range groups {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if groups[keys[i]] != groups[keys[j]] {
				return groups[keys[i]] > groups[keys[j]]
			}
			return keys[i] < keys[j]
		})
		fmt.Fprintln(a.Out, "\nНалаштування часу:")
		for _, k := range keys {
			fmt.Fprintf(a.Out, "  %s — %d\n", k, groups[k])
		}
	}
	return a.Summarize(res)
}

// ---------- set-time ----------

func cmdSetTime(a *App) int {
	server := strings.TrimSpace(a.Opt.Values["ntp"])
	tz := strings.TrimSpace(a.Opt.Values["tz"])
	dstArg := strings.ToLower(strings.TrimSpace(a.Opt.Values["dst"]))
	startArg := strings.TrimSpace(a.Opt.Values["start"])
	endArg := strings.TrimSpace(a.Opt.Values["end"])

	if server == "" && tz == "" && dstArg == "" {
		fmt.Fprintln(os.Stderr, "Помилка: задайте хоча б один параметр: --ntp <сервер>, --tz <пояс>, --dst on|off")
		return 2
	}
	if _, set := a.Opt.Values["ntp"]; set && (server == "" || strings.ContainsAny(server, " \t")) {
		fmt.Fprintln(os.Stderr, "Помилка: --ntp — ім'я або IP-адреса сервера без пробілів")
		return 2
	}
	if tz != "" {
		ok := false
		for _, z := range timezones {
			if strings.EqualFold(z, tz) {
				tz, ok = z, true
			}
		}
		if !ok {
			fmt.Fprintf(os.Stderr, "Помилка: невідомий часовий пояс %q, допустимі: %s\n", tz, strings.Join(timezones, ", "))
			return 2
		}
	}
	var want *dstCfg
	if dstArg != "" {
		if dstArg != "on" && dstArg != "off" {
			fmt.Fprintln(os.Stderr, "Помилка: --dst — on або off")
			return 2
		}
		want = &dstCfg{Enabled: dstArg == "on", Starts: dstDefaultStart, Ends: dstDefaultEnd}
		var err error
		if startArg != "" {
			if want.Starts, err = parseDSTRule(startArg); err != nil {
				fmt.Fprintln(os.Stderr, "Помилка: --start:", err)
				return 2
			}
		}
		if endArg != "" {
			if want.Ends, err = parseDSTRule(endArg); err != nil {
				fmt.Fprintln(os.Stderr, "Помилка: --end:", err)
				return 2
			}
		}
	} else if startArg != "" || endArg != "" {
		fmt.Fprintln(os.Stderr, "Помилка: --start і --end використовуються лише разом з --dst on|off")
		return 2
	}

	var plan []string
	if server != "" {
		plan = append(plan, "NTP "+server)
	}
	if tz != "" {
		plan = append(plan, "пояс "+tz)
	}
	if want != nil {
		if want.Enabled {
			plan = append(plan, "DST увімк. ("+want.Starts.text()+" → "+want.Ends.text()+")")
		} else {
			plan = append(plan, "DST вимк.")
		}
	}
	if !a.planned("Встановити: "+strings.Join(plan, ", "), a.eligible(nil)) {
		return 0
	}

	a.printHeader("Встановлення часу")
	res := a.RunAll(func(d *Device) Result {
		c, fail := a.connect(d)
		if fail != nil {
			return *fail
		}
		n, t, ds, _ := readTime(c)
		var parts []string
		failed, unsupported, total := 0, 0, 0
		// step записує один пункт; повтор записів не виконується.
		step := func(title string, same bool, sameText string, op string, payload any, okText string) {
			total++
			if same {
				parts = append(parts, title+": вже "+sameText)
				return
			}
			if _, err := c.CallJSON(op, nil, nil, payload); err != nil {
				failed++
				if errors.Is(err, errNoOp) {
					unsupported++
					parts = append(parts, title+": не підтримується")
				} else {
					parts = append(parts, title+": "+err.Error())
				}
				return
			}
			logf("%s: %s — %s", d.IP, title, okText)
			parts = append(parts, title+": "+okText)
		}

		if server != "" {
			same := n != nil && n.Enabled && strings.EqualFold(n.Server, server)
			step("NTP", same, server, "ntp_set", ntpCfg{Server: server, Enabled: true}, "змінено на "+server)
		}
		if tz != "" {
			if t != nil && len(t.List) > 0 && !containsStr(t.List, tz) {
				total++
				failed++
				parts = append(parts, "пояс: "+tz+" відсутній у переліку пристрою")
			} else {
				same := t != nil && t.Current == tz
				step("пояс", same, tz, "timezone_set", tzCfg{Current: tz}, "змінено на "+tz)
			}
		}
		if want != nil {
			same := ds != nil && ds.Enabled == want.Enabled &&
				(!want.Enabled || (ds.Starts == want.Starts && ds.Ends == want.Ends))
			okText := "вимкнено"
			sameText := "вимкнено"
			if want.Enabled {
				okText, sameText = "увімкнено", "увімкнено"
			}
			step("DST", same, sameText, "dst_set", want, okText)
		}

		detail := strings.Join(parts, " | ")
		switch {
		case failed == 0:
			return Result{Status: StOK, Detail: detail}
		case unsupported == total:
			return Result{Status: StUnsupported, Detail: detail}
		}
		return Result{Status: StError, Detail: detail}
	})
	return a.Summarize(res)
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
