package app

import "github.com/egoist/mygo/ui"

func (a *application) proxySettings(c *ui.Context) {
	a.section(c, a.tr("Proxy"), a.tr("Optional connection routing for BIGO authentication, live notifications, and recordings. Leave disabled to keep the current connection behavior."), func() {
		before := a.cfg.Proxy
		ui.Row(c).FillWidth().Gap(20).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Grow(1).Gap(4).Children(func() {
				ui.Text(c, a.tr("Use a proxy")).FontWeight(500)
				ui.Text(c, a.tr("Changing the proxy reconnects the listener and restarts active recordings in new files.")).FontSize(11).TextColor(c.Theme().TextMuted)
			})
			ui.Switch(c, &a.cfg.Proxy.Enabled).Label(a.tr("Enable proxy connection"))
		})
		if a.cfg.Proxy.Enabled {
			ui.TextInput(c, &a.cfg.Proxy.URL).FillWidth().Height(34).Label(a.tr("Proxy URL")).Placeholder(a.tr("socks5://127.0.0.1:1080 or http://127.0.0.1:8080"))
			ui.Row(c).FillWidth().Gap(10).Children(func() {
				ui.TextInput(c, &a.cfg.Proxy.Username).Grow(1).Height(34).Label(a.tr("Proxy username")).Placeholder(a.tr("Username (optional)"))
				ui.TextInput(c, &a.cfg.Proxy.Password).Password().Grow(1).Height(34).Label(a.tr("Proxy password")).Placeholder(a.tr("Password (optional)"))
			})
			ui.Text(c, a.tr("Supports HTTP CONNECT, HTTPS, and SOCKS5. Choose a fixed proxy exit; rotating exits can cause BIGO to reject the login. Failed proxy connections are retried through the proxy.")).FontSize(11).TextColor(c.Theme().TextMuted)
			ui.Text(c, a.tr("Multi-guest audio requires SOCKS5 with UDP forwarding, or TUN mode. Proxy credentials are saved locally with your settings.")).FontSize(11).TextColor(c.Theme().TextMuted)
			if err := a.cfg.Proxy.Validate(); err != nil {
				ui.Text(c, a.tr(err.Error())).FontSize(11).TextColor(c.Theme().Warning)
			}
		}
		if before != a.cfg.Proxy {
			a.cookieChanged()
		}
	})
}
