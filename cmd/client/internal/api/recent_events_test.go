package api

import "testing"

const recentPageJSON = `"events":[{"id":"12","type":"member_joined","user":{"id":"UA","name":"alice"},"timestamp":5},` +
	`{"id":"11","type":"message","sender":{"id":"UB","name":"bob"},"text":"hi","timestamp":4}],"next":"11"`

func assertRecent(t *testing.T, got RecentEvents) {
	t.Helper()
	if len(got.Events) != 2 || got.Next != 11 {
		t.Fatalf("recent = %+v, want 2 events and next 11", got)
	}
	if e := got.Events[0]; e.EventID != 12 || e.Kind != TimelineJoined || e.Person.Name != "alice" {
		t.Errorf("events[0] = %+v", e)
	}
	if e := got.Events[1]; e.EventID != 11 || e.Kind != TimelineMessage || e.Text != "hi" {
		t.Errorf("events[1] = %+v", e)
	}
}

func TestDecodeRecentEvents(t *testing.T) {
	got, ok := DecodeRecentEvents([]byte(`{"type":"recent_events","room_id":"RG",` + recentPageJSON + `}`))
	if !ok || got.RoomID != "RG" {
		t.Fatalf("DecodeRecentEvents = %+v, %v", got, ok)
	}
	assertRecent(t, got.Recent)

	empty, ok := DecodeRecentEvents([]byte(`{"type":"recent_events","room_id":"RG","events":[],"next":null}`))
	if !ok || len(empty.Recent.Events) != 0 || empty.Recent.Next != 0 {
		t.Errorf("empty room = %+v, %v, want no events and no cursor", empty, ok)
	}
}

func TestDecodeRecentEvents_RejectsMalformedFrame(t *testing.T) {
	for name, raw := range map[string]string{
		"other type":     `{"type":"message","room_id":"RG","events":[],"next":null}`,
		"not json":       `{`,
		"missing events": `{"type":"recent_events","room_id":"RG","next":null}`,
		"bad event id":   `{"type":"recent_events","room_id":"RG","events":[{"id":"x","type":"message","sender":{"id":"UB"}}],"next":null}`,
		"bad cursor":     `{"type":"recent_events","room_id":"RG","events":[],"next":"x"}`,
	} {
		if got, ok := DecodeRecentEvents([]byte(raw)); ok {
			t.Errorf("%s: accepted as %+v", name, got)
		}
	}
}
