// Package roomevents defines the JSON form of room-timeline events. The history
// endpoint and the WebSocket recent_events frame both use it, so a client parses
// one shape.
package roomevents

import (
	"fmt"

	commonpb "github.com/oklahomer/blabby/gen/common"
	"github.com/oklahomer/blabby/internal/id"
	"github.com/oklahomer/blabby/internal/persistence"
)

// Person is the user an event is about: the opaque public user code (U…) and the
// display name. No internal numeric id is exposed.
type Person struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Event is one timeline entry. Type discriminates the shape, mirroring the live
// WebSocket frames' vocabulary for people: a "message" carries sender and text,
// while "member_joined" and "member_left" carry user. Timestamp is in unix
// milliseconds.
type Event struct {
	ID        string  `json:"id"`
	Type      string  `json:"type"`
	Sender    *Person `json:"sender,omitempty"`
	User      *Person `json:"user,omitempty"`
	Text      string  `json:"text,omitempty"`
	Timestamp int64   `json:"timestamp"`
}

// Page is a newest-first run of a room's timeline. Next is the id of the last
// event, for use as the history endpoint's `before` value, or null when no older
// event exists. Events is never nil, so a page without events marshals as [].
type Page struct {
	Events []Event `json:"events"`
	Next   *string `json:"next"`
}

// NewPage renders timeline entries, newest first. hasMore reports whether an older
// event follows the last entry.
//
// An entry kind without a JSON form, that is, a kind added to the journal but not
// here, is an error, so the caller can fail closed rather than emit an untyped
// event. The compiler cannot flag the non-exhaustive switch when the enum grows.
func NewPage(entries []persistence.TimelineEntry, hasMore bool) (Page, error) {
	events := make([]Event, len(entries))
	for i, entry := range entries {
		person := &Person{ID: entry.User.Code.FormatUser(), Name: entry.User.Name}
		event := Event{
			ID:        entry.ID.String(),
			Timestamp: entry.OccurredAt.UnixMilli(),
		}
		switch entry.Kind {
		case persistence.EntryMessage:
			event.Type = "message"
			event.Sender = person
			event.Text = entry.Text
		case persistence.EntryMemberJoined:
			event.Type = "member_joined"
			event.User = person
		case persistence.EntryMemberLeft:
			event.Type = "member_left"
			event.User = person
		default:
			return Page{}, fmt.Errorf("roomevents: entry %s has no JSON form for kind %d", entry.ID, entry.Kind)
		}
		events[i] = event
	}
	page := Page{Events: events}
	if hasMore && len(events) > 0 {
		page.Next = &events[len(events)-1].ID
	}
	return page, nil
}

// FromProto renders the recent events that a Room grain supplied. It is the
// boundary where the wire strings are parsed; a malformed event is an error.
func FromProto(recent *commonpb.RecentRoomEvents) (Page, error) {
	entries := make([]persistence.TimelineEntry, len(recent.GetEvents()))
	for i, e := range recent.GetEvents() {
		entry, err := parseEvent(e)
		if err != nil {
			return Page{}, fmt.Errorf("roomevents: event %q: %w", e.GetEventId(), err)
		}
		entries[i] = entry
	}
	return NewPage(entries, recent.GetHasMore())
}

func parseEvent(e *commonpb.TimelineEvent) (persistence.TimelineEntry, error) {
	eventID, err := id.ParseEventID(e.GetEventId())
	if err != nil {
		return persistence.TimelineEntry{}, err
	}
	code, err := id.ParsePublicCode(e.GetPublicCode())
	if err != nil {
		return persistence.TimelineEntry{}, fmt.Errorf("public code: %w", err)
	}
	kind, err := parseKind(e.GetKind())
	if err != nil {
		return persistence.TimelineEntry{}, err
	}
	return persistence.TimelineEntry{
		ID:         eventID,
		Kind:       kind,
		User:       persistence.TimelineUser{Code: code, Name: e.GetDisplayName()},
		Text:       e.GetText(),
		OccurredAt: e.GetTimestamp().AsTime(),
	}, nil
}

func parseKind(kind commonpb.TimelineEvent_Kind) (persistence.TimelineEntryKind, error) {
	switch kind {
	case commonpb.TimelineEvent_KIND_MESSAGE:
		return persistence.EntryMessage, nil
	case commonpb.TimelineEvent_KIND_MEMBER_JOINED:
		return persistence.EntryMemberJoined, nil
	case commonpb.TimelineEvent_KIND_MEMBER_LEFT:
		return persistence.EntryMemberLeft, nil
	default:
		return 0, fmt.Errorf("unknown kind %s", kind)
	}
}
