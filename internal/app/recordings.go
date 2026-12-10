package app

import (
	"bigo-live-recorder/internal/state"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

func (a *application) recordingMenu(m *ui.Menu, r state.Recording, services ui.Services) {
	if m.Item(a.tr("Open recording")).Disabled(a.busy || r.Path == "" || r.EndedAt.IsZero()).Chosen() {
		a.work(func() error { return mygo.Shell.OpenPath(r.Path) })
	}
	if m.Item(a.tr("Show in folder")).Disabled(r.Path == "").Chosen() {
		a.reveal(r.Path)
	}
	if m.Item(a.tr("Copy file path")).Disabled(r.Path == "").Chosen() {
		services.WriteClipboard(r.Path)
	}
	if r.ProcessedPath != "" {
		m.Separator()
		if m.Item(a.tr("Open processed copy")).Disabled(a.busy).Chosen() {
			a.work(func() error { return mygo.Shell.OpenPath(r.ProcessedPath) })
		}
		if m.Item(a.tr("Show processed copy in folder")).Chosen() {
			a.reveal(r.ProcessedPath)
		}
		if m.Item(a.tr("Copy processed file path")).Chosen() {
			services.WriteClipboard(r.ProcessedPath)
		}
	}
	if r.BroadcastID != "" {
		data := a.store.Data()
		for _, broadcast := range data.Broadcasts {
			if broadcast.ID == r.BroadcastID && !broadcast.Segmented {
				m.Separator()
				a.roomReplayMenu(m, broadcast, r.Path, data.Recordings)
				break
			}
		}
	}
	m.Separator()
	if m.Item(a.tr("Remove from history")).Disabled(a.busy || a.preview || r.EndedAt.IsZero()).Chosen() {
		a.work(func() error {
			if err := a.store.RemoveRecording(r.ID); err != nil {
				return err
			}
			a.update(func() { a.toasts = append(a.toasts, "Recording removed from history. File kept.") })
			return nil
		})
	}
}

func (a *application) recordingHistoryDialog(c *ui.Context) {
	ui.Modal(c, &a.clearHistoryOpen, func() {
		ui.Text(c, a.tr("Clear recording history?")).FontSize(22).FontWeight(600)
		ui.Text(c, a.tr("Remove all completed recordings from this list?\nFiles stay on disk. Active recordings stay in the list.")).Width(400)
		ui.Row(c).Justify(ui.End).Gap(10).Children(func() {
			if ui.Button(c, a.tr("Cancel")).Clicked() {
				a.clearHistoryOpen = false
			}
			if ui.PrimaryButton(c, a.tr("Clear history")).Disabled(a.busy || a.preview).Clicked() {
				a.work(func() error {
					n, err := a.store.ClearRecordingHistory()
					if err != nil {
						return err
					}

					a.update(func() {
						message := a.tr("%d recordings removed from history. Files kept.", n)
						if n == 1 {
							message = a.tr("1 recording removed from history. File kept.")
						}
						a.toasts = append(a.toasts, message)
					})
					return nil
				})
				a.clearHistoryOpen = false
			}
		})
	})
}

func (a *application) roomReplayMenu(m *ui.Menu, broadcast state.Broadcast, currentPath string, recordings []state.Recording) {
	if broadcast.ReplayPath != "" && broadcast.ReplayPath != currentPath {
		if m.Item(a.tr("Open room replay")).Disabled(a.busy).Chosen() {
			a.work(func() error { return mygo.Shell.OpenPath(broadcast.ReplayPath) })
		}
	}
	label := "Assemble room replay"
	if broadcast.ReplayPending {
		label = "Room replay is processing…"
	} else if broadcast.ReplayPath != "" {
		label = "Rebuild room replay"
	} else if broadcast.ReplayError != "" {
		label = "Retry room replay"
	}
	active := false
	for _, raw := range recordings {
		active = active || raw.BroadcastID == broadcast.ID && raw.EndedAt.IsZero()
	}
	if m.Item(a.tr(label)).Disabled(a.busy || a.preview || a.engine == nil || broadcast.ReplayPending || active).Chosen() {
		a.work(func() error { return a.engine.QueueReplay(broadcast.ID) })
	}
}

func (a *application) recordingGroupMenu(m *ui.Menu, key recordingKey, group recordingGroup, services ui.Services) {
	label := "Expand recordings"
	if a.recordList.Open.Has(key) {
		label = "Collapse recordings"
	}
	if m.Item(a.tr(label)).Chosen() {
		a.toggleRecordingGroup(key)
	}
	m.Separator()
	if m.Item(a.tr("Open broadcast folder")).Disabled(group.broadcast.Directory == "").Chosen() {
		a.openFolder(group.broadcast.Directory)
	}
	if m.Item(a.tr("Copy folder path")).Disabled(group.broadcast.Directory == "").Chosen() {
		services.WriteClipboard(group.broadcast.Directory)
	}
	if !group.broadcast.Segmented {
		m.Separator()
		a.roomReplayMenu(m, group.broadcast, "", a.data.Recordings)
	}
}
