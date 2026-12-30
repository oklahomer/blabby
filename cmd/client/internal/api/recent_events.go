package api

import (
	"encoding/json"
	"fmt"

	"github.com/oklahomer/blabby/cmd/client/internal/timeline"
)

// RecentEvents is a room's newest timeline events as the server supplied them,
// newest first. An empty value means that the room has no events.
type RecentEvents struct {
	Events []TimelineEvent
	// Next is the id of the oldest event the server sent, which is the `before`
	// cursor for older history. It is zero when no older event exists.
	Next timeline.EventID
}

// RecentEventsReceived is the decoded form of an inbound
// {"type":"recent_events"} frame.
type RecentEventsReceived struct {
	RoomID string
	Recent RecentEvents
}

// DecodeRecentEvents parses a raw inbound frame as a {"type":"recent_events"}
// frame. It returns ok=false for any other type or a malformed body. The room then
// counts as one whose recent events did not arrive.
func DecodeRecentEvents(raw []byte) (RecentEventsReceived, bool) {
	var f RecentEventsFrame
	if err := json.Unmarshal(raw, &f); err != nil || f.Type != "recent_events" {
		return RecentEventsReceived{}, false
	}
	recent, err := parseRecentEvents(f.RoomEventsResponse)
	if err != nil {
		return RecentEventsReceived{}, false
	}
	return RecentEventsReceived{RoomID: f.RoomID, Recent: recent}, true
}

func parseRecentEvents(page RoomEventsResponse) (RecentEvents, error) {
	if page.Events == nil {
		return RecentEvents{}, fmt.Errorf("recent events: missing events")
	}
	events, err := parseTimelineEvents(page.Events)
	if err != nil {
		return RecentEvents{}, err
	}
	recent := RecentEvents{Events: events}
	if page.Next != nil {
		recent.Next, err = timeline.ParseEventID(*page.Next)
		if err != nil {
			return RecentEvents{}, fmt.Errorf("next: %w", err)
		}
	}
	return recent, nil
}
