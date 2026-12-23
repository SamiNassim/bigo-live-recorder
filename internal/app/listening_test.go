package app

import (
	"testing"
	"time"

	"bigo-live-recorder/internal/bigolistener"
	"bigo-live-recorder/internal/monitor"
	"bigo-live-recorder/internal/state"
	"github.com/egoist/mygo/ui"
)

func TestNativeNextCheckShowsListeningOnlyForActiveMonitoring(t *testing.T) {
	for _, test := range []struct {
		name, status                                          string
		native, connected, paused, recordingPaused, scheduled bool
		want                                                  string
	}{
		{name: "connected", native: true, connected: true, want: "Listening"},
		{name: "recording", status: "Recording", native: true, connected: true, want: "Listening"},
		{name: "recording paused", native: true, connected: true, recordingPaused: true, want: "Listening"},
		{name: "monitoring paused", native: true, connected: true, paused: true, want: "—"},
		{name: "disconnected", native: true, want: "—"},
		{name: "polling only", connected: true, want: "—"},
		{name: "scheduled check", native: true, connected: true, scheduled: true, want: "In "},
	} {
		t.Run(test.name, func(t *testing.T) {
			a := accountFixture(t)
			cfg := a.store.Config()
			cfg.NativeListening = test.native
			if err := a.store.SaveConfig(cfg); err != nil {
				t.Fatal(err)
			}
			if test.connected {
				a.snapshot.Listener = bigolistener.ConnectedStatus(map[uint32]bool{123: true}, 1)
			}
			row := monitor.Row{Streamer: state.Streamer{ID: "fixture", UID: 123, Paused: test.paused, RecordingPaused: test.recordingPaused}, Status: test.status}
			if test.scheduled {
				row.NextCheck = time.Now().Add(30 * time.Second)
			}
			a.snapshot.Rows = []monitor.Row{row}
			tt := ui.NewTester(a.view, 1050, 650)
			if !tt.HasText(test.want) || tt.HasText("Listening") != (test.want == "Listening") {
				t.Fatal("incorrect Next check state", tt.Texts())
			}
			// A settings draft must not change the status of the running listener.
			a.cfg.NativeListening = !test.native
			tt.Frame()
			if tt.HasText("Listening") != (test.want == "Listening") {
				t.Fatal("an unsaved preference changed the monitoring status")
			}
		})
	}
}

func TestListeningStateDoesNotScheduleClockRedraws(t *testing.T) {
	a := accountFixture(t)
	a.snapshot.Listener = bigolistener.ConnectedStatus(map[uint32]bool{123: true}, 1)
	a.snapshot.Rows = []monitor.Row{{Streamer: state.Streamer{ID: "fixture", UID: 123}, Status: "Offline"}}
	frames := 0
	tt := ui.NewTester(func(c *ui.Context) { frames++; a.view(c) }, 1050, 650)
	before := frames
	tt.Advance(5 * time.Second)
	if frames != before || !tt.HasText("Listening") {
		t.Fatal("Listening scheduled unnecessary redraws or disappeared")
	}
}

func TestInactiveAccountStatusAndFilter(t *testing.T) {
	for _, theme := range []string{"light", "dark"} {
		t.Run(theme, func(t *testing.T) {
			a := accountFixture(t)
			a.cfg.Theme = theme
			a.snapshot.Listener = bigolistener.ConnectedStatus(map[uint32]bool{456: true}, 2)
			a.snapshot.Rows = []monitor.Row{
				{Streamer: state.Streamer{ID: "hidden"}, Status: "Account inactive"},
				{Streamer: state.Streamer{ID: "offline", UID: 456}, Status: "Offline"},
				{Streamer: state.Streamer{ID: "failed"}, Status: "Needs attention"},
			}
			tt := ui.NewTester(a.view, 1050, 650)
			if !tt.HasText("⊘  Account inactive") || !tt.HasText("●  Offline") || !tt.HasText("●  Needs attention") {
				t.Fatal("account states are not distinguishable", tt.Texts())
			}
			if !tt.HasText("Listening") {
				t.Fatal("the confirmed streamer lost its indicator during partial setup")
			}
			if err := tt.Click("All statuses"); err != nil {
				t.Fatal(err)
			}
			if err := tt.Click("Account inactive"); err != nil {
				t.Fatal(err)
			}
			if a.status != "Account inactive" || len(a.streamerRows()) != 1 || !tt.HasText("hidden") || tt.HasText("Listening") {
				t.Fatal("inactive filter or unresolved subscription is incorrect", tt.Texts())
			}
			a.snapshot.Rows[0].Streamer.UID = 123
			tt.Frame()
			if tt.HasText("Listening") {
				t.Fatal("another streamer's confirmation enabled Listening")
			}
			a.snapshot.Rows[0].NextCheck = tt.Now().Add(time.Hour)
			tt.Frame()
			if !tt.HasText("In 1h 00m") || tt.HasText("Listening") {
				t.Fatal("inactive account did not show its hourly UID check", tt.Texts())
			}
			a.snapshot.Listener = bigolistener.ConnectedStatus(map[uint32]bool{123: true}, 2)
			a.snapshot.Rows[0].NextCheck = time.Time{}
			tt.Frame()
			if !tt.HasText("Listening") {
				t.Fatal("confirmed inactive account lost its listener")
			}
		})
	}
}
