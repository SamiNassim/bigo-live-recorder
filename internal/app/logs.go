package app

import (
	"bigo-live-recorder/internal/logging"
	"github.com/egoist/mygo/ui"
)

func (a *application) logMenu(m *ui.Menu, entry logging.Entry, services ui.Services) {
	if m.Item(a.tr("Copy message")).Chosen() {
		services.WriteClipboard(entry.Message)
	}
	if m.Item(a.tr("Copy diagnostic details")).Disabled(entry.Details == "").Chosen() {
		services.WriteClipboard(entry.Message + "\n\n" + entry.Details)
	}
}
