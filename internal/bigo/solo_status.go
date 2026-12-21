package bigo

import (
	"context"
	"encoding/json"
	"time"
)

// SoloStatus controls recovery only. No status closes a working media socket.
type SoloStatus uint8

// SoloSubscription.Wait blocks only after media has stopped. Status never
// blocks on a network event and can be checked while receiving media.
type SoloSubscription struct {
	Status     func() SoloStatus
	Wait       func(context.Context) SoloStatus
	ReturnedAt func() time.Time
}

const (
	SoloLive SoloStatus = iota
	SoloAway
	SoloEnded
)

func (s SoloSubscription) returnDelay() string {
	if s.ReturnedAt != nil {
		if at := s.ReturnedAt(); !at.IsZero() {
			return "Time since host return: " + time.Since(at).Round(time.Millisecond).String()
		}
	}
	return "No host return timestamp available."
}

// WatchSoloRoom delivers host notices on the same visitor connection as room
// status. A gap can lose the return notice, so invalidate any outstanding away
// state and let normal bounded media recovery take over.
func (c *Client) WatchSoloRoom(ctx context.Context, source Stream, notify func(SoloStatus), report func(error)) error {
	return c.watchRoom(ctx, source, notify, report)
}

func matchesRoom(body map[string]json.RawMessage, room string) bool {
	for _, key := range []string{"roomId", "room_id", "gid"} {
		if raw, ok := body[key]; ok && roomStatusText(raw) != room {
			return false
		}
	}
	return true
}

// Read only structured host notices. Chat text is never interpreted or logged.
func hostNotice(body map[string]json.RawMessage, room string) (SoloStatus, bool) {
	if roomStatusText(body["oriUri"]) != "2060425" || !matchesRoom(body, room) {
		return 0, false
	}
	raw := body["payload"]
	if len(raw) > 0 && raw[0] == '"' {
		raw = []byte(roomStatusText(raw))
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(raw, &payload) != nil || !matchesRoom(payload, room) || roomStatusText(payload["tag"]) != "112" {
		return 0, false
	}
	if flag, ok := payload["flag"]; ok && roomStatusText(flag) != "112" {
		return 0, false
	}
	var fields []struct {
		Key   string
		Value json.RawMessage
	}
	if json.Unmarshal(payload["others"], &fields) != nil {
		return 0, false
	}
	var ban, op string
	for _, f := range fields {
		switch f.Key {
		case "ban_type":
			if ban != "" || roomStatusText(f.Value) != "0" {
				return 0, false
			}
			ban = "0"
		case "op_type":
			if op != "" {
				return 0, false
			}
			op = roomStatusText(f.Value)
			if op != "0" && op != "1" {
				return 0, false
			}
		}
	}
	if ban == "" || op == "" {
		return 0, false
	}
	if op == "1" {
		return SoloAway, true
	}
	return SoloLive, true
}
