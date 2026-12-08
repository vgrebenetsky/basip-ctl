package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// ---------- add-id: додавання ідентифікатора ----------
// З командного рядка задаються лише ім'я, тип і код. Решта фіксована:
// власник — owner, замок — first, без обмежень за часом і кількістю проходів.

var identTypes = []string{"card", "ukey", "inputCode", "qr", "license_plate"}

var (
	reCardDec = regexp.MustCompile(`^[0-9]{1,10}$`)
	reCardHex = regexp.MustCompile(`^([0-9A-Fa-f]{2}[:-]){1,7}[0-9A-Fa-f]{2}$`)
	reDigits  = regexp.MustCompile(`^[0-9]+$`)
	reUUID    = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)
)

// checkIdentCode перевіряє формат коду за типом ідентифікатора (за документацією BAS-IP).
func checkIdentCode(typ, code string) error {
	switch typ {
	case "card", "ukey":
		if !reCardDec.MatchString(code) && !reCardHex.MatchString(code) {
			return errors.New("для card/ukey код — до 10 десяткових цифр або hex-байти через : чи - (наприклад 0A:1B:2C:3D)")
		}
	case "inputCode":
		if !reDigits.MatchString(code) {
			return errors.New("для inputCode код — лише цифри")
		}
	case "qr":
		if !reUUID.MatchString(code) {
			return errors.New("для qr код — UUID (xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx)")
		}
	case "license_plate":
		if n := utf8.RuneCountInString(code); n < 1 || n > 100 {
			return errors.New("для license_plate код — від 1 до 100 символів")
		}
	}
	return nil
}

func cmdAddIdentifier(a *App) int {
	name := strings.TrimSpace(a.Opt.Values["name"])
	code := strings.TrimSpace(a.Opt.Values["code"])
	typ := strings.TrimSpace(a.Opt.Values["type"])
	if name == "" || code == "" || typ == "" {
		fmt.Fprintln(os.Stderr, "Помилка: потрібні --name <ім'я>, --code <код> і --type <"+strings.Join(identTypes, "|")+">")
		return 2
	}
	known := false
	for _, t := range identTypes {
		if strings.EqualFold(t, typ) {
			typ, known = t, true
		}
	}
	if !known {
		fmt.Fprintf(os.Stderr, "Помилка: невідомий тип %q, допустимі: %s\n", typ, strings.Join(identTypes, ", "))
		return 2
	}
	if err := checkIdentCode(typ, code); err != nil {
		fmt.Fprintln(os.Stderr, "Помилка:", err)
		return 2
	}
	payload := map[string]any{
		"identifier_owner":  map[string]any{"name": name, "type": "owner"},
		"identifier_type":   typ,
		"identifier_number": code,
		"lock":              "first",
		"valid": map[string]any{
			"time":   map[string]any{"is_permanent": true},
			"passes": map[string]any{"is_permanent": true},
		},
	}
	q := fmt.Sprintf("Додати ідентифікатор %s %s (%s), замок first, без обмежень", typ, code, name)
	if !a.planned(q, a.eligible(nil)) {
		return 0
	}
	a.printHeader("Додавання ідентифікатора")
	res := a.RunAll(func(d *Device) Result {
		c, fail := a.connect(d)
		if fail != nil {
			return *fail
		}
		data, err := c.CallJSON("identifier_add", nil, nil, payload)
		if err != nil {
			var oe *OpError
			if errors.As(err, &oe) {
				low := strings.ToLower(oe.Msg)
				switch {
				case strings.Contains(low, "already exist"):
					return Result{Status: StSkipped, Detail: "такий ідентифікатор уже є"}
				case strings.Contains(low, "master code"):
					return Result{Status: StError, Detail: "код збігається з майстер-кодом пристрою"}
				case strings.Contains(low, "master card"):
					return Result{Status: StError, Detail: "картка збігається з майстер-карткою пристрою"}
				}
			}
			return opFail(err)
		}
		var r struct {
			UID int `json:"uid"`
		}
		if json.Unmarshal(data, &r) == nil && r.UID > 0 {
			return Result{Status: StOK, Detail: fmt.Sprintf("додано (uid %d)", r.UID)}
		}
		return Result{Status: StOK, Detail: "додано"}
	})
	return a.Summarize(res)
}

// ---------- find-id / del-id: пошук і видалення ідентифікаторів ----------
// Критерій пошуку: --type і --code або --name (точний збіг імені власника).
// Пошук — GET /access/identifier/items з фільтром, посторінково.
// Видалення — DELETE /access/identifier/items з тілом {"uid_items":[...]}, один запит на пристрій.

// identQuery — критерій пошуку ідентифікаторів.
type identQuery struct {
	Type, Code, Name string
}

func (q identQuery) text() string {
	if q.Name != "" {
		return fmt.Sprintf("власник «%s»", q.Name)
	}
	return fmt.Sprintf("%s %s", q.Type, q.Code)
}

// filter — рядок фільтра для API. Апостроф у значенні подвоюється.
func (q identQuery) filter() string {
	esc := func(v string) string { return strings.ReplaceAll(v, "'", "''") }
	if q.Name != "" {
		return fmt.Sprintf("owner_name eq '%s'", esc(q.Name))
	}
	return fmt.Sprintf("identifier_type eq '%s' and identifier_number eq '%s'", esc(q.Type), esc(q.Code))
}

// match — додаткова перевірка на нашому боці: видаляємо лише точні збіги.
func (q identQuery) match(it identItem) bool {
	if q.Name != "" {
		return it.Owner.Name == q.Name
	}
	return it.Type == q.Type && strings.EqualFold(it.Number, q.Code)
}

// identItem — запис ідентифікатора у списку пристрою.
type identItem struct {
	UID   int `json:"identifier_uid"`
	Owner struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"identifier_owner"`
	Type   string `json:"identifier_type"`
	Number string `json:"identifier_number"`
	Lock   string `json:"lock"`
}

type identList struct {
	Items  []identItem `json:"list_items"`
	Option struct {
		Pagination struct {
			TotalPages int `json:"total_pages"`
		} `json:"pagination"`
	} `json:"list_option"`
}

// identSearchArgs читає критерій з командного рядка (--type+--code або --name).
func identSearchArgs(a *App) (identQuery, bool) {
	q := identQuery{
		Type: strings.TrimSpace(a.Opt.Values["type"]),
		Code: strings.TrimSpace(a.Opt.Values["code"]),
		Name: strings.TrimSpace(a.Opt.Values["name"]),
	}
	byCode := q.Type != "" || q.Code != ""
	if q.Name != "" && byCode {
		fmt.Fprintln(os.Stderr, "Помилка: задайте або --type і --code, або --name, але не все разом")
		return q, false
	}
	if q.Name == "" && (q.Type == "" || q.Code == "") {
		fmt.Fprintln(os.Stderr, "Помилка: потрібні --type <"+strings.Join(identTypes, "|")+"> і --code <код>, або --name <ім'я>")
		return q, false
	}
	if q.Name != "" {
		return q, true
	}
	known := false
	for _, t := range identTypes {
		if strings.EqualFold(t, q.Type) {
			q.Type, known = t, true
		}
	}
	if !known {
		fmt.Fprintf(os.Stderr, "Помилка: невідомий тип %q, допустимі: %s\n", q.Type, strings.Join(identTypes, ", "))
		return q, false
	}
	if err := checkIdentCode(q.Type, q.Code); err != nil {
		fmt.Fprintln(os.Stderr, "Помилка:", err)
		return q, false
	}
	return q, true
}

// Скільки записів запитувати за одну сторінку і максимум сторінок (захист від зациклення).
const (
	identPageSize = 50
	identMaxPages = 200
)

// findIdents читає всі сторінки списку з фільтром і повертає точні збіги.
func findIdents(c *Client, q identQuery) ([]identItem, error) {
	c.retry = true // лише читання — повтор при мережевому збої безпечний
	defer func() { c.retry = false }()
	var found []identItem
	for page := 1; page <= identMaxPages; page++ {
		v := url.Values{}
		v.Set("limit", strconv.Itoa(identPageSize))
		v.Set("page_number", strconv.Itoa(page))
		v.Set("filter", q.filter())
		data, err := c.CallJSON("identifier_list", nil, v, nil)
		if err != nil {
			return nil, err
		}
		var l identList
		if err := json.Unmarshal(data, &l); err != nil {
			return nil, errors.New("некоректна відповідь пристрою на запит списку ідентифікаторів")
		}
		for _, it := range l.Items {
			if q.match(it) {
				found = append(found, it)
			} else {
				logf("%s: пристрій повернув uid %d (%s %s, %s), що не збігається з критерієм — пропущено",
					c.dev.IP, it.UID, it.Type, it.Number, it.Owner.Name)
			}
		}
		if len(l.Items) == 0 || page >= l.Option.Pagination.TotalPages {
			break
		}
	}
	return found, nil
}

// printIdentTable друкує знайдені ідентифікатори за пристроями (у порядку IP).
func (a *App) printIdentTable(title string, devs []*Device, found map[*Device][]identItem) int {
	total := 0
	fmt.Fprintln(a.Out)
	fmt.Fprintln(a.Out, title)
	fmt.Fprintf(a.Out, "%-15s  %-10s  %6s  %-13s  %-24s  %-6s  %s\n", "IP", "модель", "uid", "тип", "код", "замок", "власник")
	for _, d := range devs {
		for _, it := range found[d] {
			fmt.Fprintf(a.Out, "%-15s  %-10s  %6d  %-13s  %-24s  %-6s  %s\n",
				d.IP, d.Model(), it.UID, it.Type, it.Number, it.Lock, it.Owner.Name)
			total++
		}
	}
	return total
}

// searchIdents — спільний крок find-id і del-id: вхід і пошук на кожному пристрої.
// Повертає результати пошуку, знахідки та клієнти з чинним входом (для видалення).
func (a *App) searchIdents(q identQuery) ([]Result, map[*Device][]identItem, map[*Device]*Client) {
	var mu sync.Mutex
	found := map[*Device][]identItem{}
	clients := map[*Device]*Client{}
	a.printHeader("Пошук ідентифікаторів: " + q.text())
	res := a.RunAll(func(d *Device) Result {
		c, fail := a.connect(d)
		if fail != nil {
			return *fail
		}
		items, err := findIdents(c, q)
		if err != nil {
			return opFail(err)
		}
		if len(items) == 0 {
			return Result{Status: StSkipped, Detail: "не знайдено"}
		}
		mu.Lock()
		found[d], clients[d] = items, c
		mu.Unlock()
		return Result{Status: StOK, Detail: fmt.Sprintf("знайдено %d", len(items))}
	})
	return res, found, clients
}

// devicesWith — пристрої зі знахідками у порядку IP.
func devicesWith(found map[*Device][]identItem) []*Device {
	var ips []string
	byIP := map[string]*Device{}
	for d := range found {
		ips = append(ips, d.IP)
		byIP[d.IP] = d
	}
	sortIPs(ips)
	devs := make([]*Device, 0, len(ips))
	for _, ip := range ips {
		devs = append(devs, byIP[ip])
	}
	return devs
}

func cmdFindIdentifier(a *App) int {
	q, ok := identSearchArgs(a)
	if !ok {
		return 2
	}
	res, found, _ := a.searchIdents(q)
	if len(found) > 0 {
		devs := devicesWith(found)
		n := a.printIdentTable("Знайдені ідентифікатори:", devs, found)
		fmt.Fprintf(a.Out, "Всього: %d на пристроях: %d\n", n, len(devs))
	}
	return a.Summarize(res)
}

func cmdDelIdentifier(a *App) int {
	q, ok := identSearchArgs(a)
	if !ok {
		return 2
	}
	res, found, clients := a.searchIdents(q)
	if len(found) == 0 {
		fmt.Fprintln(a.Out, "\nНічого не знайдено — видаляти нічого.")
		return a.Summarize(res)
	}
	devs := devicesWith(found)
	n := a.printIdentTable("Буде видалено:", devs, found)
	question := fmt.Sprintf("Всього до видалення: %d на пристроях: %d", n, len(devs))
	if a.Opt.Bools["dry-run"] {
		fmt.Fprintln(a.Out, "[перевірка без змін] "+question)
		return a.Summarize(res)
	}
	fmt.Fprintln(a.Out, question)
	if !a.confirm("Видалити перелічені ідентифікатори?") {
		return 0
	}

	// Видалення — лише на пристроях зі знахідками, з тим самим входом.
	all := a.Devices
	a.Devices = devs
	a.printHeader("Видалення ідентифікаторів")
	delRes := a.RunAll(func(d *Device) Result {
		c := clients[d]
		uids := make([]int, 0, len(found[d]))
		for _, it := range found[d] {
			uids = append(uids, it.UID)
		}
		if _, err := c.CallJSON("identifier_delete", nil, nil, map[string]any{"uid_items": uids}); err != nil {
			return opFail(err)
		}
		logf("%s: видалено uid %v", d.IP, uids)
		return Result{Status: StOK, Detail: fmt.Sprintf("видалено %d", len(uids))}
	})
	a.Devices = all

	// Загальний підсумок: для пристроїв зі знахідками — результат видалення, для інших — пошуку.
	byDev := map[*Device]Result{}
	for _, r := range delRes {
		byDev[r.Dev] = r
	}
	for i, r := range res {
		if dr, ok := byDev[r.Dev]; ok {
			res[i] = dr
		}
	}
	return a.Summarize(res)
}
