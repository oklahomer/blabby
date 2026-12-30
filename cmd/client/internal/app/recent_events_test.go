package app

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/oklahomer/blabby/cmd/client/internal/api"
	"github.com/oklahomer/blabby/cmd/client/internal/panes/mainview"
	"github.com/oklahomer/blabby/cmd/client/internal/timeline"
)

// recentFrame builds a recent_events frame for the room "general" holding one
// message per id, newest first.
func recentFrame(t *testing.T, next string, ids ...int64) api.WSFrameReceived {
	t.Helper()
	page := api.RoomEventsResponse{Events: []api.RoomEvent{}}
	for _, id := range ids {
		page.Events = append(page.Events, api.RoomEvent{
			ID: fmt.Sprint(id), Type: "message", Sender: &api.UserRef{ID: "u-x", Name: "X"}, Text: "recent",
		})
	}
	if next != "" {
		page.Next = &next
	}
	raw, err := json.Marshal(struct {
		Type   string `json:"type"`
		RoomID string `json:"room_id"`
		api.RoomEventsResponse
	}{"recent_events", "general", page})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return api.WSFrameReceived{Type: "recent_events", Raw: raw, Generation: 1}
}

func withBucket(m Model, h roomHistory, ids ...int64) Model {
	m.histories = map[string]roomHistory{"general": h}
	m.roomsState.JoinedIDs = []string{"general"}
	for _, id := range ids {
		m.messages["general"] = append(m.messages["general"], mainview.Message{ID: timeline.EventID(id), Kind: mainview.KindChat})
	}
	return m
}

func assertBucket(t *testing.T, m Model, want ...int64) {
	t.Helper()
	var got []int64
	for _, msg := range m.messages["general"] {
		got = append(got, msg.ID.Int64())
	}
	if !slices.Equal(got, want) {
		t.Errorf("bucket ids = %v, want %v", got, want)
	}
}

func TestRecentEventsFrame(t *testing.T) {
	tests := []struct {
		name        string
		history     roomHistory
		local       []int64
		next        string
		recent      []int64
		wantIDs     []int64
		wantHistory roomHistory
	}{
		{
			name: "first delivery seeds the cursor", next: "11", recent: []int64{12, 11},
			wantIDs: []int64{11, 12}, wantHistory: roomHistory{fetched: true, next: "11"},
		},
		{
			name:        "room without events has nothing to fetch",
			wantHistory: roomHistory{fetched: true, exhausted: true},
		},
		{
			name: "live frame that arrived first is kept", local: []int64{12, 13}, next: "11", recent: []int64{12, 11},
			wantIDs: []int64{11, 12, 13}, wantHistory: roomHistory{fetched: true, next: "11"},
		},
		{
			name:    "resend that meets local history keeps the deeper cursor",
			history: roomHistory{fetched: true, next: "5"}, local: []int64{5, 10, 11}, next: "11", recent: []int64{12, 11},
			wantIDs: []int64{5, 10, 11, 12}, wantHistory: roomHistory{fetched: true, next: "5"},
		},
		{
			name:    "resend after a gap drops the older local events",
			history: roomHistory{fetched: true, exhausted: true}, local: []int64{5, 10, 22}, next: "20", recent: []int64{21, 20},
			wantIDs: []int64{20, 21, 22}, wantHistory: roomHistory{fetched: true, next: "20"},
		},
		{
			name:    "resend of a whole timeline fills the gap",
			history: roomHistory{fetched: true, exhausted: true}, local: []int64{5}, recent: []int64{7, 6, 5},
			wantIDs: []int64{5, 6, 7}, wantHistory: roomHistory{fetched: true, exhausted: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := withBucket(chatReadyModel(t), tt.history, tt.local...)
			next, cmd := m.Update(recentFrame(t, tt.next, tt.recent...))
			got := next.(Model)
			if cmd != nil {
				t.Error("recent events must not dispatch a request")
			}
			assertBucket(t, got, tt.wantIDs...)
			if h := got.histories["general"]; h != tt.wantHistory {
				t.Errorf("history = %+v, want %+v", h, tt.wantHistory)
			}
		})
	}
}

func TestOpeningRoomFetchesOnlyWithoutRecentEvents(t *testing.T) {
	open := func(m Model) tea.Cmd {
		m.focus = focusRooms
		m.roomsState.JoinedIDs = []string{"general"}
		_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
		return cmd
	}
	m := chatReadyModel(t)
	if open(m) == nil {
		t.Error("a room without recent events must be fetched")
	}
	next, _ := m.Update(recentFrame(t, ""))
	if open(next.(Model)) != nil {
		t.Error("a room whose recent events arrived must not be fetched, even when it is empty")
	}
}

// TestOlderPageRequestedBeforeGapIsDiscarded covers an older page in flight while
// a resend moves the cursor. Applying it would hide the gap above it.
func TestOlderPageRequestedBeforeGapIsDiscarded(t *testing.T) {
	m := withBucket(chatReadyModel(t), roomHistory{fetched: true, next: "5", loading: true}, 5, 10)
	next, _ := m.Update(recentFrame(t, "20", 21, 20))
	next, _ = next.(Model).Update(api.RoomEventsLoaded{
		RoomID: "general", Events: []api.TimelineEvent{chatMsg(4, "old")}, Next: "4", Before: "5", Generation: 1,
	})
	got := next.(Model)
	assertBucket(t, got, 20, 21)
	if h := got.histories["general"]; h != (roomHistory{fetched: true, next: "20"}) {
		t.Errorf("history = %+v, want the cursor at 20 and no fetch in flight", h)
	}
}

// TestJoinResponseAndFramesInAnyOrder covers a join whose HTTP response, frames, and
// newest page, if one is requested, arrive in different orders. Each order shows the
// same events and requests the history at most once.
func TestJoinResponseAndFramesInAnyOrder(t *testing.T) {
	response := api.RoomJoined{RoomID: "general", RoomName: "General", Generation: 1}
	joined := ownFrame("joined", "general", 12)
	recent := recentFrame(t, "11", 12, 11)
	page := api.RoomEventsLoaded{
		RoomID: "general", Events: []api.TimelineEvent{chatMsg(12, "recent"), chatMsg(11, "recent")}, Next: "11", Generation: 1,
	}
	tests := []struct {
		name         string
		msgs         []tea.Msg
		wantRequests int32
	}{
		{name: "joined, recent, response", msgs: []tea.Msg{joined, recent, response}},
		{name: "joined, response, recent, page", msgs: []tea.Msg{joined, response, recent, page}, wantRequests: 1},
		{name: "response, joined, recent, page", msgs: []tea.Msg{response, joined, recent, page}, wantRequests: 1},
		{name: "response, joined, page, recent", msgs: []tea.Msg{response, joined, page, recent}, wantRequests: 1},
		{name: "response, page, joined, recent", msgs: []tea.Msg{response, page, joined, recent}, wantRequests: 1},
		{name: "recent, joined, response", msgs: []tea.Msg{recent, joined, response}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newRoomListHarness(t)
			for _, msg := range tt.msgs {
				h.send(msg)
			}
			if got := h.historyRequests.Load(); got != tt.wantRequests {
				t.Errorf("history requests = %d, want %d", got, tt.wantRequests)
			}
			assertBucket(t, h.m, 11, 12)
			if got := h.m.histories["general"]; got != (roomHistory{fetched: true, next: "11"}) {
				t.Errorf("history = %+v, want fetched with the cursor at 11 and no fetch in flight", got)
			}
			if h.m.activeRoomID != "general" {
				t.Errorf("active room = %q, want the joined room", h.m.activeRoomID)
			}
		})
	}
}

func TestRoomJoinedWithoutRecentEventsFetches(t *testing.T) {
	next, _ := chatReadyModel(t).Update(api.RoomJoined{RoomID: "general", RoomName: "General", Generation: 1})
	if h := next.(Model).histories["general"]; !h.loading {
		t.Errorf("history = %+v, want a fetch in flight", h)
	}
}

// TestOwnJoinedFrameForgetsEarlierHistory covers a rejoin: events posted while the
// user was away never reached this connection.
func TestOwnJoinedFrameForgetsEarlierHistory(t *testing.T) {
	joined := func(m Model, id int64) Model {
		next, _ := m.Update(api.WSFrameReceived{
			Type: "joined", Raw: memberFrameJSON("joined", "general", m.userID, "me", id, 1), Generation: 1,
		})
		return next.(Model)
	}
	t.Run("a new join drops the old events and fetches the open room", func(t *testing.T) {
		m := joined(withBucket(chatReadyModel(t), roomHistory{fetched: true, next: "5"}, 5, 10), 20)
		assertBucket(t, m, 20)
		if h := m.histories["general"]; h != (roomHistory{loading: true}) {
			t.Errorf("history = %+v, want a newest-page fetch in flight", h)
		}
	})
	t.Run("a join already covered by recent events changes nothing", func(t *testing.T) {
		h := roomHistory{fetched: true, next: "5"}
		m := joined(withBucket(chatReadyModel(t), h, 5, 20), 20)
		assertBucket(t, m, 5, 20)
		if m.histories["general"] != h {
			t.Errorf("history = %+v, want %+v", m.histories["general"], h)
		}
	})
}

// TestRejoinWithoutFramesFetchesHistory covers a rejoin whose joined and recent_events
// frames are lost. The events posted while the user was away must not stay hidden.
func TestRejoinWithoutFramesFetchesHistory(t *testing.T) {
	page := func(next string, ids ...int64) api.RoomEventsLoaded {
		p := api.RoomEventsLoaded{RoomID: "general", Next: next, Generation: 1}
		for _, id := range ids {
			p.Events = append(p.Events, chatMsg(id, "m"))
		}
		return p
	}
	response := api.RoomJoined{RoomID: "general", RoomName: "General", Generation: 1}
	t.Run("the history is requested again", func(t *testing.T) {
		h := newRoomListHarness(t)
		h.m = withBucket(h.m, roomHistory{fetched: true, next: "5"}, 5, 10)
		h.send(ownFrame("left", "general", 11))
		h.send(api.RoomLeft{RoomID: "general", Generation: 1})
		h.send(response)
		if got := h.historyRequests.Load(); got != 1 {
			t.Errorf("history requests = %d, want 1", got)
		}
		h.send(page("20", 30, 20))
		assertBucket(t, h.m, 20, 30)
	})
	t.Run("a page requested before the leave is discarded", func(t *testing.T) {
		h := newRoomListHarness(t)
		h.m = withBucket(h.m, roomHistory{loading: true}, 10)
		h.send(ownFrame("left", "general", 11))
		h.send(response)
		h.send(page("10", 10))
		assertBucket(t, h.m)
		if got := h.historyRequests.Load(); got != 1 {
			t.Errorf("history requests = %d, want 1", got)
		}
	})
}

// TestNewestPageRequestedBeforeRejoinIsDiscarded covers a newest page in flight while
// the user leaves and rejoins from another connection. Applying it would hide the
// events posted in between.
func TestNewestPageRequestedBeforeRejoinIsDiscarded(t *testing.T) {
	rejoined := func(t *testing.T) Model {
		m := withBucket(chatReadyModel(t), roomHistory{loading: true}, 10)
		next, _ := m.Update(api.WSFrameReceived{
			Type: "joined", Raw: memberFrameJSON("joined", "general", m.userID, "me", 20, 1), Generation: 1,
		})
		return next.(Model)
	}
	page := func(id int64, next string) api.RoomEventsLoaded {
		return api.RoomEventsLoaded{RoomID: "general", Events: []api.TimelineEvent{chatMsg(id, "m")}, Next: next, Generation: 1}
	}
	t.Run("the page is dropped and the open room is fetched again", func(t *testing.T) {
		next, cmd := rejoined(t).Update(page(10, "10"))
		m := next.(Model)
		assertBucket(t, m, 20)
		if h := m.histories["general"]; cmd == nil || h != (roomHistory{loading: true}) {
			t.Fatalf("history = %+v, cmd set = %t, want a new fetch in flight", h, cmd != nil)
		}
		next, _ = m.Update(page(15, "15"))
		assertBucket(t, next.(Model), 15, 20)
	})
	t.Run("a failed request leaves the next page usable", func(t *testing.T) {
		next, _ := rejoined(t).Update(api.RoomEventsLoadFailed{RoomID: "general", Generation: 1})
		if h := next.(Model).histories["general"]; h != (roomHistory{}) {
			t.Errorf("history = %+v, want it unfetched", h)
		}
	})
}
