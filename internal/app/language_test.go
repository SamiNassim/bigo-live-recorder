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
		{"Taiwan", "", []string{"zh-TW"}, "zh"},
		{"Hong Kong", "", []string{"zh-HK"}, "zh"},
		{"Macao", "", []string{"zh-MO"}, "zh"},
		{"Traditional", "", []string{"zh-Hant"}, "zh"},
		{"Malaysia", "", []string{"zh-MY"}, "zh"},
		{"Chinese elsewhere", "", []string{"zh-Hans-US"}, "zh"},
		{"Mandarin", "", []string{"cmn-Hans"}, "zh"},
		{"Cantonese", "", []string{"yue-Hant-HK"}, "zh"},
		{"POSIX", "", []string{"zh_SG.UTF-8"}, "zh"},
		{"first supported preference", "", []string{"fr", "zh-SG", "en"}, "zh"},
		{"English preferred", "", []string{"en-SG", "zh-SG"}, "en"},
		{"explicit English", "en", []string{"zh-SG"}, "en"},
		{"explicit Chinese", "zh", []string{"en-US"}, "zh"},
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
	for source, translated := range chinese {
		if strings.TrimSpace(translated) == "" {
			t.Errorf("empty translation: %q", source)
		}
		if !reflect.DeepEqual(format.FindAllString(source, -1), format.FindAllString(translated, -1)) {
			t.Errorf("translation changes placeholders: %q", source)
		}
	}
	invariant := []string{"English", "简体中文", "MB", "GB", "mkv", "mp4", "ts", "ERROR", "WARN", "INFO", "DEBUG"}
	check := func(source string) {
		t.Helper()
		if _, ok := chinese[source]; !ok && !slices.Contains(invariant, source) {
			t.Errorf("missing Chinese translation: %q", source)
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

func TestNativeLanguageSettingPersistsAndAppliesOnSave(t *testing.T) {
	a := accountFixture(t)
	cfg := a.store.Config()
	cfg.NativeListening = false
	cfg.FFmpegPath = filepath.Join(t.TempDir(), "missing-ffmpeg")
	if err := a.store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	a.cfg = cfg
	a.engine = monitor.New(a.store, a.log)
	t.Cleanup(a.engine.Close)
	tt := ui.NewTester(a.languageSettings, 600, 230)
	if err := tt.Click("Automatic (system)"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("简体中文"); err != nil {
		t.Fatal(err)
	}
	if a.cfg.Language != "zh" || a.language != "en" || !a.unsavedSettings() || a.store.Config().Language != "" {
		t.Fatal("draft choice was lost or applied before saving")
	}
	if err := a.saveSettings(a.settingsConfig()); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if a.language != "zh" || a.unsavedSettings() || !tt.HasText("语言 / Language") {
		t.Fatal("saved language was not applied", tt.Texts())
	}
	reopened, err := state.Open(a.store.Directory())
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Config().Language != "zh" {
		t.Fatal("explicit language was not restored")
	}
	if err := tt.Click("简体中文"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("English"); err != nil {
		t.Fatal(err)
	}
	if err := a.saveSettings(a.settingsConfig()); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if a.language != "en" || !tt.HasText("Language / 语言") {
		t.Fatal("switching back to English failed")
	}
	if err := tt.Click("English"); err != nil {
		t.Fatal(err)
	}
	a.preferredLanguages = []string{"zh-SG"}
	if err := tt.Click("Automatic (system)"); err != nil {
		t.Fatal(err)
	}
	if err := a.saveSettings(a.settingsConfig()); err != nil {
		t.Fatal(err)
	}
	if a.store.Config().Language != "" || a.language != "zh" {
		t.Fatal("automatic language choice was not restored")
	}
}

func TestChineseNativeViewsAndControls(t *testing.T) {
	for _, theme := range []string{"dark", "light"} {
		t.Run(theme, func(t *testing.T) {
			a := accountFixture(t)
			a.preview = true
			a.seedPreview()
			a.language, a.cfg.Theme = "zh", theme
			tt := ui.NewTester(a.view, 1050, 650)
			tt.SetLocale("zh")
			if !tt.HasText("主播") || !tt.HasText("录制文件") || !tt.HasText("●  已暂停监测") || !tt.HasText("●  直播中（上次检查）") {
				t.Fatal("Chinese navigation or presence labels missing", tt.Texts())
			}
			a.ffmpeg = false
			tt.Frame()
			if !tt.HasText("●  未检测到 FFmpeg") {
				t.Fatal("missing FFmpeg status is not translated")
			}
			button, ok := tt.Find("+  添加主播")
			if !ok || button.X+button.W > 1050 {
				t.Fatal("translated header is clipped", button)
			}
			if err := tt.Click("所有状态"); err != nil {
				t.Fatal(err)
			}
			if err := tt.Click("未开播"); err != nil {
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
			if !slices.Contains(tt.Menu(), "暂停录制") || !slices.Contains(tt.Menu(), "暂停监测") {
				t.Fatal("translated independent pause controls missing", tt.Menu())
			}
			tt.CloseMenu()
			if err := tt.Click("+  添加主播"); err != nil {
				t.Fatal(err)
			}
			if _, ok := tt.Find("自定义名称"); !tt.HasText("添加主播") || !ok {
				t.Fatal("add dialog is not translated", tt.Texts())
			}
			if err := tt.Click("取消"); err != nil {
				t.Fatal(err)
			}
			for _, page := range []string{"日志", "录制文件", "设置", "主播"} {
				if err := tt.Click(page); err != nil {
					t.Fatal(err)
				}
			}
			a.page = "settings"
			tt.Frame()
			languageControl, ok := tt.Find("界面语言 / Interface language")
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
						heading, _ := tt.Find("语言 / Language")
						viewport, _ := tt.Find("设置内容")
						a.settingsScroll.Y += heading.Y - viewport.Y - 25
					}
					tt.Frame()
					file, err := os.Create(filepath.Join(dir, "chinese-"+page+"-"+theme+".png"))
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

func TestChineseSplitControlsKeepStableConfiguration(t *testing.T) {
	a := accountFixture(t)
	a.language, a.page = "zh", "settings"
	a.splitMode = "By duration"
	tt := ui.NewTester(a.view, 1400, 1100)
	control, ok := tt.Find("录制分段间隔")
	if !ok {
		t.Fatal("translated split control is missing")
	}
	viewport, _ := tt.Find("设置内容")
	a.settingsScroll.Y += control.Y - viewport.Y - 80
	tt.Frame()
	if err := tt.Click("30 分钟"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("1 小时"); err != nil {
		t.Fatal(err)
	}
	if a.splitChoice != "1 hour" || a.settingsConfig().SplitMinutes != 60 {
		t.Fatal("Chinese duration selector changed configuration semantics")
	}
	if err := tt.Click("按时长"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("按文件大小"); err != nil {
		t.Fatal(err)
	}
	if a.splitMode != "By file size" || a.settingsConfig().SplitBytes != 2*state.BytesPerGB {
		t.Fatal("Chinese size selector changed configuration semantics")
	}
}

func TestChineseFormattingPreservesUserData(t *testing.T) {
	a := &application{language: "zh"}
	if got := a.tr("%s is live. Your recording has started.", "Live"); got != "Live 已开播，录制已开始。" {
		t.Fatal("streamer name was translated", got)
	}
	if a.duration(3661*time.Second) != "1小时01分" || a.timestamp(time.Time{}) != "—" {
		t.Fatal("Chinese date or duration formatting failed")
	}
	tree := buildRecordingTree([]state.Recording{{ID: "file", Name: "Recording", BroadcastID: "room", GuestName: "Video", GuestID: "100001"}}, nil)
	name, detail := a.recordingTitle(&tree, recordingKey{ID: "file"})
	if name != "Video" || detail != "视频 · 100001" {
		t.Fatal("guest identity was translated or the media label was not", name, detail)
	}
}
