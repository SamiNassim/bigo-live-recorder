package monitor

import (
	"context"
	"time"

	"bigo-live-recorder/internal/bigo"
	"bigo-live-recorder/internal/bigolistener"
	"bigo-live-recorder/internal/state"
)

type nativeRoomClient interface {
	RoomKind(context.Context, bigo.Stream, *bigolistener.Hub) (bigo.RoomKind, error)
}

func (e *Engine) inspectRoom(ctx context.Context, id string, source bigo.Stream, cfg state.Config) bigo.Stream {
	client, ok := e.client.(nativeRoomClient)
	// Web status 4 identifies an app-only room, not its subtype. Only explicit
	// native flags can establish that it is an audio-only multi-guest room.
	if !ok || !cfg.NativeListening || source.Alive != 1 || source.UID == 0 {
		return source
	}
	e.mu.Lock()
	it := e.items[id]
	if it == nil || it.row.Streamer.Paused {
		e.mu.Unlock()
		return source
	}
	// Origin playback resolves the flags itself. For web quality, check
	// the flags here when the streamer excludes multi-guest rooms.
	if source.RoomStatus != 4 && (!it.row.Streamer.SkipMultiGuest || e.wantsNative(it.row.Streamer, cfg) || it.row.Streamer.RecordingPaused) {
		e.mu.Unlock()
		return source
	}
	it.row.Streamer.UID = source.UID
	e.subscribeLocked(it)
	e.mu.Unlock()
	if kind, err := client.RoomKind(ctx, source, e.hub); err == nil {
		source.RoomKind = kind
	}
	// An unavailable subtype leaves recording on its existing path; it must
	// never be mistaken for positive evidence of an audio-only room.
	return source
}

// Native playback can identify a multi-guest room after the web check.
type excludedRoom bigo.RoomKind

func (excludedRoom) Error() string { return "multi-guest recording disabled" }

func recordingPaused(s state.Streamer, kind bigo.RoomKind) bool {
	return s.RecordingPaused || (s.SkipMultiGuest && kind.MultiGuest())
}

func (e *Engine) pausedRoomLocked(it *item, room string) {
	it.row.Status = "Live"
	it.row.Error = ""
	it.row.Live = true
	it.pending = false
	it.retryUntil = time.Time{}
	if it.pausedRoom != room || it.pausedRoom == "" {
		e.log.Write("INFO", it.row.Streamer.ID, "Live in a multi-guest room. Recording is paused. Monitoring remains enabled.")
		it.pausedRoom = room
	}
}
