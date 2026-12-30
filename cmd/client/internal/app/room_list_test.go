package app

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/gorilla/websocket"

	"github.com/oklahomer/blabby/cmd/client/internal/api"
)

// roomListHarness runs a Model against a server that counts the requests for the room
// list and for room histories.
// Results are fed back by hand, so a test decides what arrives while a request is in
// flight.
type roomListHarness struct {
	t               *testing.T
	m               Model
	requests        atomic.Int32
	historyRequests atomic.Int32
}

func newRoomListHarness(t *testing.T, joined ...string) *roomListHarness {
	t.Helper()
	h := &roomListHarness{t: t, m: chatReadyModel(t)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/rooms/joined":
			h.requests.Add(1)
		case strings.HasSuffix(r.URL.Path, "/events"):
			h.historyRequests.Add(1)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	server, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	h.m.server, h.m.httpClient = server, srv.Client()
	h.m.activeRoomID = ""
	h.m.roomsState.JoinedIDs = joined
	return h
}

// send applies msg and issues the requests it dispatches, dropping their results.
func (h *roomListHarness) send(msg tea.Msg) {
	h.t.Helper()
	next, cmd := h.m.Update(msg)
	h.m = next.(Model)
	runCmd(cmd)
}

func runCmd(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	if batch, ok := cmd().(tea.BatchMsg); ok {
		for _, c := range batch {
			runCmd(c)
		}
	}
}

func (h *roomListHarness) wantRequests(want int32) {
	h.t.Helper()
	if got := h.requests.Load(); got != want {
		h.t.Errorf("GET /rooms/joined requests = %d, want %d", got, want)
	}
}

func (h *roomListHarness) wantRooms(want ...string) {
	h.t.Helper()
	if got := h.m.roomsState.JoinedIDs; !slices.Equal(got, want) {
		h.t.Errorf("room list = %v, want %v", got, want)
	}
}

func roomList(ids ...string) api.JoinedRoomsLoaded {
	rooms := make([]api.Room, len(ids))
	for i, id := range ids {
		rooms[i] = api.Room{ID: id, Name: strings.ToUpper(id)}
	}
	return api.JoinedRoomsLoaded{Rooms: rooms, Generation: 1}
}

func ownFrame(kind, room string, id int64) api.WSFrameReceived {
	return api.WSFrameReceived{Type: kind, Raw: memberFrameJSON(kind, room, "u-rina-1", "me", id, 1), Generation: 1}
}

func recentFrameFor(room string) api.WSFrameReceived {
	return api.WSFrameReceived{
		Type: "recent_events", Raw: []byte(`{"type":"recent_events","room_id":"` + room + `","events":[],"next":null}`), Generation: 1,
	}
}

// TestJoinElsewhereUpdatesRoomList covers a join, or a room creation, by another
// device of the user: the room appears in the list, but the view stays.
func TestJoinElsewhereUpdatesRoomList(t *testing.T) {
	for name, frames := range map[string][]tea.Msg{
		"join":                       {ownFrame("joined", "b", 7), recentFrameFor("b")},
		"join without recent events": {ownFrame("joined", "b", 7)},
		"room creation":              {recentFrameFor("b")},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRoomListHarness(t, "a")
			h.m.activeRoomID = "a"
			for _, frame := range frames {
				h.send(frame)
			}
			h.send(roomList("a", "b"))
			h.wantRooms("a", "b")
			h.wantRequests(1)
			if h.m.activeRoomID != "a" {
				t.Errorf("active room = %q, want it unchanged", h.m.activeRoomID)
			}
		})
	}
}

func TestOwnJoinRequestsRoomListOnce(t *testing.T) {
	join := api.RoomJoined{RoomID: "b", RoomName: "B", Generation: 1}
	for name, msgs := range map[string][]tea.Msg{
		"response last":  {ownFrame("joined", "b", 7), recentFrameFor("b"), join},
		"response first": {join, ownFrame("joined", "b", 7), recentFrameFor("b")},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRoomListHarness(t, "a")
			for _, msg := range msgs {
				h.send(msg)
			}
			h.send(roomList("a", "b"))
			h.wantRooms("a", "b")
			h.wantRequests(1)
		})
	}
}

func TestConnectRequestsRoomListOnce(t *testing.T) {
	h := newRoomListHarness(t)
	h.m = h.m.SetProgram(&captureSender{}).OpenLoginModal()
	// The handshake dispatches the first request; its commands are not run here.
	next, _ := h.m.Update(api.WSAuthSucceeded{UserID: "u-rina-1", Conn: &websocket.Conn{}, Generation: 1})
	h.m = next.(Model)
	for _, room := range []string{"a", "b", "c"} {
		h.send(recentFrameFor(room))
	}
	h.send(roomList("a", "b", "c"))
	h.send(recentFrameFor("a")) // a resend after the connection registered again
	h.wantRequests(0)
}

// TestRoomListRequestedBeforeChangeIsRepeatedOnce covers a list that the server
// built before a change that the client learns of while the request is in flight.
func TestRoomListRequestedBeforeChangeIsRepeatedOnce(t *testing.T) {
	for name, tt := range map[string]struct {
		change tea.Msg
		stale  api.JoinedRoomsLoaded
	}{
		"join":  {change: recentFrameFor("b"), stale: roomList("a")},
		"leave": {change: ownFrame("left", "a", 7), stale: roomList("a")},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRoomListHarness(t, "a")
			h.m, _ = h.m.loadRoomList()
			h.send(tt.change)
			h.wantRequests(0)
			h.send(tt.stale)
			h.wantRequests(1)
			h.send(tt.stale) // the server disagrees: accept its answer
			h.wantRequests(1)
			h.wantRooms("a")
		})
	}
}

func TestRoomListRequestCanFollowFailedOne(t *testing.T) {
	h := newRoomListHarness(t, "a")
	h.send(recentFrameFor("b"))
	h.send(api.JoinedRoomsLoadFailed{HTTPStatus: http.StatusServiceUnavailable, Generation: 1})
	h.wantRequests(1)
	h.send(recentFrameFor("b"))
	h.wantRequests(2)

	// The pane shows the failure in place of the list, so even a change that the
	// list already contains is a reason to load it.
	h.send(api.JoinedRoomsLoadFailed{HTTPStatus: http.StatusServiceUnavailable, Generation: 1})
	h.send(recentFrameFor("a"))
	h.wantRequests(3)
}

func TestOwnLeftFrame(t *testing.T) {
	t.Run("closes the open room and drops it from the list", func(t *testing.T) {
		h := newRoomListHarness(t, "a", "b")
		h.m.activeRoomID, h.m.mainviewState.RoomLabel = "b", "B"
		h.m.composer = newComposer(20)
		h.m.composer.Focus()
		h.send(ownFrame("left", "b", 7))
		if h.m.activeRoomID != "" || h.m.mainviewState.RoomLabel != "" {
			t.Errorf("active room = %q (%q), want none", h.m.activeRoomID, h.m.mainviewState.RoomLabel)
		}
		if h.m.composer.Focused() {
			t.Error("composer still takes input without an open room")
		}
		h.send(roomList("a"))
		h.wantRooms("a")
		h.wantRequests(1)
	})
	t.Run("keeps another open room", func(t *testing.T) {
		h := newRoomListHarness(t, "a", "b")
		h.m.activeRoomID = "a"
		h.send(ownFrame("left", "b", 7))
		if h.m.activeRoomID != "a" {
			t.Errorf("active room = %q, want a", h.m.activeRoomID)
		}
		h.wantRequests(1)
	})
	t.Run("of another member changes nothing", func(t *testing.T) {
		h := newRoomListHarness(t, "a")
		h.m.activeRoomID = "a"
		h.send(api.WSFrameReceived{Type: "left", Raw: memberFrameJSON("left", "a", "u-x", "X", 7, 1), Generation: 1})
		h.wantRequests(0)
		if h.m.activeRoomID != "a" {
			t.Errorf("active room = %q, want a", h.m.activeRoomID)
		}
	})
	t.Run("that a rejoin overtook keeps the room open", func(t *testing.T) {
		h := newRoomListHarness(t, "a")
		h.m.activeRoomID = "a"
		h.send(ownFrame("joined", "a", 8))
		h.send(ownFrame("left", "a", 7))
		if h.m.activeRoomID != "a" {
			t.Errorf("active room = %q, want a", h.m.activeRoomID)
		}
	})
}

// TestRoomListUpdateKeepsCursorOnRoom covers a list that another device changed: the
// selection must not slide to a different room under the user's fingers.
func TestRoomListUpdateKeepsCursorOnRoom(t *testing.T) {
	h := newRoomListHarness(t, "b", "c")
	h.m.roomsState.Cursor = 1
	h.send(roomList("a", "b", "c"))
	if got := h.m.roomsState.ActiveID(); got != "c" {
		t.Errorf("cursor is on %q, want c", got)
	}
}
