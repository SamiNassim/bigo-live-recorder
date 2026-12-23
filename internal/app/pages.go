package app

import (
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"bigo-live-recorder/internal/bigo"
	"bigo-live-recorder/internal/monitor"
	"bigo-live-recorder/internal/state"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

func (a *application) streamers(c *ui.Context) {
	t := c.Theme()
	a.header(c, a.tr("Streamers"), a.tr("%d streamers  ·  %d recording  ·  %d recording paused  ·  %d monitoring paused", len(a.snapshot.Rows), a.snapshot.Recording, a.snapshot.RecordingPaused, a.snapshot.MonitoringPaused), func() {
		if ui.PrimaryButton(c, a.tr("+  Add streamer")).Height(36).Clicked() {
			a.addOpen = true
		}
	})
	a.streamerStartup(c)
	ui.Column(c).Grow(1).MinHeight(0).FillWidth().Background(t.Surface).Border(1, t.Border).Radius(8).Children(func() {
		ui.Row(c).Padding(16).Gap(10).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
			ui.SearchField(c, &a.query).Placeholder(a.tr("Search streamers…")).Label(a.tr("Search streamers")).Grow(1).MinWidth(140).Height(34)
			a.selectOption(c, &a.status, []string{"All statuses", "Recording", "Live", "Offline", "Account inactive", "Recording paused", "Monitoring paused", "Needs attention", "Setup needed", "Waiting", "Finalizing"}).Width(160).Height(34).Label(a.tr("Filter status"))
			a.selectOption(c, &a.priority, []string{"All priorities", "Normal priority", "Low priority"}).Width(150).Height(34).Label(a.tr("Filter priority"))
			a.selectOption(c, &a.order, []string{"Last recorded", "Name", "Date added", "Status"}).Width(144).Height(34).Label(a.tr("Sort streamers"))
		})
		ui.Divider(c)
		rows := a.streamerRows()
		a.streamList.Key = func(i int) any { return rows[i].Streamer.ID }
		a.streamList.KeepOffset = true
		a.streamList.CellMenu = func(m *ui.Menu, row, _ int) { a.streamMenu(m, rows[row]) }
		if len(rows) == 0 {
			ui.Column(c).Grow(1).FillWidth().Center().Gap(12).Children(func() {
				title, subtitle := "No streamers yet", "Set up your session in Settings, then add a BIGO ID."
				if len(a.snapshot.Rows) > 0 {
					title = "No matching streamers"
					subtitle = "Try another search or filter."
				}
				ui.Text(c, a.tr(title)).FontSize(20).FontWeight(600)
				ui.Text(c, a.tr(subtitle)).TextColor(t.TextMuted)
			})
		} else {
			columns := []ui.TableColumn{{Title: a.tr("Streamer"), MinWidth: 160}, {Title: a.tr("Status"), Width: 160}, {Title: a.tr("Duration"), Width: 80}, {Title: a.tr("Last recorded"), Width: 140}, {Title: a.tr("Next check"), Width: 100}, {Title: a.tr("Priority"), Width: 80}, {Title: "", ID: "actions", Width: 52, Fixed: true}}
			cfg := a.store.Config()
			first, last := a.streamList.Visible()
			ui.Table(c, &a.streamList, columns, len(rows), func(row, col int) {
				r := rows[row]
				switch col {
				case 0:
					ui.Row(c).Height(58).Gap(12).AlignItems(ui.Center).Children(func() {
						initial, _ := utf8.DecodeRuneInString(r.Streamer.DisplayName())
						if avatar := a.avatar(c, r.Streamer.Avatar); avatar != nil {
							ui.Image(c, avatar).Label(a.tr("Avatar for %s", r.Streamer.ID)).Size(34, 34).Radius(17)
						} else {
							ui.Box(c).Size(34, 34).Radius(17).Background(t.Accent.Alpha(0.15)).Center().Children(func() { ui.Text(c, strings.ToUpper(string(initial))).FontWeight(600).TextColor(t.Accent) })
						}
						ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
							ui.Text(c, r.Streamer.DisplayName()).FontWeight(600).SingleLine()
							ui.Text(c, r.Streamer.ID).FontSize(11).TextColor(t.TextMuted).SingleLine()
						})
					})
				case 1:
					marker, color := "●  ", t.TextMuted
					detail := a.tr(r.Error)
					switch r.Status {
					case "Recording":
						color = t.Danger
					case "Live":
						color = t.Success
					case "Monitoring paused", "Needs attention":
						color = t.Warning
					case "Checking", "Starting", "Waiting for host", "Waiting for guest media":
						color = t.Accent
					case "Account inactive":
						marker, color = "⊘  ", ui.Hex("#7544a5")
						if t.Dark {
							color = ui.Hex("#c6a4f5")
						}
						detail = a.tr("BIGO has hidden this profile (code 407). It may reappear when the streamer signs in again.")
					}
					ui.Column(c).Gap(4).Children(func() {
						if !r.LiveCheckedAt.IsZero() {
							if detail != "" {
								detail += "\n"
							}
							detail += a.tr("Last verified: %s", a.timestamp(r.LiveCheckedAt))
						}
						label := r.Status
						audioRoom := r.RoomKind == bigo.RoomAudioMultiGuest
						if audioRoom {
							detail += "\n" + a.tr("Audio-only multi-guest room. Each speaker's original audio is saved separately when recording is enabled.")
						}
						excluded := r.Streamer.SkipMultiGuest && r.RoomKind.MultiGuest()
						if cfg.NativeListening && !cfg.PollingBackup && (r.Streamer.RecordingPaused || excluded) {
							if label == "Live" {
								label = "Live (last check)"
							}
							detail += "\n" + a.tr("Native-only presence is last confirmed status; it is updated on events, not continuously polled.")
						}
						ui.Text(c, marker+a.tr(label)).FontSize(12).TextColor(color).SingleLine().Tooltip(detail)
						if excluded {
							ui.Text(c, a.tr("Multi-guest disabled")).FontSize(10).TextColor(t.Warning).SingleLine()
						} else if audioRoom {
							ui.Text(c, a.tr("Multi-guest room")).FontSize(10).TextColor(t.TextMuted).SingleLine().Tooltip(a.tr("Audio-only room. Each speaker's original audio is saved separately."))
						} else if r.RoomKind == bigo.RoomHybridMultiGuest {
							ui.Text(c, a.tr("Multi-guest room")).FontSize(10).TextColor(t.TextMuted).SingleLine().Tooltip(a.tr("Each participant's original video and audio are saved separately."))
						} else if r.Live {
							ui.Text(c, a.tr("Normal room")).FontSize(10).TextColor(t.TextMuted).SingleLine()
						}
						if r.Streamer.RecordingPaused && !r.Streamer.Paused {
							ui.Text(c, a.tr("Recording paused")).FontSize(10).TextColor(t.Warning)
						}
					})
				case 2:
					label := "—"
					if !r.StartedAt.IsZero() {
						elapsed := c.Now().Sub(r.StartedAt)
						if row >= first && row <= last {
							refreshClock(c, elapsed, false)
						}
						label = a.duration(elapsed)
					}
					ui.Text(c, label).FontSize(12)
				case 3:
					ui.Text(c, a.timestamp(r.Streamer.LastRecordedAt)).FontSize(11).TextColor(t.TextMuted)
				case 4:
					listening := cfg.NativeListening && a.snapshot.Listener.Confirmed(r.Streamer.UID)
					label := nextCheckText(c, r, row >= first && row <= last, listening)
					color := t.TextMuted
					if label == "Listening" {
						color = t.Success
					}
					ui.Text(c, a.nextCheckText(c, r, label)).FontSize(11).TextColor(color)
				case 5:
					label := "Normal"
					if r.Streamer.LowPriority {
						label = "Low"
					}
					ui.Text(c, a.tr(label)).FontSize(11).TextColor(t.TextMuted)
				case 6:
					ui.ButtonBase(c).Label(a.tr("Actions for %s", r.Streamer.DisplayName())).Size(32, 30).Radius(5).Border(1, t.Border).Background(t.Surface).Children(func() {
						ui.Icon(c, dotsIcon).Size(18, 18)
					}).Menu(func(m *ui.Menu) { a.streamMenu(m, r) })
				}
			}).Grow(1).MinHeight(0).FillWidth()
		}
		ui.Divider(c)
		ui.Row(c).Padding(14, 18).FillWidth().Children(func() {
			ui.Text(c, a.tr("%d of %d streamers", len(rows), len(a.snapshot.Rows))).FontSize(11).TextColor(t.TextMuted).Grow(1)
			ui.Text(c, a.tr("Sorted by %s", a.tr(strings.ToLower(a.order)))).FontSize(11).TextColor(t.TextMuted)
		})
	})
}

func (a *application) streamMenu(m *ui.Menu, r monitor.Row) {
	s := r.Streamer
	if m.Item(a.tr("Open BIGO page")).Chosen() {
		_ = mygo.Shell.OpenExternal("https://www.bigo.tv/" + s.ID)
	}
	if m.Item(a.tr("Rename…")).Chosen() {
		a.renameID = s.ID
		a.renameName = s.CustomName
		a.renameOpen = true
	}
	pause := "Pause monitoring"
	if s.Paused {
		pause = "Resume monitoring"
	}
	recordingAction := "Pause recording"
	if s.RecordingPaused {
		recordingAction = "Resume recording"
	}
	if m.Item(a.tr(recordingAction)).Disabled(a.preview).Chosen() {
		a.work(func() error {
			if err := a.engine.SetRecordingPaused(s.ID, !s.RecordingPaused); err != nil {
				return err
			}
			message := "Recording paused; monitoring remains active"
			if s.RecordingPaused {
				message = "Recording enabled; checking stream"
			}
			if s.Paused {
				message = "Recording preference saved; monitoring is still paused"
			}
			a.update(func() { a.toasts = append(a.toasts, message) })
			return nil
		})
	}
	guestAction := "Disable multi-guest recording"
	if s.SkipMultiGuest {
		guestAction = "Enable multi-guest recording"
	}
	if m.Item(a.tr(guestAction)).Disabled(a.preview).Chosen() {
		a.work(func() error {
			return a.engine.Edit(s.ID, func(v *state.Streamer) { v.SkipMultiGuest = !s.SkipMultiGuest })
		})
	}
	if m.Item(a.tr(pause)).Disabled(a.preview).Chosen() {
		a.work(func() error { return a.engine.SetMonitoringPaused(s.ID, !s.Paused) })
	}
	priority := "Set low priority"
	if s.LowPriority {
		priority = "Set normal priority"
	}
	if m.Item(a.tr(priority)).Disabled(a.preview).Chosen() {
		a.work(func() error { return a.engine.Edit(s.ID, func(v *state.Streamer) { v.LowPriority = !v.LowPriority }) })
	}
	if r.Status == "Recording" || r.Status == "Waiting for host" && r.Path != "" {
		m.Separator()
		if m.Item(a.tr("Show recording in folder")).Chosen() {
			a.reveal(r.Path)
		}
	}
	m.Separator()
	if m.Item(a.tr("Remove streamer…")).Disabled(a.preview).Chosen() {
		a.removeID = s.ID
		a.removeOpen = true
	}
}

func (a *application) logsPage(c *ui.Context) {
	t := c.Theme()
	a.header(c, a.tr("Logs"), a.tr("Monitoring, listener, and recording events from this device."), func() {
		if ui.Button(c, a.tr("Open log folder")).Clicked() {
			a.openFolder(a.store.Directory())
		}
	})
	ui.Column(c).Grow(1).MinHeight(0).FillWidth().Background(t.Surface).Border(1, t.Border).Radius(8).Children(func() {
		ui.Row(c).Padding(16).Gap(12).FillWidth().Children(func() {
			ui.SearchField(c, &a.logQuery).Placeholder(a.tr("Search logs…")).Label(a.tr("Search logs")).Grow(1).Height(34)
			a.selectOption(c, &a.level, []string{"All levels", "ERROR", "WARN", "INFO", "DEBUG"}).Label(a.tr("Log level")).Width(144).Height(34)
			if ui.Button(c, a.tr("Clear view")).Height(34).Clicked() {
				a.log.ClearView()
				a.logs = nil
			}
		})
		ui.Divider(c)
		entries := a.logRows()
		a.logList.Key = func(i int) any { return entries[i].Sequence }
		a.logList.KeepOffset = true
		services := c.Services()
		a.logList.CellMenu = func(m *ui.Menu, row, _ int) {
			a.logMenu(m, entries[row], services)
		}
		ui.Table(c, &a.logList, []ui.TableColumn{{Title: a.tr("Time"), Width: 150}, {Title: a.tr("Level"), Width: 70}, {Title: a.tr("Streamer"), Width: 140}, {Title: a.tr("Message"), MinWidth: 200}}, len(entries), func(row, col int) {
			e := entries[row]
			switch col {
			case 0:
				ui.Text(c, a.timestamp(e.Time)).FontSize(11).TextColor(t.TextMuted)
			case 1:
				color := t.Accent
				if e.Level == "WARN" {
					color = t.Warning
				}
				if e.Level == "ERROR" {
					color = t.Danger
				}
				ui.Text(c, e.Level).FontSize(11).TextColor(color)
			case 2:
				ui.Text(c, e.Streamer).FontSize(11).TextColor(t.TextMuted).SingleLine()
			case 3:
				ui.Text(c, e.Message).FontSize(12).MaxLines(4).Padding(12, 0).Selectable().Tooltip(e.Message).ContextMenu(func(m *ui.Menu) { a.logMenu(m, e, services) })
			}
		}).Grow(1).MinHeight(0).FillWidth()
		ui.Divider(c)
		ui.Text(c, a.tr("%d matching · %d retained · newest first · right-click for details · disk logs rotate at 15 MB total", len(entries), len(a.logs))).Padding(14, 18).FontSize(11).TextColor(t.TextMuted)
	})
}

func (a *application) section(c *ui.Context, title, subtitle string, body func()) ui.Element {
	t := c.Theme()
	return ui.Column(c).FillWidth().Padding(20).Gap(15).Background(t.Surface).Border(1, t.Border).Radius(8).Children(func() {
		ui.Text(c, title).FontSize(16).FontWeight(600)
		if subtitle != "" {
			ui.Text(c, subtitle).TextColor(t.TextMuted).FontSize(12).MaxLines(3)
		}
		body()
	})
}
func (a *application) toggle(c *ui.Context, label, detail string, value *bool) ui.Element {
	var control ui.Element
	ui.Row(c).FillWidth().Gap(20).AlignItems(ui.Center).Children(func() {
		ui.Column(c).Grow(1).Gap(4).Children(func() {
			ui.Text(c, label).FontWeight(500)
			if detail != "" {
				ui.Text(c, detail).TextColor(c.Theme().TextMuted).FontSize(11).MaxLines(3)
			}
		})
		control = ui.Switch(c, value).Label(label)
	})
	return control
}
func (a *application) number(c *ui.Context, label string, value *float64, lo, hi float64) {
	ui.Column(c).Grow(1).Gap(8).Children(func() {
		ui.Text(c, a.tr(label)).FontSize(11).TextColor(c.Theme().TextMuted)
		ui.NumberInput(c, value, lo, hi, 1).FillWidth().Height(34).Label(label)
	})
}

func (a *application) pollingQueue(c *ui.Context) {
	inactive := a.cfg.NativeListening && !a.cfg.PollingBackup
	ui.Column(c).FillWidth().Disabled(inactive).Children(func() {
		a.section(c, a.tr("Polling queue"), a.tr("Checks are serialized and spaced globally. Streamers being recorded are excluded from API checks."), func() {
			ui.Row(c).Gap(18).FillWidth().Children(func() {
				a.number(c, a.tr("Normal interval (seconds)"), &a.normalSeconds, 10, 1800)
				a.number(c, a.tr("Low-priority interval (seconds)"), &a.coldSeconds, 10, 7200)
				a.number(c, a.tr("Between requests (seconds)"), &a.delaySeconds, 1, 30)
			})
			eligible := a.snapshot.QueueTargets
			cfg := a.cfg
			cfg.PollSeconds = int(a.normalSeconds)
			cfg.ColdSeconds = int(a.coldSeconds)
			cfg.RequestDelaySeconds = int(a.delaySeconds)
			normal, cold := monitor.EffectiveIntervals(cfg, max(eligible, 0))
			ui.Text(c, a.tr("Queue calculator · %d eligible streamers\nEstimated cadence: normal %s  /  low priority %s\nQueue floor: %s. Network latency can increase these estimates.", eligible, a.duration(normal), a.duration(cold), a.duration(time.Duration(max(eligible, 0)*cfg.RequestDelaySeconds)*time.Second))).Padding(14).FillWidth().Radius(6).Background(c.Theme().Accent.Alpha(0.08)).FontSize(12)
			if inactive {
				ui.Text(c, a.tr("Native-only mode checks inactive accounts hourly while their live notifications are unconfirmed.")).FontSize(11).TextColor(c.Theme().TextMuted)
			}
			a.toggle(c, a.tr("Promote low-priority streamers when live"), a.tr("Move a low-priority account to the normal queue after recording starts."), &a.cfg.AutoPromote)
		})
	})
}

func (a *application) settings(c *ui.Context) {
	t := c.Theme()
	a.header(c, a.tr("Settings"), a.tr("One BIGO account, native notifications, and your recording workflow."), func() {
		if a.unsavedSettings() {
			ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(0).TextColor(t.Warning).Children(func() {
				ui.Icon(c, warningIcon).Size(16, 16).Label(a.tr("Unsaved settings warning"))
				ui.Text(c, a.tr("Unsaved settings")).FontSize(12).FontWeight(500)
			})
		}
		if ui.PrimaryButton(c, a.tr("Save settings")).Disabled(a.busy || a.preview || a.ffmpegInstalling).Height(36).Clicked() {
			cfg := a.settingsConfig()
			a.work(func() error { return a.saveSettings(cfg) })
		}
	})
	if a.accountSettingsRequested {
		// Reveal from below so the native scroller aligns the section's start,
		// rather than only bringing its bottom into view. Layout sets the offset.
		a.settingsScroll.Y = math.MaxInt32
	}
	ui.Scroll(c).Label(a.tr("Settings sections")).TrackScroll(&a.settingsScroll).Grow(1).MinHeight(0).FillWidth().Gap(18).DrawOver(func(p *ui.Painter, r ui.Rect) {
		// A click can rebuild the view more than once before layout. Keep the
		// reveal request until the requested frame has actually been drawn.
		a.accountSettingsRequested = false
		drawScrollFades(p, r, &a.settingsScroll, t.Background)
	}).Children(func() {
		a.section(c, a.tr("Monitoring"), a.tr("Native notifications are the default. Enable polling backup to check all monitored streamers periodically."), func() {
			a.toggle(c, a.tr("Native live notifications"), a.tr("One shared BIGO connection, authenticated with your web cookie. Automatically follows monitored accounts and enables their live notices."), &a.cfg.NativeListening)
			if a.cfg.NativeListening {
				a.toggle(c, a.tr("Enable polling backup"), a.tr("Also check the queue at the configured cadence. Disabling this prevents automatic polling if the listener disconnects."), &a.cfg.PollingBackup)
			}
			color := t.Warning
			if a.snapshot.Listener.Connected && a.snapshot.Listener.TotalTargets > 0 && a.snapshot.Listener.ReadyTargets == a.snapshot.Listener.TotalTargets {
				color = t.Success
			}
			message := a.snapshot.Listener.Message
			if message == "" {
				message = "Paste your BIGO uniqid cookie below to connect."
			}
			if !a.cfg.NativeListening {
				message = "Native listener disabled. Queued polling is selected."
				color = t.TextMuted
			}
			ui.Text(c, "●  "+a.listenerMessage(message)).Tooltip(a.snapshot.Listener.Message).FontSize(12).TextColor(color).MaxLines(4)
			ui.Text(c, a.tr("%d / %d native subscriptions ready", a.snapshot.Listener.ReadyTargets, a.snapshot.Listener.TotalTargets)).FontSize(11).TextColor(t.TextMuted)
		})
		accountSection := a.section(c, a.tr("BIGO account"), a.tr("One cookie for native notifications and recording. No Android session, emulator, or running browser is needed."), func() {
			ui.Row(c).Gap(10).FillWidth().Children(func() {
				if ui.TextInput(c, &a.cfg.Cookie).Password().Placeholder(a.tr("Paste the uniqid cookie value")).Label(a.tr("BIGO web cookie")).Grow(1).Height(34).Changed() {
					a.cookieChanged()
				}
				if ui.Button(c, a.tr("Paste cookie")).Clicked() {
					a.paste(&a.cfg.Cookie)
					a.cookieChanged()
				}
				if ui.Button(c, a.tr("Validate account")).Disabled(a.validating).Clicked() {
					a.validateCookie()
				}
			})
			if a.accountMessage != "" {
				color := t.Warning
				if a.account != nil {
					color = t.Success
				}
				ui.Text(c, a.accountStatusMessage()).TextColor(color).Selectable()
			}
			ui.Text(c, a.tr("1. Sign in at bigo.tv in Brave or Chrome.\n2. Open Developer Tools → Application → Cookies → https://www.bigo.tv.\n3. Copy the Value of uniqid and paste it above. Validate, then Save settings.")).FontSize(12).TextColor(t.TextMuted).Selectable()
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Start).TextColor(t.Danger).Children(func() {
				ui.Icon(c, warningIcon).Size(16, 16).Shrink(0).Label(a.tr("BIGO account warning"))
				ui.Text(c, a.tr("Use this account in only one native listener at a time. Another app or browser connected with this account can disconnect this app.\nMake sure live notifications are enabled in your BIGO account settings.")).Grow(1).MinWidth(0).FontSize(11)
			})
		})
		if a.accountSettingsRequested {
			accountSection.ScrollIntoView()
		}
		a.languageSettings(c)
		a.proxySettings(c)
		a.pollingQueue(c)
		a.section(c, a.trContext("settings", "Recording"), a.tr("The original audio and video are copied, not re-encoded. Short MKV clusters limit damage if the process crashes."), func() {
			ui.Row(c).FillWidth().Gap(10).Children(func() {
				ui.TextInput(c, &a.cfg.RecordingPath).Grow(1).Label(a.tr("Recording folder")).Height(34)
				if ui.Button(c, a.tr("Choose folder…")).Clicked() {
					a.choosePath(true, &a.cfg.RecordingPath)
				}
			})
			a.toggle(c, a.tr("Separate folder for each streamer"), a.tr("Folder names start with the BIGO ID, followed by the display name."), &a.cfg.FolderPerStreamer)
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, a.tr("Stream quality")).Grow(1)
				quality := "Origin (native)"
				if a.cfg.StreamQuality == "auto" {
					quality = "Web (automatic)"
				}
				if a.selectOption(c, &quality, []string{"Origin (native)", "Web (automatic)"}).Width(170).Label(a.tr("Stream quality")).Disabled(!a.cfg.NativeListening).Changed() {
					a.cfg.StreamQuality = "origin"
					if quality == "Web (automatic)" {
						a.cfg.StreamQuality = "auto"
					}
				}
			})
			ui.Text(c, a.tr("Origin uses native live notifications and falls back to the web stream if native media cannot start. With native notifications disabled, recordings use the web stream.")).FontSize(11).TextColor(t.TextMuted).MaxLines(3)
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, a.tr("Split recordings")).Grow(1)
				a.selectOption(c, &a.splitMode, []string{"Off", "By duration", "By file size"}).Width(170).Label(a.tr("Split recordings"))
			})
			if a.splitMode == "By duration" {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
					ui.Text(c, a.tr("Split interval")).Grow(1)
					a.selectOption(c, &a.splitChoice, []string{"30 minutes", "1 hour", "Custom"}).Width(170).Label(a.tr("Split recordings every"))
				})
				if a.splitChoice == "Custom" {
					a.number(c, a.tr("Split interval (minutes)"), &a.splitMinutes, 1, float64(state.MaxSplitMinutes))
				}
			}
			if a.splitMode == "By file size" {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
					ui.Text(c, a.tr("File size")).Grow(1)
					step := float64(state.BytesPerMB) / a.splitSizeScale()
					ui.NumberInput(c, &a.splitSize, float64(state.MinSplitBytes)/a.splitSizeScale(), float64(state.MaxSplitBytes)/a.splitSizeScale(), step).Width(160).Height(34).Label(a.tr("Split file size"))
					before := a.splitSizeScale()
					if a.selectOption(c, &a.splitSizeUnit, []string{"MB", "GB"}).Width(80).MinWidth(80).Label(a.tr("Split size unit")).Changed() {
						a.splitSize = math.Round(a.splitSize*before) / a.splitSizeScale()
					}
				})
				ui.Text(c, a.tr("Cuts at keyframes. Clips may slightly exceed the selected size. MB and GB use decimal units.")).FontSize(11).TextColor(t.TextMuted).MaxLines(3)
			}
			if a.splitMode != "Off" {
				a.toggle(c, a.tr("Group split clips in a separate folder"), a.tr("Create a folder for each broadcast. Turn off to save clips directly in the recording folder, or the streamer's folder when enabled."), &a.cfg.FolderPerSplitRecording).Label(a.tr("Split recording folder"))
			}
			ui.Text(c, a.tr("Applies to new recordings. Completed clips are available while the stream is live. Video splits at a keyframe.")).FontSize(11).TextColor(t.TextMuted).MaxLines(3)
			a.toggle(c, a.tr("Create a processed copy with FFmpeg"), a.tr("Runs after the recording ends. The original MKV is always kept, even if processing fails."), &a.cfg.PostProcess)
			ui.Column(c).FillWidth().Gap(10).Disabled(!a.cfg.PostProcess).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
					ui.Text(c, a.tr("Processed copy format")).Grow(1)
					a.selectOption(c, &a.cfg.OutputExtension, []string{"mkv", "mp4", "ts"}).Width(130).Label(a.tr("Processed copy format"))
				})
				ui.TextInput(c, &a.cfg.FFmpegArgs).FillWidth().Height(36).Label(a.tr("FFmpeg output options")).Placeholder("-map 0:v? -map 0:a? -c copy")
				ui.Text(c, a.tr("Output options only. The app supplies the input and output paths; no command name, -i, or placeholders. Example for MP4: -c copy -movflags +faststart")).FontSize(11).TextColor(t.TextMuted).MaxLines(3)
			})
			ui.Row(c).FillWidth().Gap(10).Children(func() {
				if ui.TextInput(c, &a.cfg.FFmpegPath).Placeholder(a.tr("ffmpeg (from PATH)")).Grow(1).Height(34).Label(a.tr("FFmpeg executable")).Disabled(a.ffmpegInstalling).Changed() {
					a.ffmpeg = false
				}
				if ui.Button(c, a.tr("Choose FFmpeg…")).Disabled(a.ffmpegInstalling || a.preview).Clicked() {
					a.choosePath(false, &a.cfg.FFmpegPath)
				}
			})
			ui.Text(c, a.tr("Leave blank to use FFmpeg from PATH or an automatically detected installation. Guided setup fills in its installed path.")).FontSize(11).TextColor(t.TextMuted).MaxLines(3)
			ui.Row(c).AlignItems(ui.Center).FillWidth().Gap(12).Children(func() {
				label := "FFmpeg is ready"
				color := t.Success
				if !a.ffmpeg {
					label = "FFmpeg is required to record"
					color = t.Warning
				}
				if a.ffmpegChecking {
					label = "Checking FFmpeg…"
				}
				ui.Text(c, a.tr(label)).FontSize(12).TextColor(color).Grow(1)
				if !a.ffmpeg && ui.Button(c, a.tr("Install FFmpeg…")).Disabled(a.ffmpegChecking || a.preview).Clicked() {
					a.ffmpegOpen = true
				}
				if ui.Button(c, a.tr("Check again")).Disabled(a.ffmpegChecking || a.ffmpegInstalling || a.preview).Clicked() {
					a.checkFFmpeg(false)
				}
			})
		})
		a.section(c, a.tr("Application"), a.tr("Appearance, desktop notifications, and local files."), func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, a.tr("Appearance")).Grow(1)
				a.selectOption(c, &a.cfg.Theme, []string{"system", "dark", "light"}).Width(150).Label(a.tr("Appearance"))
			})
			a.toggle(c, a.tr("Notify when recording starts"), "", &a.cfg.Notifications)
			ui.Text(c, a.tr("Config, data, and circular logs: %s", a.store.Directory())).FontSize(11).TextColor(t.TextMuted).Selectable()
			ui.Row(c).Gap(10).Children(func() {
				if ui.Button(c, a.tr("Open configuration folder")).Clicked() {
					a.openFolder(a.store.Directory())
				}
				if ui.Button(c, a.tr("Open recordings")).Clicked() {
					a.openFolder(a.cfg.RecordingPath)
				}
			})
		})
	})
}

func (a *application) dialogs(c *ui.Context) {
	a.ffmpegDialog(c)
	a.recordingHistoryDialog(c)
	ui.Modal(c, &a.addOpen, func() {
		ui.Text(c, a.tr("Add a streamer")).FontSize(22).FontWeight(600)
		ui.Text(c, a.tr("Paste a BIGO profile URL, or enter an ID or alias.")).TextColor(c.Theme().TextMuted)
		ui.TextInput(c, &a.addID).Placeholder(a.tr("BIGO ID or https://www.bigo.tv/…")).Label(a.tr("New streamer ID")).Width(400)
		ui.TextInput(c, &a.addName).Placeholder(a.tr("Custom name (optional)")).Label(a.tr("Custom name")).Width(400)
		ui.Row(c).Justify(ui.End).Gap(10).Children(func() {
			if ui.Button(c, a.tr("Cancel")).Clicked() {
				a.addOpen = false
			}
			if ui.PrimaryButton(c, a.tr("Add streamer")).Disabled(a.busy || a.preview).Clicked() {
				id, name := a.addID, a.addName
				a.work(func() error {
					err := a.engine.Add(id, name)
					if err == nil {
						a.update(func() { a.addOpen = false; a.addID = ""; a.addName = "" })
					}
					return err
				})
			}
		})
	})
	ui.Modal(c, &a.renameOpen, func() {
		ui.Text(c, a.tr("Rename streamer")).FontSize(22).FontWeight(600)
		ui.TextInput(c, &a.renameName).Placeholder(a.tr("Leave empty to use BIGO's name")).Label(a.tr("Streamer name")).Width(400)
		ui.Row(c).Justify(ui.End).Gap(10).Children(func() {
			if ui.Button(c, a.tr("Cancel")).Clicked() {
				a.renameOpen = false
			}
			if ui.PrimaryButton(c, a.tr("Rename")).Disabled(a.preview).Clicked() {
				id, name := a.renameID, strings.TrimSpace(a.renameName)
				a.work(func() error { return a.engine.Edit(id, func(s *state.Streamer) { s.CustomName = name }) })
				a.renameOpen = false
			}
		})
	})
	ui.Modal(c, &a.removeOpen, func() {
		ui.Text(c, a.tr("Remove this streamer?")).FontSize(22).FontWeight(600)
		ui.Text(c, a.tr("Monitoring stops and any active recording is finalized.\nExisting recording files are kept.")).Width(400)
		ui.Row(c).Justify(ui.End).Gap(10).Children(func() {
			if ui.Button(c, a.tr("Cancel")).Clicked() {
				a.removeOpen = false
			}
			if ui.PrimaryButton(c, a.tr("Remove streamer")).Clicked() {
				id := a.removeID
				a.work(func() error {
					if err := a.engine.Remove(id); err != nil {
						return err
					}
					a.update(func() { a.toasts = append(a.toasts, "Streamer removed") })
					return nil
				})
				a.removeOpen = false
			}
		})
	})
}
