package app

import (
	"slices"
	"testing"

	"bigo-live-recorder/internal/bigo"
	"bigo-live-recorder/internal/bigolistener"
	"bigo-live-recorder/internal/monitor"
	"bigo-live-recorder/internal/state"
	"github.com/egoist/mygo/ui"
)

func TestAudioMultiGuestRoomIsVisibleAsLive(t *testing.T) {
	a := accountFixture(t)
	a.snapshot.Listener = bigolistener.ConnectedStatus(map[uint32]bool{123: true}, 1)
	a.snapshot.Rows = []monitor.Row{{Streamer: state.Streamer{ID: "demo-room", UID: 123}, Status: "Live", Live: true, RoomKind: bigo.RoomAudioMultiGuest}}
	tt := ui.NewTester(a.view, 1050, 650)
	for _, text := range []string{"Multi-guest room", "●  Live", "Listening"} {
		if !tt.HasText(text) {
			t.Fatal("room type or monitoring status missing", text, tt.Texts())
		}
	}
	a.status = "Live"
	tt.Frame()
	if !tt.HasText("demo-room") {
		t.Fatal("audio-only room was excluded from live streamers")
	}
	a.snapshot.Rows[0].Streamer.RecordingPaused = true
	tt.Frame()
	if !tt.HasText("Recording paused") || !tt.HasText("Multi-guest room") {
		t.Fatal("room type hid the independent recording preference")
	}
	a.snapshot.Rows[0].RoomKind = bigo.RoomUnknown
	a.snapshot.Rows[0].Streamer.RecordingPaused = false
	a.snapshot.Rows[0].Status = "Recording"
	tt.Frame()
	if tt.HasText("Multi-guest room") || !tt.HasText("Normal room") || !tt.HasText("●  Recording") {
		t.Fatal("room type was not cleared for video recording")
	}
}

func TestMultiGuestRecordingMenu(t *testing.T) {
	a := accountFixture(t)
	a.snapshot.Rows = []monitor.Row{{Streamer: state.Streamer{ID: "demo-room"}, Status: "Live", Live: true, RoomKind: bigo.RoomHybridMultiGuest}}
	tt := ui.NewTester(a.view, 1050, 650)
	for _, skip := range []bool{false, true} {
		a.snapshot.Rows[0].Streamer.SkipMultiGuest = skip
		tt.Frame()
		if tt.HasText("Multi-guest disabled") != skip {
			t.Fatal(tt.Texts())
		}
		if err := tt.Click("Actions for demo-room"); err != nil {
			t.Fatal(err)
		}
		action := "Disable multi-guest recording"
		if skip {
			action = "Enable multi-guest recording"
		}
		if !slices.Contains(tt.Menu(), action) || !slices.Contains(tt.Menu(), "Pause recording") {
			t.Fatal(tt.Menu())
		}
		tt.CloseMenu()
	}
}
