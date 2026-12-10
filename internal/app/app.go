// Package app implements the desktop interface entirely with mygo NativeUI.
package app

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"bigo-live-recorder/internal/assets"
	"bigo-live-recorder/internal/bigo"
	"bigo-live-recorder/internal/fault"
	"bigo-live-recorder/internal/logging"
	"bigo-live-recorder/internal/monitor"
	"bigo-live-recorder/internal/network"
	"bigo-live-recorder/internal/recording"
	"bigo-live-recorder/internal/state"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

const Name = "BIGO Live Recorder"

var Version = "dev"

type application struct {
	store  *state.Store
	log    *logging.Log
	engine *monitor.Engine
	window *mygo.Window
	ctx    context.Context
	cancel context.CancelFunc

	logo           *ui.Bitmap
	lightLogo      *ui.Bitmap
	avatars        map[string]*ui.Bitmap
	avatarLoading  map[string]bool
	avatarUsed     map[string]uint64
	avatarRetry    map[string]time.Time
	avatarClock    uint64
	cfg            state.Config
	snapshot       monitor.Snapshot
	data           state.Data
	logs           []logging.Entry
	dataRevision   uint64
	logRevision    uint64
	replayProgress map[string]recording.ReplayProgress
	replayRevision uint64
	streamRows     tableCache[monitor.Row]
	logRowsCache   tableCache[logging.Entry]
	recordRows     tableCache[state.Recording]
	recordTree     recordingTree

	language string

	page                           string
	query, status, priority, order string
	logQuery, level                string
	streamList, logList            ui.ListState
	startupProgressShown           bool
	startupReadyUntil              time.Time
	recordList                     ui.OutlineState[recordingKey]
	recordSelection                int
	settingsScroll                 ui.ScrollState
	accountSettingsRequested       bool
	clearHistoryOpen               bool
	toasts                         []string

	addOpen, renameOpen, removeOpen              bool
	addID, addName                               string
	renameID, renameName, removeID               string
	message, accountMessage                      string
	account                                      *bigo.Account
	accountCookie                                string
	accountError                                 error
	busy, validating                             bool
	ffmpeg, preview                              bool
	ffmpegOpen, ffmpegInstalling, ffmpegChecking bool
	ffmpegProgress, ffmpegError                  string
	ffmpegCancel                                 context.CancelFunc

	normalSeconds, coldSeconds, delaySeconds float64
	splitChoice                              string
	splitMinutes                             float64
	splitMode, splitSizeUnit                 string
	splitSize                                float64
	cookieEditedAt                           time.Time
	cookieLastChecked                        string
}

func newApplication(store *state.Store, log *logging.Log) *application {
	ctx, cancel := context.WithCancel(context.Background())
	a := &application{store: store, log: log, ctx: ctx, cancel: cancel, cfg: store.Config(), page: "streamers", status: "All statuses", priority: "All priorities", order: "Last recorded", level: "All levels", recordSelection: -1}
	a.language = resolveLanguage(a.cfg.Language, nil)
	a.data, a.dataRevision = store.DataSince(0)
	a.logo, _ = decodeThumbnail(assets.DarkIcon, logoPixels)
	a.lightLogo, _ = decodeThumbnail(assets.Icon, logoPixels)
	a.avatars = make(map[string]*ui.Bitmap)
	a.avatarLoading = make(map[string]bool)
	a.avatarUsed = make(map[string]uint64)
	a.avatarRetry = make(map[string]time.Time)
	a.loadNumbers()
	_, err := recording.FindFFmpeg(a.cfg.FFmpegPath)
	a.ffmpeg = err == nil
	return a
}
func (a *application) loadNumbers() {
	a.normalSeconds = float64(a.cfg.PollSeconds)
	a.coldSeconds = float64(a.cfg.ColdSeconds)
	a.delaySeconds = float64(a.cfg.RequestDelaySeconds)
	a.splitMinutes = float64(a.cfg.SplitMinutes)
	a.splitMode = "Off"
	a.splitSizeUnit = a.cfg.SplitSizeUnit
	if a.splitSizeUnit == "" {
		a.splitSizeUnit = "GB"
	}
	a.splitSize = 2 * float64(state.BytesPerGB) / a.splitSizeScale()
	if a.cfg.SplitBytes > 0 {
		a.splitMode = "By file size"
		a.splitSize = float64(a.cfg.SplitBytes) / a.splitSizeScale()
	} else if a.cfg.SplitMinutes > 0 {
		a.splitMode = "By duration"
	}
	switch a.cfg.SplitMinutes {
	case 0:
		a.splitChoice = "30 minutes"
		a.splitMinutes = 30
	case 30:
		a.splitChoice = "30 minutes"
	case 60:
		a.splitChoice = "1 hour"
	default:
		a.splitChoice = "Custom"
	}
}
func (a *application) update(fn func()) {
	if a.window != nil {
		a.window.Update(fn)
	} else {
		fn()
	}
}
func (a *application) refresh() { a.refreshVisible() }

// Refresh every snapshot, but repaint only when the current page or sidebar
// shows the change. Hidden pages read the latest data when they are opened.
func (a *application) refreshVisible() bool {
	listener := a.snapshot.Listener
	queueTargets := a.snapshot.QueueTargets
	records := a.data.Recordings
	broadcasts := a.data.Broadcasts
	previousProgress := a.replayProgress
	dataRevision, logRevision := a.dataRevision, a.logRevision
	snapshotChanged := false
	replayChanged := false
	if a.engine != nil {
		a.snapshot, snapshotChanged = a.engine.SnapshotIfChanged(a.snapshot)
		if progress, revision := a.engine.ReplayProgressSince(a.replayRevision); revision != a.replayRevision {
			a.replayProgress, a.replayRevision = progress, revision
			replayChanged = true
		}
	}
	if data, revision := a.store.DataSince(a.dataRevision); revision != a.dataRevision {
		a.data, a.dataRevision = data, revision
	}
	if entries, revision := a.log.EntriesSince(a.logRevision); revision != a.logRevision {
		a.logs, a.logRevision = entries, revision
	}
	// A hidden table must not pin messages or paths from an obsolete snapshot.
	if snapshotChanged && a.page != "streamers" && a.streamRows.invalidate(a.snapshot.Rows) {
		a.streamList.Key, a.streamList.CellMenu = nil, nil
	}
	if dataRevision != a.dataRevision && a.page != "recordings" {
		if a.recordRows.invalidate(a.data.Recordings) || !slices.Equal(broadcasts, a.data.Broadcasts) {
			a.recordTree = recordingTree{}
			a.recordList.List.Key, a.recordList.List.CellMenu, a.recordList.List.Label = nil, nil, nil
		}
	}
	if logRevision != a.logRevision && a.page != "logs" && a.logRowsCache.invalidate(a.logs) {
		a.logList.Key, a.logList.CellMenu = nil, nil
	}
	a.pruneAvatars()
	sidebarChanged := listener != a.snapshot.Listener
	switch a.page {
	case "logs":
		return sidebarChanged || logRevision != a.logRevision
	case "recordings":
		return sidebarChanged || replayChanged && a.visibleReplayProgressChanged(previousProgress) || dataRevision != a.dataRevision && (!slices.Equal(records, a.data.Recordings) || !slices.Equal(broadcasts, a.data.Broadcasts))
	case "settings":
		return sidebarChanged || queueTargets != a.snapshot.QueueTargets
	default:
		return sidebarChanged || snapshotChanged
	}
}

func (a *application) refreshBackground() {
	if a.window == nil {
		a.refresh()
		return
	}
	mygo.RunOnMain(func() {
		if a.ctx.Err() == nil && a.refreshVisible() {
			a.window.Invalidate()
		}
	})
}
func (a *application) work(fn func() error) {
	if a.busy {
		return
	}
	a.busy = true
	a.message = ""
	go func() {
		err := fn()
		a.update(func() {
			a.busy = false
			if err != nil {
				a.message = err.Error()
			}
			a.refresh()
		})
	}()
}
func (a *application) openFolder(path string) {
	go func() {
		err := os.MkdirAll(path, 0755)
		if err == nil {
			err = mygo.Shell.OpenPath(path)
		}
		if err != nil {
			a.update(func() { a.message = err.Error() })
		}
	}()
}

func Run(dir string, preview bool) error {
	store, err := state.Open(dir)
	if err != nil {
		return err
	}
	log, err := logging.Open(dir)
	if err != nil {
		return err
	}
	mygo.App.SetName(Name)
	mygo.App.SetLanguages("en", "zh", "zh-Hant")
	if packagedVersion := mygo.App.Version(); packagedVersion != "" {
		Version = packagedVersion
	}
	mygo.App.SetVersion(Version)
	if !mygo.App.RequestSingleInstanceLock() {
		log.Close()
		return nil
	}
	previousCrash, crashErr := logging.CaptureCrashes(dir)
	if crashErr != nil {
		log.WriteError("WARN", "diagnostics", "Could not enable crash reports; unexpected exits may lack a saved stack trace.", crashErr)
	}
	if previousCrash != "" {
		log.Write("WARN", "diagnostics", "The previous run crashed. Its diagnostic stack trace is saved in "+filepath.Base(previousCrash)+" in the configuration folder.")
	}
	log.WriteDetails("INFO", "app", "Application started",
		fmt.Sprintf("App version: %s. Platform: %s/%s. Preview mode: %t.", Version, runtime.GOOS, runtime.GOARCH, preview), nil)
	a := newApplication(store, log)
	mygo.App.SetWindowStateStore(windowStore{store})
	a.preview = preview
	if preview {
		a.seedPreview()
	} else {
		a.engine = monitor.New(store, log)
	}
	a.refresh()
	var stopping sync.Once
	var finished atomic.Bool
	closed := make(chan struct{})
	shutdown := func() {
		stopping.Do(func() {
			log.Write("INFO", "app", "Closing the application; finalizing active recordings and cancelling background processing.")
			go func() {
				defer close(closed)
				a.cancel()
				if a.engine != nil {
					a.engine.Close()
				}
				log.Write("INFO", "app", "Application closed cleanly")
				log.Close()
				finished.Store(true)
				mygo.App.Quit()
			}()
		})
	}
	mygo.App.OnBeforeQuit(func(e *mygo.QuitEvent) {
		if !finished.Load() {
			e.PreventDefault()
			shutdown()
		}
	})
	mygo.App.OnWindowAllClosed(func() { mygo.App.Quit() })
	mygo.App.OnSecondInstance(func(_ []string, _ string) {
		if a.window != nil {
			a.window.Show()
			a.window.Focus()
		}
	})
	mygo.App.WhenReady(func() {
		mygo.Theme.SetSource(mygo.ThemeSource(a.cfg.Theme))
		if a.cfg.Language == "" {
			if err := a.initializeLanguage(mygo.App.PreferredLanguages()); err != nil {
				a.message = "Could not save the detected language. Try Save settings again."
				a.log.WriteError("WARN", "settings", a.message, err)
			}
		}
		mygo.App.SetLocale(a.language)
		a.window = mygo.NewWindow(mygo.WindowOptions{Title: Name, StateKey: "main", Width: 1400, Height: 900, MinWidth: 1050, MinHeight: 650, Content: ui.View(a.view), BackgroundColor: "light-dark(#eef1f5, #14171d)"})
		_ = a.window.SetIcon(assets.Icon)
		a.setMenu()
		go a.updates()
		if !a.preview {
			a.checkFFmpeg(true)
		}
	})
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	go func() {
		select {
		case <-signals:
			mygo.App.Quit()
		case <-a.ctx.Done():
		}
	}()
	err = mygo.App.Run()
	shutdown()
	<-closed
	return err
}

func (a *application) updates() {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var snapshot monitor.Snapshot
	var maintenanceError string
	dataRevision, logRevision := a.store.DataRevision(), a.log.Revision()
	var replayRevision uint64
	maintenance := time.NewTicker(5 * time.Second)
	defer maintenance.Stop()
	var events <-chan monitor.Event
	if a.engine != nil {
		events = a.engine.Events()
	}
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-maintenance.C:
			if !a.preview {
				_, err := a.store.PruneMissingRecordings()
				if err == nil && a.engine != nil {
					err = a.engine.PruneMissingBroadcasts()
				}
				if err != nil {
					if detail := fault.Details(err); detail != maintenanceError {
						a.log.WriteError("WARN", "recordings", "Could not save recording history cleanup: "+fault.Reason(err)+". The app will retry automatically.", err)
						maintenanceError = detail
					}
				} else {
					maintenanceError = ""
				}
			}
		case <-tick.C:
			// All comparison state belongs to this goroutine. Window.Update posts
			// asynchronously; it must not share mutable UI fields with this loop.
			changed := false
			replayChanged := false
			if a.engine != nil {
				snapshot, changed = a.engine.SnapshotIfChanged(snapshot)
				if revision := a.engine.ReplayProgressRevision(); revision != replayRevision {
					replayRevision = revision
					replayChanged = true
				}
			}
			nextData, nextLog := a.store.DataRevision(), a.log.Revision()
			if changed || replayChanged || nextData != dataRevision || nextLog != logRevision {
				dataRevision, logRevision = nextData, nextLog
				a.refreshBackground()
			}
		case event := <-events:
			a.update(func() {
				a.refresh()
				if a.store.Config().Notifications && mygo.NotificationsSupported() {
					n := mygo.NewNotification(mygo.NotificationOptions{Title: a.tr("Recording started"), Body: a.tr("%s is live. Your recording has started.", event.Name), Group: "recordings"})
					n.OnClick(func() { a.window.Show(); a.window.Focus(); a.page = "streamers"; a.window.Invalidate() })
					if err := n.Show(); err != nil {
						a.log.WriteError("WARN", "notifications", "Could not show the desktop notification: "+fault.Reason(err)+". Recording has started and is unaffected.", err)
					}
				}
			})
		}
	}
}

func (a *application) view(c *ui.Context) {
	dark := c.Theme().Dark
	if a.cfg.Theme != "system" {
		dark = a.cfg.Theme == "dark"
	}
	c.SetTheme(palette(dark))
	a.autoValidateCookie(c)
	t := c.Theme()
	if a.message != "" {
		c.AddToast(ui.Toast{Title: a.tr(a.message), Type: "error", Timeout: 6 * time.Second})
		a.message = ""
	}
	for _, message := range a.toasts {
		c.AddToast(ui.Toast{Title: a.tr(message), Type: "success"})
	}
	a.toasts = nil
	ui.Row(c).Fill().AlignItems(ui.Stretch).Children(func() {
		a.sidebar(c)
		ui.Column(c).Grow(1).MinWidth(0).Padding(28).Gap(22).Children(func() {
			if a.preview {
				ui.Text(c, a.tr("DESIGN PREVIEW · monitoring is disabled")).FontSize(11).TextColor(t.Warning)
			}
			switch a.page {
			case "recordings":
				a.recordings(c)
			case "logs":
				a.logsPage(c)
			case "settings":
				a.settings(c)
			default:
				a.streamers(c)
			}
		})
	})
	a.dialogs(c)
}

func (a *application) sidebar(c *ui.Context) {
	t := c.Theme()
	background := ui.Hex("#181b22")
	logo := a.logo
	if !t.Dark {
		background = ui.Hex("#e7ebf1")
		logo = a.lightLogo
	}
	ui.Column(c).Width(220).Shrink(0).Padding(20, 14).Gap(24).Background(background).Border(1, t.Border).Children(func() {
		ui.Column(c).Padding(14, 10, 20, 10).Gap(14).Children(func() {
			if logo != nil {
				ui.Image(c, logo).Size(66, 66)
			}
			ui.Text(c, "BIGO LIVE").FontSize(18).FontWeight(700)
			ui.Text(c, a.tr("RECORDER")).FontSize(11).FontWeight(600).TextColor(t.TextMuted)
		})
		ui.Sidebar(c, &a.page, func() {
			for _, nav := range []struct{ id, label string }{{"streamers", "Streamers"}, {"recordings", "Recordings"}, {"logs", "Logs"}, {"settings", "Settings"}} {
				a.navigationItem(c, nav.id, a.tr(nav.label), a.page == nav.id)
			}
		}).Width(192).Grow(1).Background(background)
		ui.Column(c).Padding(14, 10).Gap(12).Children(func() {
			ui.Divider(c)
			a.sessionIndicator(c)
			ffmpeg := "FFmpeg not found"
			color := t.Warning
			if a.ffmpeg {
				ffmpeg = "FFmpeg ready"
				color = t.Success
			}
			ui.Text(c, "●  "+a.tr(ffmpeg)).FontSize(12).TextColor(color)
			listener := a.tr("Native listener: %s", a.tr(a.snapshot.Listener.State))
			listenerColor := t.TextMuted
			switch a.snapshot.Listener.State {
			case "connecting", "retrying", "partial", "unavailable":
				listenerColor = t.Warning
			case "connected":
				listenerColor = t.Success
			case "error":
				listenerColor = t.Danger
			}
			if !a.store.Config().NativeListening {
				listener = a.tr("Queued polling")
				listenerColor = t.TextMuted
			}
			ui.Row(c).AlignItems(ui.Center).Gap(7).Children(func() {
				ui.Icon(c, connectionIcon).Size(15, 15).TextColor(listenerColor)
				ui.Text(c, listener).FontSize(11).TextColor(listenerColor).MaxLines(2).Grow(1)
			})
			ui.Text(c, "v"+Version).FontSize(10).TextColor(t.TextMuted)
		})
	})
}

func (a *application) header(c *ui.Context, title, subtitle string, action func()) {
	ui.Row(c).AlignItems(ui.Center).Gap(16).FillWidth().Children(func() {
		ui.Column(c).Grow(1).Gap(7).Children(func() {
			ui.Text(c, title).FontSize(30).FontWeight(700)
			ui.Text(c, subtitle).TextColor(c.Theme().TextMuted).FontSize(12)
		})
		if action != nil {
			action()
		}
	})
}

func (a *application) validateCookie() {
	if a.validating {
		return
	}
	raw := a.cfg.Cookie
	proxy := a.cfg.Proxy
	a.cookieLastChecked = raw
	cookie, err := bigo.ParseCookie(raw)
	a.account = nil
	a.accountCookie = ""
	a.accountError = err
	if err != nil || cookie == "" {
		a.accountMessage = "Paste the uniqid cookie first."
		if err != nil {
			a.accountMessage = err.Error()
		}
		return
	}
	route, err := network.New(proxy)
	if err != nil {
		a.accountError = err
		a.accountMessage = err.Error()
		return
	}
	a.validating = true
	a.accountMessage = "Validating account…"
	go func() {
		defer route.CloseIdleConnections()
		client := bigo.NewClient()
		client.SetRoute(route)
		client.Configure(cookie, time.Second)
		ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
		defer cancel()
		account, err := client.Account(ctx)
		a.update(func() {
			a.validating = false
			if a.cfg.Cookie != raw || a.cfg.Proxy != proxy {
				a.accountMessage = "Connection settings changed; validate again."
				a.cookieLastChecked = ""
				return
			}
			if err != nil {
				a.accountError = err
				a.accountMessage = err.Error()
			} else {
				a.account = &account
				a.accountCookie = cookie
				a.accountError = nil
				a.accountMessage = "Authenticated as " + account.Name + " · BIGO ID " + account.ID
			}
		})
	}()
}

func (a *application) cookieChanged() {
	a.cookieEditedAt = time.Now()
	a.cookieLastChecked = ""
	a.account = nil
	a.accountCookie = ""
	a.accountError = nil
	a.accountMessage = ""
}

func (a *application) autoValidateCookie(c *ui.Context) {
	if a.preview || a.validating || strings.TrimSpace(a.cfg.Cookie) == "" || a.cookieLastChecked == a.cfg.Cookie {
		return
	}
	if remaining := 800*time.Millisecond - time.Since(a.cookieEditedAt); remaining > 0 {
		c.After(remaining)
		return
	}
	a.validateCookie()
}

func (a *application) choosePath(directory bool, destination *string) {
	title := a.tr("Choose a path")
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Parent: a.window, Title: title, Directory: directory, CreateDirectories: directory})
		a.update(func() {
			if err != nil {
				a.message = err.Error()
			} else if len(paths) > 0 {
				*destination = paths[0]
				if destination == &a.cfg.FFmpegPath {
					a.ffmpeg = false
					a.checkFFmpeg(false)
				}
			}
		})
	}()
}

func (a *application) seedPreview() {
	a.snapshot.Listener.State = "connected"
	a.snapshot.Listener.Connected = true
	a.snapshot.Listener.ReadyTargets = 6
	a.snapshot.Listener.TotalTargets = 6
	a.snapshot.Listener.Message = "Shared native listener connected · 6 subscriptions ready"
	for i, name := range []string{"Luna", "Maya", "Nora", "Clara", "Sofia", "Elena"} {
		s := state.Streamer{ID: fmt.Sprintf("100120%d", i), Name: name, AddedAt: time.Now().Add(-24 * time.Hour), LastRecordedAt: time.Now().Add(-time.Duration(i) * time.Hour)}
		r := monitor.Row{Streamer: s, Status: "Offline", LastCheck: time.Now().Add(-time.Minute), LiveCheckedAt: time.Now().Add(-time.Minute)}
		if i < 2 {
			r.Status = "Recording"
			r.Live = true
			r.StartedAt = time.Now().Add(-time.Duration(14+i*11) * time.Minute)
			a.snapshot.Recording++
		}
		if i == 4 {
			r.Status = "Monitoring paused"
			r.Streamer.Paused = true
			a.snapshot.MonitoringPaused++
		}
		if i == 3 {
			r.Status = "Live"
			r.Live = true
			r.Streamer.RecordingPaused = true
			a.snapshot.RecordingPaused++
		}
		if i == 5 {
			r.Streamer.LowPriority = true
		}
		a.snapshot.Rows = append(a.snapshot.Rows, r)
	}
	a.snapshot.QueueTargets = len(a.snapshot.Rows) - a.snapshot.MonitoringPaused - a.snapshot.Recording
}

// Keep file-system operations outside view-building callbacks.
func (a *application) reveal(path string) {
	if path != "" {
		mygo.Shell.ShowItemInFolder(filepath.Clean(path))
	}
}
func (a *application) paste(target *string) {
	*target = strings.TrimSpace(mygo.Clipboard.ReadText())
}

type windowStore struct{ store *state.Store }

func (w windowStore) LoadWindowStates() (map[string]mygo.WindowState, error) {
	return map[string]mygo.WindowState{"main": mygo.WindowState(w.store.Config().Window)}, nil
}
func (w windowStore) SaveWindowStates(states map[string]mygo.WindowState) error {
	return w.store.SaveWindow(state.Window(states["main"]))
}

func (a *application) setMenu() {
	mygo.App.SetMenu(mygo.NewMenu([]*mygo.MenuItem{
		{Role: mygo.RoleAppMenu},
		{Label: a.tr("File"), Submenu: []*mygo.MenuItem{
			{Label: a.tr("Add streamer…"), Accelerator: "CmdOrCtrl+N", Click: func(_ *mygo.MenuItem, _ *mygo.Window) { a.addOpen = true; a.window.Invalidate() }},
			{Label: a.tr("Open recordings"), Accelerator: "CmdOrCtrl+O", Click: func(_ *mygo.MenuItem, _ *mygo.Window) { a.openFolder(a.cfg.RecordingPath) }},
			{Label: a.tr("Settings…"), Accelerator: "CmdOrCtrl+,", Click: func(_ *mygo.MenuItem, _ *mygo.Window) { a.page = "settings"; a.window.Invalidate() }},
			mygo.Separator(), {Role: mygo.RoleQuit},
		}},
		{Role: mygo.RoleEditMenu}, {Role: mygo.RoleWindowMenu},
	}))
}
