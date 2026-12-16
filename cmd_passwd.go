package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// pickPasswordCheck: якщо серед вибраних є Android-панелі — суворі вимоги, інакше базові.
func (a *App) pickPasswordCheck(targets []*Device) func(string) error {
	for _, d := range targets {
		if a.Cfg.ProfileFor(d).Name == "android-v2" {
			return checkStrong
		}
	}
	return checkBasic
}

// ---------- passwd-manager ----------
// Обліковий запис manager є лише на Android-панелях (device_type = panel).
// Режими: --info (стан), без опцій (зміна пароля, лише де manager увімкнено),
// --enable (увімкнути зі старим паролем), --force (новий пароль + увімкнути),
// --disable (вимкнути). Перед кожною дією читається стан is_enabled.

// Набір спецсимволів пароля manager — за шаблоном документації AA-12FB.
const managerSpecials = "#?!@$%^&*-"

// checkManager — ^(?=.*[a-z])(?=.*[A-Z])(?=.*\d)(?=.*[#?!@$%^&*-])[a-zA-Z\d#?!@$%^&*-]{8,32}$
func checkManager(p string) error {
	if len(p) < 8 || len(p) > 32 {
		return errors.New("довжина має бути від 8 до 32 символів")
	}
	var lo, up, dg, sp bool
	for _, c := range p {
		switch {
		case c >= 'a' && c <= 'z':
			lo = true
		case c >= 'A' && c <= 'Z':
			up = true
		case c >= '0' && c <= '9':
			dg = true
		case strings.ContainsRune(managerSpecials, c):
			sp = true
		default:
			return fmt.Errorf("недопустимий символ %q (дозволені латинські літери, цифри та %s)", c, managerSpecials)
		}
	}
	if !lo || !up || !dg || !sp {
		return errors.New("потрібні мала й велика латинська літера, цифра та спецсимвол " + managerSpecials)
	}
	return nil
}

const managerPanelsOnly = "manager є лише на панелях"

// splitPanels відокремлює пристрої, які за типом у файлі точно не панелі.
// Пристрої без типу залишаються — тип визначиться після входу.
func splitPanels(devs []*Device) (keep, others []*Device) {
	for _, d := range devs {
		if d.Type != "" && !isPanel(d) {
			others = append(others, d)
		} else {
			keep = append(keep, d)
		}
	}
	return
}

// printGroupedSkip — один рядок замість окремого рядка на кожен пропущений пристрій.
func (a *App) printGroupedSkip(reason string, devs []*Device) {
	if len(devs) == 0 {
		return
	}
	var ips []string
	for _, d := range devs {
		ips = append(ips, d.IP)
	}
	sortIPs(ips)
	list := strings.Join(ips, ", ")
	if len(ips) > 10 {
		list = strings.Join(ips[:10], ", ") + fmt.Sprintf(", … ще %d", len(ips)-10)
	}
	fmt.Fprintf(a.Out, "– пропущено, %s: %d (%s)\n\n", reason, len(devs), list)
	logf("пропущено, %s: %s", reason, strings.Join(ips, ", "))
}

func cmdPasswdManager(a *App) int {
	mode := ""
	for _, m := range []string{"info", "enable", "force", "disable"} {
		if a.Opt.Bools[m] {
			if mode != "" {
				fmt.Fprintf(os.Stderr, "Помилка: --%s і --%s не можна задавати разом\n", mode, m)
				return 2
			}
			mode = m
		}
	}
	if mode != "info" && a.Opt.IPArg == "" {
		fmt.Fprintln(os.Stderr, "Помилка: для зміни облікового запису manager обов'язковий параметр --ip (адреси або all)")
		return 2
	}

	all := a.Devices
	panels, others := splitPanels(all)
	var targets []*Device
	for _, d := range panels {
		if !d.SkipAuth() {
			targets = append(targets, d)
		}
	}

	newPass := ""
	if mode != "info" {
		q := map[string]string{
			"":        "Змінити пароль manager (де manager увімкнено)",
			"enable":  "Увімкнути manager (зі старим паролем)",
			"force":   "Змінити пароль manager і увімкнути його",
			"disable": "Вимкнути manager",
		}[mode]
		if len(others) > 0 {
			q += fmt.Sprintf("; не панелі пропускаються: %d", len(others))
		}
		if !a.planned(q, targets) {
			return 0
		}
		if mode == "" || mode == "force" {
			var err error
			newPass, err = askNewPassword("BASIP_NEW_PASSWORD", "Новий пароль manager", checkManager)
			if err != nil {
				fmt.Fprintln(os.Stderr, "Помилка:", err)
				return 2
			}
		}
	}

	title := map[string]string{"info": "Стан облікового запису manager", "": "Зміна пароля manager",
		"enable": "Увімкнення manager", "force": "Зміна пароля й увімкнення manager", "disable": "Вимкнення manager"}[mode]
	a.Devices = panels
	a.printHeader(title)
	a.printGroupedSkip(managerPanelsOnly, others)

	var mu sync.Mutex
	on, off := 0, 0
	res := a.RunAll(func(d *Device) Result {
		c, fail := a.connect(d)
		if fail != nil {
			return *fail
		}
		if !isPanel(d) {
			return Result{Status: StSkipped, Detail: managerPanelsOnly}
		}
		c.retry = true // читання стану — повтор при мережевому збої безпечний
		enabled, known, err := c.ManagerStatus()
		c.retry = false
		if err != nil {
			return Result{Status: StError, Detail: "не вдалося прочитати стан manager: " + err.Error()}
		}
		if !known {
			return Result{Status: StError, Detail: "не вдалося прочитати стан manager: некоректна відповідь пристрою"}
		}
		set := func(payload map[string]any) error {
			_, err := c.CallJSON("passwd_manager", nil, nil, payload)
			return err
		}
		switch mode {
		case "info":
			mu.Lock()
			if enabled {
				on++
			} else {
				off++
			}
			mu.Unlock()
			if enabled {
				return Result{Status: StOK, Detail: "manager увімкнено"}
			}
			return Result{Status: StOK, Detail: "manager вимкнено"}
		case "":
			if !enabled {
				return Result{Status: StSkipped, Detail: "manager вимкнено (--enable або --force)"}
			}
			if err := set(map[string]any{"is_enabled": true, "new_password": newPass}); err != nil {
				return opFail(err)
			}
			return Result{Status: StOK, Detail: "пароль manager змінено"}
		case "enable":
			if enabled {
				return Result{Status: StSkipped, Detail: "вже увімкнено"}
			}
			if err := set(map[string]any{"is_enabled": true}); err != nil {
				var oe *OpError
				if errors.As(err, &oe) && strings.Contains(strings.ToLower(oe.Msg), "new_password") {
					return Result{Status: StError, Detail: "панель вимагає новий пароль для ввімкнення — використайте --force"}
				}
				return opFail(err)
			}
			return Result{Status: StOK, Detail: "manager увімкнено"}
		case "force":
			if err := set(map[string]any{"is_enabled": true, "new_password": newPass}); err != nil {
				return opFail(err)
			}
			if enabled {
				return Result{Status: StOK, Detail: "пароль manager змінено"}
			}
			return Result{Status: StOK, Detail: "пароль manager змінено, manager увімкнено"}
		case "disable":
			if !enabled {
				return Result{Status: StSkipped, Detail: "вже вимкнено"}
			}
			if err := set(map[string]any{"is_enabled": false}); err != nil {
				return opFail(err)
			}
			return Result{Status: StOK, Detail: "manager вимкнено"}
		}
		return Result{Status: StError, Detail: "невідомий режим"}
	})
	a.Devices = all
	for _, d := range others {
		res = append(res, Result{Dev: d, Status: StSkipped, Detail: managerPanelsOnly})
	}
	if mode == "info" && on+off > 0 {
		fmt.Fprintf(a.Out, "\nManager: увімкнено %d | вимкнено %d\n", on, off)
	}
	return a.Summarize(res)
}

// ---------- passwd-admin ----------

func cmdPasswdAdmin(a *App) int {
	if a.File == nil {
		fmt.Fprintln(os.Stderr, "Помилка: для зміни пароля admin потрібен файл пристроїв (у нього записується новий хеш)")
		return 2
	}
	targets := a.eligible(nil)
	if !a.planned("Змінити пароль admin", targets) {
		return 0
	}
	// Чи є серед вибраних пристрої, прошивка яких вимагає старий пароль.
	needOld := false
	for _, d := range targets {
		if a.NewClient(d).NeedsOld("passwd_admin") {
			needOld = true
			break
		}
	}
	oldPass := ""
	if needOld {
		oldPass = os.Getenv("BASIP_OLD_PASSWORD")
		if oldPass == "" {
			p, err := readSecret("Поточний пароль admin (потрібен частині прошивок): ")
			if err != nil || p == "" {
				fmt.Fprintln(os.Stderr, "Помилка: поточний пароль не введено")
				return 2
			}
			oldPass = p
		}
	}
	newPass, err := askNewPassword("BASIP_NEW_PASSWORD", "Новий пароль admin", a.pickPasswordCheck(targets))
	if err != nil {
		fmt.Fprintln(os.Stderr, "Помилка:", err)
		return 2
	}
	oldHash, newHash := MD5Of(oldPass), MD5Of(newPass)

	a.printHeader("Зміна пароля admin")
	var mu sync.Mutex
	var changed []*Device
	res := a.RunAll(func(d *Device) Result {
		if d.SkipAuth() {
			return Result{Status: StSkipped, Detail: skipOKText}
		}
		c := a.NewClient(d)
		if c.NeedsOld("passwd_admin") && !strings.EqualFold(d.PasswordHash(), oldHash) {
			// Старий пароль підходить лише до пристроїв з відповідним хешем — інші не чіпаємо.
			return Result{Status: StSkipped, Detail: "старий пароль не збігається з хешем у файлі"}
		}
		c, fail := a.connect(d)
		if fail != nil {
			return *fail
		}
		if err := c.SetPassword("passwd_admin", oldPass, newPass, nil); err != nil {
			return opFail(err)
		}
		// Перевірка: вхід з новим паролем. Якщо не вдався — перевіряємо, чи діє старий.
		chk := a.NewClient(d)
		if err := chk.Login(adminUser, newHash); err != nil {
			chk2 := a.NewClient(d)
			if err2 := chk2.Login(adminUser, d.PasswordHash()); err2 == nil {
				return Result{Status: StError, Detail: "пристрій відповів успіхом, але пароль не змінився"}
			}
			return Result{Status: StError, Detail: "УВАГА: вхід ні з новим, ні зі старим паролем не вдався — перевірте пристрій вручну"}
		}
		mu.Lock()
		changed = append(changed, d)
		mu.Unlock()
		return Result{Status: StOK, Detail: "пароль admin змінено, вхід з новим паролем перевірено"}
	})
	if len(changed) > 0 {
		var ips []string
		for _, d := range changed {
			if d.InFile {
				a.File.SetSecret(d, newHash)
			} else {
				d.Secret = newHash
				a.File.AppendDevice(d)
			}
			ips = append(ips, d.IP)
		}
		sortIPs(ips)
		bak, err := a.File.Save()
		if err != nil {
			fmt.Fprintln(os.Stderr, "ПОМИЛКА оновлення файлу пристроїв:", err)
			fmt.Fprintln(os.Stderr, "Новий хеш для пристроїв", strings.Join(ips, ", "), "—", newHash)
		} else {
			fmt.Fprintf(a.Out, "\nПароль змінено на %d пристроях. Хеш оновлено у %s (резервна копія: %s)\n",
				len(changed), filepath.Base(a.File.Path), bak)
		}
	}
	return a.Summarize(res)
}

