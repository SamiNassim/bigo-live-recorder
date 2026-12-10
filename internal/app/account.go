package app

import (
	"errors"
	"strings"
	"unicode/utf8"

	"bigo-live-recorder/internal/bigo"
	"github.com/egoist/mygo/ui"
)

type sessionBadge struct {
	name, detail, tooltip string
	avatar                string
	attention, invalid    bool
}

// The footer describes the saved session, never an unsaved replacement or an
// identity returned for another cookie. Account credentials are not rendered.
func (a *application) sessionBadge() sessionBadge {
	saved, savedErr := bigo.ParseCookie(a.store.Config().Cookie)
	cookie, err := bigo.ParseCookie(a.cfg.Cookie)
	if err != nil || savedErr != nil {
		return sessionBadge{name: a.tr("Session invalid"), detail: a.tr("Check in Settings"), tooltip: a.tr("The session cookie format is invalid. Update it in Settings."), invalid: true}
	}
	if cookie != saved {
		return sessionBadge{name: a.tr("Session changes unsaved"), detail: a.tr("Save in Settings"), tooltip: a.tr("Save your session changes in Settings before this account is used."), attention: true}
	}
	if strings.TrimSpace(saved) == "" {
		return sessionBadge{name: a.tr("Session missing"), detail: a.tr("Set up in Settings"), tooltip: a.tr("Set up your BIGO session in Settings, then add a streamer."), attention: true}
	}
	if a.account != nil && a.accountCookie == saved && a.account.ID != "" {
		name := strings.TrimSpace(a.account.Name)
		if name == "" {
			name = a.tr("BIGO account")
		}
		return sessionBadge{name: name, detail: "BIGO ID " + a.account.ID, avatar: a.account.Avatar, tooltip: name + "\nBIGO ID " + a.account.ID + "\n" + a.tr("Last verified account for the saved session. Open Settings to validate again.")}
	}
	if a.validating || a.cookieLastChecked != a.cfg.Cookie {
		return sessionBadge{name: a.tr("Checking session…"), detail: a.tr("Verifying BIGO account"), tooltip: a.tr("Checking the account associated with your saved session."), attention: true}
	}
	if errors.Is(a.accountError, bigo.ErrLoginRequired) {
		return sessionBadge{name: a.tr("Session expired"), detail: a.tr("Update in Settings"), tooltip: a.tr("BIGO rejected the saved session. Sign in again and update the cookie in Settings."), invalid: true}
	}
	return sessionBadge{name: a.tr("Session unverified"), detail: a.tr("Check in Settings"), tooltip: a.tr("The saved session could not be verified. Check your connection or validate the account again in Settings."), attention: true}
}

func (a *application) sessionIndicator(c *ui.Context) {
	badge := a.sessionBadge()
	color := c.Theme().Text
	if badge.attention {
		color = c.Theme().Warning
	}
	if badge.invalid {
		color = c.Theme().Danger
	}
	if ui.ButtonBase(c).Label(a.tr("BIGO session")).FillWidth().MinWidth(0).Padding(0).Tooltip(badge.tooltip).Children(func() {
		ui.Row(c).FillWidth().MinWidth(0).Gap(10).AlignItems(ui.Center).Children(func() {
			if badge.avatar != "" {
				if avatar := a.avatar(c, badge.avatar); avatar != nil {
					ui.Image(c, avatar).Label(a.tr("BIGO account avatar")).Size(32, 32).Shrink(0).Radius(16)
				} else {
					initial, _ := utf8.DecodeRuneInString(badge.name)
					ui.Box(c).Label(a.tr("BIGO account avatar placeholder")).Size(32, 32).Shrink(0).Radius(16).Background(c.Theme().Accent.Alpha(0.15)).Center().Children(func() {
						ui.Text(c, strings.ToUpper(string(initial))).FontWeight(600).TextColor(c.Theme().Accent)
					})
				}
			}
			ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
				ui.Text(c, badge.name).FontSize(12).FontWeight(600).TextColor(color).FillWidth().MinWidth(0).SingleLine().Tooltip(badge.tooltip)
				ui.Text(c, badge.detail).FontSize(10).TextColor(c.Theme().TextMuted).FillWidth().MinWidth(0).SingleLine().Tooltip(badge.tooltip)
			})
		})
	}).Clicked() {
		a.page = "settings"
		a.accountSettingsRequested = true
	}
}
