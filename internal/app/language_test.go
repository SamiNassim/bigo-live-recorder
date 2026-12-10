package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"bigo-live-recorder/internal/monitor"
	"bigo-live-recorder/internal/state"
	"github.com/egoist/mygo/ui"
)

func TestLanguageSelectionUsesPreferencesRatherThanCountry(t *testing.T) {
	for _, tc := range []struct {
		name, choice string
		preferred    []string
		want         string
	}{
		{"no preference", "", nil, "en"},
		{"unsupported", "", []string{"fr-FR"}, "en"},
		{"Chinese", "", []string{"zh"}, "zh"},
		{"China", "", []string{"zh-CN"}, "zh"},
		{"Singapore Chinese", "", []string{"zh-SG"}, "zh"},
		{"Singapore English", "", []string{"en-SG"}, "en"},
		{"Singapore Tamil", "", []string{"ta-SG"}, "en"},
		{"Simplified Singapore", "", []string{"zh-Hans-SG"}, "zh"},
		{"Taiwan", "", []string{"zh-TW"}, "zh-Hant"},
		{"Hong Kong", "", []string{"zh-HK"}, "zh-Hant"},
		{"Macao", "", []string{"zh-MO"}, "zh-Hant"},
		{"Traditional", "", []string{"zh-Hant"}, "zh-Hant"},
		{"Malaysia", "", []string{"zh-MY"}, "zh"},
		{"Chinese elsewhere", "", []string{"zh-Hans-US"}, "zh"},
		{"Mandarin", "", []string{"cmn-Hans"}, "zh"},
		{"Cantonese", "", []string{"yue-Hant-HK"}, "zh-Hant"},
		{"POSIX", "", []string{"zh_SG.UTF-8"}, "zh"},
		{"first supported preference", "", []string{"fr", "zh-SG", "en"}, "zh"},
		{"English preferred", "", []string{"en-SG", "zh-SG"}, "en"},
		{"explicit English", "en", []string{"zh-SG"}, "en"},
		{"explicit Chinese", "zh", []string{"en-US"}, "zh"},
		{"saved Simplified beats Traditional system", "zh", []string{"zh-TW"}, "zh"},
		{"explicit Traditional", "zh-Hant", []string{"zh-SG"}, "zh-Hant"},
		{"Traditional Singapore", "", []string{"zh-Hant-SG"}, "zh-Hant"},
		{"Simplified Taiwan", "", []string{"zh-Hans-TW"}, "zh"},
		{"Simplified Hong Kong", "", []string{"zh-Hans-HK"}, "zh"},
		{"Traditional elsewhere", "", []string{"zh-Hant-US"}, "zh-Hant"},
		{"Traditional POSIX", "", []string{"zh_TW.UTF-8"}, "zh-Hant"},
		{"mixed case", "", []string{"ZH_hAnT_sG"}, "zh-Hant"},
		{"Traditional preferred", "", []string{"fr", "zh-Hant-TW", "zh-Hans-SG"}, "zh-Hant"},
		{"Simplified preferred", "", []string{"zh-Hans-SG", "zh-Hant-TW"}, "zh"},
		{"English Hong Kong", "", []string{"en-HK", "zh-Hant"}, "en"},
		{"Cantonese default", "", []string{"yue"}, "zh-Hant"},
		{"Cantonese mainland", "", []string{"yue-CN"}, "zh"},
		{"Simplified Cantonese", "", []string{"yue-Hans-HK"}, "zh"},
		{"Min Nan", "", []string{"nan-TW"}, "zh-Hant"},
		{"format region does not change script", "", []string{"zh-CN-u-rg-twzzzz"}, "zh"},
		{"private-use Hans does not change script", "", []string{"zh-TW-x-hans"}, "zh-Hant"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveLanguage(tc.choice, tc.preferred); got != tc.want {
				t.Fatalf("language = %q, want %q", got, tc.want)
			}
		})
	}
}

// A dropped or changed printf placeholder can corrupt counts, paths or names
// even when a translation looks correct. Check every catalog entry and every
// literal translation/selector in the native views for coverage.
func TestChineseCatalogCoverageAndPlaceholders(t *testing.T) {
	format := regexp.MustCompile(`%(?:\[[0-9]+\])?[-+# 0]*[0-9]*(?:\.[0-9]+)?[a-zA-Z%]`)
	catalogs := map[string]map[string]string{"zh": chinese, "zh-Hant": traditionalChinese}
	for locale, messages := range catalogs {
		if len(messages) != len(chinese) {
			t.Errorf("%s has %d messages; want %d", locale, len(messages), len(chinese))
		}
		for source, translated := range messages {
			if _, ok := chinese[source]; !ok {
				t.Errorf("%s has an unknown translation key: %q", locale, source)
			}
			if strings.TrimSpace(translated) == "" {
				t.Errorf("%s has an empty translation: %q", locale, source)
			}
			if !reflect.DeepEqual(format.FindAllString(source, -1), format.FindAllString(translated, -1)) {
				t.Errorf("%s changes placeholders: %q", locale, source)
			}
		}
	}
	invariant := []string{"English", "简体中文", "繁體中文", "MB", "GB", "mkv", "mp4", "ts", "ERROR", "WARN", "INFO", "DEBUG"}
	check := func(source string) {
		t.Helper()
		for locale, messages := range catalogs {
			if _, ok := messages[source]; !ok && !slices.Contains(invariant, source) {
				t.Errorf("%s is missing translation: %q", locale, source)
			}
		}
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	literal := func(expr ast.Expr) string {
		if text, ok := expr.(*ast.BasicLit); ok && text.Kind == token.STRING {
			value, _ := strconv.Unquote(text.Value)
			return value
		}
		return ""
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		tree, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(tree, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			method, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch method.Sel.Name {
			case "tr":
				if source := literal(call.Args[0]); source != "" {
					check(source)
				}
			case "trContext":
				check(literal(call.Args[0]) + "|" + literal(call.Args[1]))
			case "selectOption":
				if options, ok := call.Args[2].(*ast.CompositeLit); ok {
					for _, option := range options.Elts {
						check(literal(option))
					}
				}
			}
			return true
		})
	}
}

func TestLanguageDetectionIsSavedOnlyOnFirstLaunch(t *testing.T) {
	for _, tc := range []struct {
		preferred, changed, want string
	}{
		{"en-SG", "zh-TW", "en"},
		{"zh-SG", "zh-TW", "zh"},
		{"zh-TW", "zh-SG", "zh-Hant"},
		{"fr-FR", "zh-Hant", "en"},
	} {
		t.Run(tc.preferred, func(t *testing.T) {
			a := accountFixture(t)
			original := a.store.Config()
			if err := a.initializeLanguage([]string{tc.preferred}); err != nil {
				t.Fatal(err)
			}
			want := original
			want.Language = tc.want
			if a.language != tc.want || a.cfg != want || a.store.Config() != want || a.unsavedSettings() {
				t.Fatal("first launch did not persist only the detected language")
			}
			file := filepath.Join(a.store.Directory(), "config.json")
			before, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			reopened, err := state.Open(a.store.Directory())
			if err != nil {
				t.Fatal(err)
			}
			next := newApplication(reopened, a.log)
			t.Cleanup(next.cancel)
			if err := next.initializeLanguage([]string{tc.changed}); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if next.language != tc.want || next.store.Config() != want || string(before) != string(after) {
				t.Fatal("later launch ignored or rewrote the saved language")
			}
		})
	}
}

func TestFirstLanguageSaveFailureRemainsUnsaved(t *testing.T) {
	a := accountFixture(t)
	saved := a.store.Config()
	file := filepath.Join(a.store.Directory(), "config.json")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(file, 0700); err != nil {
		t.Fatal(err)
	}
	if err := a.initializeLanguage([]string{"zh-TW"}); err == nil {
		t.Fatal("language initialization hid a failed configuration write")
	}
	if a.language != "zh-Hant" || a.cfg.Language != "zh-Hant" || a.store.Config() != saved || !a.unsavedSettings() {
		t.Fatal("failed language persistence changed saved settings or hid the draft")
	}
}

func TestNativeLanguageSettingPersistsAndAppliesOnSave(t *testing.T) {
	a := accountFixture(t)
	cfg := a.store.Config()
	cfg.NativeListening = false
	cfg.FFmpegPath = filepath.Join(t.TempDir(), "missing-ffmpeg")
	if err := a.store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	a.cfg = cfg
	if err := a.initializeLanguage([]string{"en-US"}); err != nil {
		t.Fatal(err)
	}
	a.engine = monitor.New(a.store, a.log)
	t.Cleanup(a.engine.Close)
	tt := ui.NewTester(a.languageSettings, 600, 230)
	current, previousLanguage := "English", "en"
	for _, tc := range []struct{ label, language, heading string }{
		{"简体中文", "zh", "语言 / Language"},
		{"繁體中文", "zh-Hant", "語言 / Language"},
		{"English", "en", "Language / 语言"},
	} {
		if err := tt.Click(current); err != nil {
			t.Fatal(err)
		}
		for _, option := range []string{"English", "简体中文", "繁體中文"} {
			if !tt.HasText(option) {
				t.Fatal("language option missing", option)
			}
		}
		if tt.HasText("Automatic (system)") {
			t.Fatal("language settings still offer continuous detection")
		}
		if err := tt.Click(tc.label); err != nil {
			t.Fatal(err)
		}
		if a.cfg.Language != tc.language || a.language != previousLanguage || !a.unsavedSettings() || a.store.Config().Language != previousLanguage {
			t.Fatal("draft language was lost or applied before saving")
		}
		if err := a.saveSettings(a.settingsConfig()); err != nil {
			t.Fatal(err)
		}
		tt.Frame()
		if a.language != tc.language || a.unsavedSettings() || !tt.HasText(tc.heading) {
			t.Fatal("saved language was not applied", tt.Texts())
		}
		reopened, err := state.Open(a.store.Directory())
		if err != nil {
			t.Fatal(err)
		}
		next := newApplication(reopened, a.log)
		t.Cleanup(next.cancel)
		if err := next.initializeLanguage([]string{"zh-SG"}); err != nil {
			t.Fatal(err)
		}
		if next.language != tc.language || reopened.Config().Language != tc.language {
			t.Fatal("explicit language was not restored on the next launch")
		}
		current, previousLanguage = tc.label, tc.language
	}
}

func TestChineseNativeViewsAndControls(t *testing.T) {
	for _, language := range []string{"zh", "zh-Hant"} {
		for _, theme := range []string{"dark", "light"} {
			t.Run(language+"/"+theme, func(t *testing.T) {
				a := accountFixture(t)
				a.preview = true
				a.seedPreview()
				a.language, a.cfg.Language, a.cfg.Theme = language, language, theme
				expect := chineseTestText(language)
				tt := ui.NewTester(a.view, 1050, 650)
				tt.SetLocale(language)
				if !tt.HasText("主播") || !tt.HasText(expect("录制文件", "錄製檔案")) || !tt.HasText(expect("●  已暂停监测", "●  已暫停監測")) || !tt.HasText(expect("●  直播中（上次检查）", "●  直播中（上次檢查）")) {
					t.Fatal("Chinese navigation or presence labels missing", tt.Texts())
				}
				a.ffmpeg = false
				tt.Frame()
				if !tt.HasText(expect("●  未检测到 FFmpeg", "●  未偵測到 FFmpeg")) {
					t.Fatal("missing FFmpeg status is not translated")
				}
				button, ok := tt.Find(expect("+  添加主播", "+  新增主播"))
				if !ok || button.X+button.W > 1050 {
					t.Fatal("translated header is clipped", button)
				}
				if err := tt.Click(expect("所有状态", "所有狀態")); err != nil {
					t.Fatal(err)
				}
				if err := tt.Click(expect("未开播", "未開播")); err != nil {
					t.Fatal(err)
				}
				if a.status != "Offline" || len(a.streamerRows()) != 2 {
					t.Fatal("translated filter changed the underlying status", a.status)
				}
				a.status = "All statuses"
				tt.Frame()
				if err := tt.Click("Luna 的操作"); err != nil {
					t.Fatal(err)
				}
				if !slices.Contains(tt.Menu(), expect("暂停录制", "暫停錄製")) || !slices.Contains(tt.Menu(), expect("暂停监测", "暫停監測")) {
					t.Fatal("translated independent pause controls missing", tt.Menu())
				}
				tt.CloseMenu()
				if err := tt.Click(expect("+  添加主播", "+  新增主播")); err != nil {
					t.Fatal(err)
				}
				if _, ok := tt.Find(expect("自定义名称", "自訂名稱")); !tt.HasText(expect("添加主播", "新增主播")) || !ok {
					t.Fatal("add dialog is not translated", tt.Texts())
				}
				input, _ := tt.Find(expect("自定义名称", "自訂名稱"))
				tt.RightClickAt(input.X+10, input.Y+input.H/2)
				if !slices.Contains(tt.Menu(), expect("粘贴", "貼上")) {
					t.Fatal("native editing controls use the wrong script", tt.Menu())
				}
				tt.CloseMenu()
				if err := tt.Click("取消"); err != nil {
					t.Fatal(err)
				}
				for _, page := range []string{expect("日志", "日誌"), expect("录制文件", "錄製檔案"), expect("设置", "設定"), "主播"} {
					if err := tt.Click(page); err != nil {
						t.Fatal(err)
					}
				}
				a.page = "settings"
				tt.Frame()
				languageControl, ok := tt.Find(expect("界面语言 / Interface language", "介面語言 / Interface language"))
				if !ok || languageControl.X+languageControl.W > 1050 {
					t.Fatal("language selector is missing or clipped", languageControl)
				}
				if dir := os.Getenv("BIGO_UI_SNAPSHOTS"); dir != "" {
					if err := os.MkdirAll(dir, 0755); err != nil {
						t.Fatal(err)
					}
					for _, page := range []string{"streamers", "settings", "recordings", "logs", "language"} {
						a.settingsScroll.Y = 0
						a.page = page
						if page == "language" {
							a.page = "settings"
							tt.Frame()
							heading, _ := tt.Find(expect("语言 / Language", "語言 / Language"))
							viewport, _ := tt.Find(expect("设置内容", "設定內容"))
							a.settingsScroll.Y += heading.Y - viewport.Y - 25
						}
						tt.Frame()
						file, err := os.Create(filepath.Join(dir, "chinese-"+language+"-"+page+"-"+theme+".png"))
						if err != nil {
							t.Fatal(err)
						}
						err = png.Encode(file, tt.Image())
						closeErr := file.Close()
						if err != nil || closeErr != nil {
							t.Fatal(err, closeErr)
						}
					}
				}
			})
		}
	}
}

func TestChineseSplitControlsKeepStableConfiguration(t *testing.T) {
	for _, language := range []string{"zh", "zh-Hant"} {
		t.Run(language, func(t *testing.T) {
			expect := chineseTestText(language)
			a := accountFixture(t)
			a.language, a.page = language, "settings"
			a.splitMode = "By duration"
			tt := ui.NewTester(a.view, 1400, 1100)
			control, ok := tt.Find(expect("录制分段间隔", "錄製分段間隔"))
			if !ok {
				t.Fatal("translated split control is missing")
			}
			viewport, _ := tt.Find(expect("设置内容", "設定內容"))
			a.settingsScroll.Y += control.Y - viewport.Y - 80
			tt.Frame()
			if err := tt.Click(expect("30 分钟", "30 分鐘")); err != nil {
				t.Fatal(err)
			}
			if err := tt.Click(expect("1 小时", "1 小時")); err != nil {
				t.Fatal(err)
			}
			if a.splitChoice != "1 hour" || a.settingsConfig().SplitMinutes != 60 {
				t.Fatal("Chinese duration selector changed configuration semantics")
			}
			if err := tt.Click(expect("按时长", "按時長")); err != nil {
				t.Fatal(err)
			}
			if err := tt.Click(expect("按文件大小", "按檔案大小")); err != nil {
				t.Fatal(err)
			}
			if a.splitMode != "By file size" || a.settingsConfig().SplitBytes != 2*state.BytesPerGB {
				t.Fatal("Chinese size selector changed configuration semantics")
			}

		})
	}
}

func TestChineseFormattingPreservesUserData(t *testing.T) {
	for _, language := range []string{"zh", "zh-Hant"} {
		t.Run(language, func(t *testing.T) {
			a := &application{language: language}
			expect := chineseTestText(language)
			if got := a.tr("%s is live. Your recording has started.", "Live"); got != expect("Live 已开播，录制已开始。", "Live 已開播，錄製已開始。") {
				t.Fatal("streamer name was translated", got)
			}
			if a.duration(3661*time.Second) != expect("1小时01分", "1小時01分") || a.duration(61*time.Second) != "1分01秒" || a.duration(2*time.Second) != "2秒" || a.timestamp(time.Time{}) != "—" {
				t.Fatal("Chinese date or duration formatting failed")
			}
			tree := buildRecordingTree([]state.Recording{{ID: "file", Name: "Recording", BroadcastID: "room", GuestName: "Video", GuestID: "100001"}}, nil)
			name, detail := a.recordingTitle(&tree, recordingKey{ID: "file"})
			if name != "Video" || detail != expect("视频 · 100001", "視訊 · 100001") {
				t.Fatal("guest identity was translated or the media label was not", name, detail)
			}
		})
	}
}

func chineseTestText(language string) func(string, string) string {
	return func(simplified, traditional string) string {
		if language == "zh-Hant" {
			return traditional
		}
		return simplified
	}
}
