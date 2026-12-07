package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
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
