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
	"github.com/egoist/mygo/ui"
)

// Chinese is offered in Simplified Chinese. Match by language, never country:
// zh-SG, zh-Hant-TW and Chinese preferences in any region all select Chinese.
// An explicit choice takes precedence over the ordered system preferences.
func resolveLanguage(choice string, preferred []string) string {
	if choice == "en" || choice == "zh" {
		return choice
	}
	for _, tag := range preferred {
		language, _, _ := strings.Cut(i18n.Normalize(tag), "-")
		switch language {
		case "en":
			return "en"
		case "zh", "cmn", "yue", "wuu", "nan", "hak", "hsn", "gan":
			return "zh"
		}
	}
	return "en"
}

func (a *application) applyLanguage() {
	if a.window != nil {
		a.preferredLanguages = mygo.App.PreferredLanguages()
	}
	a.language = resolveLanguage(a.cfg.Language, a.preferredLanguages)
	if a.window != nil {
		mygo.App.SetLocale(a.language)
		a.setMenu()
	}
}

//go:embed translations/zh.json
var chineseJSON []byte

var chinese = func() map[string]string {
	var messages map[string]string
	if err := json.Unmarshal(chineseJSON, &messages); err != nil {
		panic(err)
	}
	return messages
}()

func (a *application) trContext(context, source string) string {
	if a.language == "zh" {
		if text, ok := chinese[context+"|"+source]; ok {
			return text
		}
	}
	return source
}

func (a *application) tr(source string, args ...any) string {
	text := source
	if a.language == "zh" {
		if translated, ok := chinese[source]; ok {
			text = translated
		}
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
	a.section(c, a.tr("Language / 语言"), a.tr("Automatic uses your preferred system language. Save settings to apply."), func() {
		choice := "Automatic (system)"
		switch a.cfg.Language {
		case "en":
			choice = "English"
		case "zh":
			choice = "简体中文"
		}
		if a.selectOption(c, &choice, []string{"Automatic (system)", "English", "简体中文"}).Label(a.tr("Interface language / 界面语言")).Width(240).Changed() {
			a.cfg.Language = ""
			switch choice {
			case "English":
				a.cfg.Language = "en"
			case "简体中文":
				a.cfg.Language = "zh"
			}
		}
	})
}

func (a *application) timestamp(t time.Time) string {
	if a.language == "zh" && !t.IsZero() {
		return t.Local().Format("01月02日 15:04:05")
	}
	return timestamp(t)
}

func (a *application) duration(d time.Duration) string {
	if a.language != "zh" {
		return duration(d)
	}
	s := max(int(d.Seconds()), 0)
	if s >= 3600 {
		return fmt.Sprintf("%d小时%02d分", s/3600, (s/60)%60)
	}
	if s >= 60 {
		return fmt.Sprintf("%d分%02d秒", s/60, s%60)
	}
	return fmt.Sprintf("%d秒", s)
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
	if a.language != "zh" || !a.cfg.NativeListening || a.snapshot.Listener.Message == "" {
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
