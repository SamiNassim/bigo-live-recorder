package app

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"bigo-live-recorder/internal/monitor"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/i18n"
	_ "github.com/egoist/mygo/locales/zh-Hans"
	_ "github.com/egoist/mygo/locales/zh-Hant"
	"github.com/egoist/mygo/ui"
)

// An explicit choice takes precedence over the ordered system preferences.
// Keep the saved "zh" choice as Simplified Chinese for existing installations.
// Region refines an already Chinese language preference; it never selects Chinese
// for another language. An explicit script always takes precedence over region.
func resolveLanguage(choice string, preferred []string) string {
	if choice == "en" || choice == "zh" || choice == "zh-Hant" {
		return choice
	}
	for _, tag := range preferred {
		normalized := i18n.Normalize(tag)
		language, _, _ := strings.Cut(normalized, "-")
		switch language {
		case "en":
			return "en"
		case "zh", "cmn", "yue", "wuu", "nan", "hak", "hsn", "gan":
			return chineseScript(normalized, language)
		}
	}
	return "en"
}

func chineseScript(tag, language string) string {
	var region string
	for _, part := range strings.Split(tag, "-")[1:] {
		if len(part) == 1 {
			break // Extensions and private-use subtags do not choose the UI script.
		}
		switch part {
		case "Hans":
			return "zh"
		case "Hant":
			return "zh-Hant"
		}
		if len(part) == 2 || len(part) == 3 && part[0] >= '0' && part[0] <= '9' {
			region = part
		}
	}
	switch region {
	case "TW", "HK", "MO":
		return "zh-Hant"
	case "CN", "SG", "MY":
		return "zh"
	}
	if language == "yue" || language == "nan" {
		return "zh-Hant"
	}
	return "zh"
}

// initializeLanguage saves detection once. Subsequent launches use the saved
// language, including after the operating system's preferred language changes.
func (a *application) initializeLanguage(preferred []string) error {
	if a.cfg.Language != "" {
		a.language = resolveLanguage(a.cfg.Language, nil)
		return nil
	}
	a.language = resolveLanguage("", preferred)
	a.cfg.Language = a.language
	cfg := a.store.Config()
	cfg.Language = a.language
	return a.store.SaveConfig(cfg)
}

func (a *application) applyLanguage() {
	a.language = resolveLanguage(a.cfg.Language, nil)
	if a.window != nil {
		mygo.App.SetLocale(a.language)
		a.setMenu()
	}
}

//go:embed translations/zh.json
var chineseJSON []byte

//go:embed translations/zh-Hant.json
var traditionalChineseJSON []byte

var (
	chinese            = readTranslations(chineseJSON)
	traditionalChinese = readTranslations(traditionalChineseJSON)
)

func readTranslations(data []byte) map[string]string {
	var messages map[string]string
	if err := json.Unmarshal(data, &messages); err != nil {
		panic(err)
	}
	return messages
}

func (a *application) translations() map[string]string {
	switch a.language {
	case "zh":
		return chinese
	case "zh-Hant":
		return traditionalChinese
	default:
		return nil
	}
}

func (a *application) trContext(context, source string) string {
	if text, ok := a.translations()[context+"|"+source]; ok {
		return text
	}
	return source
}

func (a *application) tr(source string, args ...any) string {
	text := source
	if translated, ok := a.translations()[source]; ok {
		text = translated
	}
	if len(args) > 0 {
		return fmt.Sprintf(text, args...)
	}
	return text
}

// Keep settings and filter keys independent of their displayed translations.
func (a *application) selectOption(c *ui.Context, value *string, options []string) ui.Element {
	labels := make([]string, len(options))
	selected := a.tr(*value)
	for i, option := range options {
		labels[i] = a.tr(option)
	}
	control := ui.Select(c, &selected, labels)
	if control.Changed() {
		for i, label := range labels {
			if label == selected {
				*value = options[i]
				break
			}
		}
	}
	return control
}

func (a *application) languageSettings(c *ui.Context) {
	a.section(c, a.tr("Language / 语言"), a.tr("Detected on first launch. Save settings to change your language."), func() {
		choice := "English"
		switch a.cfg.Language {
		case "en":
			choice = "English"
		case "zh":
			choice = "简体中文"
		case "zh-Hant":
			choice = "繁體中文"
		}
		if a.selectOption(c, &choice, []string{"English", "简体中文", "繁體中文"}).Label(a.tr("Interface language / 界面语言")).Width(240).Changed() {
			switch choice {
			case "English":
				a.cfg.Language = "en"
			case "简体中文":
				a.cfg.Language = "zh"
			case "繁體中文":
				a.cfg.Language = "zh-Hant"
			}
		}
	})
}

func (a *application) timestamp(t time.Time) string {
	if a.translations() != nil && !t.IsZero() {
		return t.Local().Format("01月02日 15:04:05")
	}
	return timestamp(t)
}

func (a *application) duration(d time.Duration) string {
	if a.translations() == nil {
		return duration(d)
	}
	s := max(int(d.Seconds()), 0)
	if s >= 3600 {
		return a.tr("%dh %02dm", s/3600, (s/60)%60)
	}
	if s >= 60 {
		return a.tr("%dm %02ds", s/60, s%60)
	}
	return a.tr("%ds", s)
}

func (a *application) nextCheckText(c *ui.Context, row monitor.Row, text string) string {
	if strings.HasPrefix(text, "In ") {
		return a.tr("In %s", a.duration(row.NextCheck.Sub(c.Now())))
	}
	return a.tr(text)
}

func (a *application) accountStatusMessage() string {
	if a.account != nil && a.accountError == nil {
		return a.tr("Authenticated as %s · BIGO ID %s", a.account.Name, a.account.ID)
	}
	return a.tr(a.accountMessage)
}

func (a *application) listenerMessage(message string) string {
	if a.translations() == nil || !a.cfg.NativeListening || a.snapshot.Listener.Message == "" {
		return a.tr(message)
	}
	text := a.tr("Native listener: %s", a.tr(a.snapshot.Listener.State))
	if a.snapshot.Listener.State == "error" || a.snapshot.Listener.State == "unavailable" {
		text += " · " + a.tr("See Logs for details.")
	}
	return text
}

func (a *application) ffmpegProgressText() string {
	if rest, ok := strings.CutPrefix(a.ffmpegProgress, "Downloading FFmpeg…"); ok {
		return a.tr("Downloading FFmpeg…") + rest
	}
	return a.tr(a.ffmpegProgress)
}

func (a *application) groupName(g recordingGroup) string {
	if g.hostName == "" && g.broadcast.StreamerID == "" {
		return a.tr("Multi-guest broadcast")
	}
	return g.name()
}

func (a *application) recordingTitle(tree *recordingTree, key recordingKey) (string, string) {
	r := tree.file(key)
	name, detail := tree.recordingTitle(key)
	if clip := tree.clips[key.ID]; clip > 0 {
		return a.tr("Clip %d", clip), ""
	}
	if r.ID == "replay:"+r.BroadcastID {
		return a.tr(name), a.tr(detail)
	}
	if r.BroadcastID != "" {
		if r.GuestName == "" && r.GuestID == "" {
			name = a.tr("Unidentified guest")
		}
		kind, rest, found := strings.Cut(detail, " · ")
		detail = a.tr(kind)
		if found {
			detail += " · " + rest
		}
	}
	return name, detail
}
