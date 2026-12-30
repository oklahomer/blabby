package user_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/asynkron/protoactor-go/actor"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonpb "github.com/oklahomer/blabby/gen/common"
	roompb "github.com/oklahomer/blabby/gen/room"
	userpb "github.com/oklahomer/blabby/gen/user"
	"github.com/oklahomer/blabby/internal/errcode"
	"github.com/oklahomer/blabby/internal/id"
)

// recentOf is a room's recent events with one message whose text names the room.
func recentOf(roomID id.RoomID, _ *roompb.GetRecentEventsRequest) (*roompb.GetRecentEventsResponse, error) {
	return &roompb.GetRecentEventsResponse{Recent: &commonpb.RecentRoomEvents{
		Events: []*commonpb.TimelineEvent{{EventId: "1", Kind: commonpb.TimelineEvent_KIND_MESSAGE, Text: "in " + roomID.String()}},
	}}, nil
}

func mustJoinRoom(t *testing.T, h *grainHarness, roomID string) {
	t.Helper()
	resp, err := h.g.JoinRoom(&userpb.JoinRoomRequest{RoomId: roomID}, fakeUserCtx("1"))
	if err != nil || resp.GetError() != nil {
		t.Fatalf("JoinRoom(%s): err=%v resp_error=%+v", roomID, err, resp.GetError())
	}
}

// recentDeliveries renders every recent-events delivery as "pid room".
func recentDeliveries(calls []sendCall) []string {
	var out []string
	for _, c := range calls {
		if d, ok := c.Msg.(*userpb.RecentEventsDelivery); ok {
			out = append(out, c.PID.GetId()+" "+d.GetRoom().GetRoomId())
		}
	}
	return out
}

func TestGrain_RegisterConnection_SendsRecentEventsToNewConnectionOnly(t *testing.T) {
	h := newGrain(t)
	h.rooms.recentFn = recentOf
	mustJoinRoom(t, h, "4")
	mustJoinRoom(t, h, "5")
	first, second := actor.NewPID("addr", "conn-1"), actor.NewPID("addr", "conn-2")

	mustRegister(t, h, first)
	if got, want := recentDeliveries(h.sender.Calls()), []string{"conn-1 4", "conn-1 5"}; !slices.Equal(got, want) {
		t.Fatalf("deliveries after the first registration: got %v, want %v", got, want)
	}

	before := len(h.sender.Calls())
	mustRegister(t, h, second)
	added := h.sender.Calls()[before:]
	if got, want := recentDeliveries(added), []string{"conn-2 4", "conn-2 5"}; !slices.Equal(got, want) {
		t.Fatalf("deliveries after the second registration: got %v, want %v", got, want)
	}
	delivery := added[0].Msg.(*userpb.RecentEventsDelivery)
	if got := delivery.GetRecent().GetEvents(); len(got) != 1 || got[0].GetText() != "in 4" {
		t.Errorf("recent events of room 4: got %v", got)
	}
	if got := delivery.GetRoom().GetPublicCode(); got != stubRoomCode {
		t.Errorf("room public code: got %q, want %q", got, stubRoomCode)
	}

	// Live traffic still reaches every connection.
	before = len(h.sender.Calls())
	if _, err := h.g.ForwardMessage(&userpb.ForwardMessageRequest{
		Room: stubRoomRef("4"), Sender: &commonpb.UserRef{Id: "2", Name: "Bob"}, Text: "live", Timestamp: timestamppb.New(time.UnixMilli(1)),
	}, fakeUserCtx("1")); err != nil {
		t.Fatalf("ForwardMessage: %v", err)
	}
	var recipients []string
	for _, c := range h.sender.Calls()[before:] {
		recipients = append(recipients, c.PID.GetId())
	}
	if want := []string{"conn-1", "conn-2"}; !slices.Equal(recipients, want) {
		t.Errorf("live message recipients: got %v, want %v", recipients, want)
	}
}

func TestGrain_RegisterConnection_ReregistrationSendsAgain(t *testing.T) {
	h := newGrain(t)
	mustJoinRoom(t, h, "4")
	first, second := actor.NewPID("addr", "conn-1"), actor.NewPID("addr", "conn-2")
	mustRegister(t, h, first)
	mustRegister(t, h, second)
	mustRegister(t, h, first)

	if got, want := recentDeliveries(h.sender.Calls()), []string{"conn-1 4", "conn-2 4", "conn-1 4"}; !slices.Equal(got, want) {
		t.Errorf("deliveries: got %v, want %v", got, want)
	}
}

func TestGrain_RegisterConnection_SkipsRoomThatFails(t *testing.T) {
	failures := map[string]func() (*roompb.GetRecentEventsResponse, error){
		"transport error": func() (*roompb.GetRecentEventsResponse, error) { return nil, errors.New("timeout") },
		"room refusal": func() (*roompb.GetRecentEventsResponse, error) {
			return &roompb.GetRecentEventsResponse{Error: &commonpb.ErrorDetail{
				Code: errcode.RoomNotMember.Int32(), Status: errcode.RoomNotMember.Status(),
			}}, nil
		},
		"response without events or error": func() (*roompb.GetRecentEventsResponse, error) {
			return &roompb.GetRecentEventsResponse{}, nil
		},
	}
	for name, fail := range failures {
		t.Run(name, func(t *testing.T) {
			h := newGrain(t)
			mustJoinRoom(t, h, "4")
			mustJoinRoom(t, h, "5")
			h.rooms.recentFn = func(roomID id.RoomID, req *roompb.GetRecentEventsRequest) (*roompb.GetRecentEventsResponse, error) {
				if roomID.String() == "4" {
					return fail()
				}
				return recentOf(roomID, req)
			}

			mustRegister(t, h, actor.NewPID("addr", "conn-1"))
			if got, want := recentDeliveries(h.sender.Calls()), []string{"conn-1 5"}; !slices.Equal(got, want) {
				t.Errorf("deliveries: got %v, want %v", got, want)
			}
		})
	}
}

func TestGrain_RegisterConnection_AsksNoRoomWithoutJoinedRooms(t *testing.T) {
	h := newGrain(t)
	mustRegister(t, h, actor.NewPID("addr", "conn-1"))
	if len(h.rooms.recentCalls) != 0 || len(h.sender.Calls()) != 0 {
		t.Errorf("rooms asked: %v, messages sent: %d; want none", h.rooms.recentCalls, len(h.sender.Calls()))
	}
}

// alreadyMember is the Room grain's answer to a join by a current member.
func alreadyMember(roomID string) *roompb.JoinResponse {
	return &roompb.JoinResponse{Room: stubRoomRef(roomID), Error: &commonpb.ErrorDetail{
		Code: errcode.RoomAlreadyMember.Int32(), Status: errcode.RoomAlreadyMember.Status(),
	}}
}

// TestGrain_JoinRoom_SendsRecentEventsOnlyWithoutJoinedEvent covers which joins send
// the recent events themselves. A new membership is announced by the Room grain, and
// NotifyRoomEvent sends the recent events after that announcement.
func TestGrain_JoinRoom_SendsRecentEventsOnlyWithoutJoinedEvent(t *testing.T) {
	tests := []struct {
		name  string
		known bool // the grain has the room in its joined set already
		resp  *roompb.JoinResponse
		want  []string
	}{
		{name: "new member", resp: &roompb.JoinResponse{Room: stubRoomRef("4")}},
		{name: "new member of a room the grain still lists", known: true, resp: &roompb.JoinResponse{Room: stubRoomRef("4")}},
		{name: "existing member of a room the grain does not know", resp: alreadyMember("4"), want: []string{"conn-1 4", "conn-2 4"}},
		{name: "repeated join of a known room", known: true, resp: alreadyMember("4")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newGrain(t)
			mustRegister(t, h, actor.NewPID("addr", "conn-1"))
			mustRegister(t, h, actor.NewPID("addr", "conn-2"))
			if tt.known {
				mustJoinRoom(t, h, "4")
			}
			sentBefore, askedBefore := len(h.sender.Calls()), len(h.rooms.recentCalls)
			h.rooms.defaultJoin = tt.resp
			h.rooms.recentFn = recentOf

			mustJoinRoom(t, h, "4")

			assertRecentEvents(t, h.sender.Calls()[sentBefore:], tt.want)
			wantAsked := 0
			if tt.want != nil {
				wantAsked = 1
			}
			if got := len(h.rooms.recentCalls) - askedBefore; got != wantAsked {
				t.Errorf("GetRecentEvents calls: got %d, want %d", got, wantAsked)
			}
		})
	}
}

func TestGrain_JoinRoom_SucceedsWithoutRecentEvents(t *testing.T) {
	h := newGrain(t)
	mustRegister(t, h, actor.NewPID("addr", "conn-1"))
	h.rooms.defaultJoin = alreadyMember("4")
	h.rooms.recentFn = func(id.RoomID, *roompb.GetRecentEventsRequest) (*roompb.GetRecentEventsResponse, error) {
		return nil, errors.New("timeout")
	}
	mustJoinRoom(t, h, "4")
	if got := recentDeliveries(h.sender.Calls()); len(got) != 0 {
		t.Errorf("deliveries after a failed read: got %v, want none", got)
	}
	if got := h.g.JoinedRooms(); !slices.Equal(got, []id.RoomID{mustRoomID(t, "4")}) {
		t.Errorf("JoinedRooms: got %v, want [4]", got)
	}

	// A room without events is reported, unlike one that could not be read.
	h.rooms.defaultJoin = alreadyMember("5")
	h.rooms.recentFn = nil
	mustJoinRoom(t, h, "5")
	if got, want := recentDeliveries(h.sender.Calls()), []string{"conn-1 5"}; !slices.Equal(got, want) {
		t.Errorf("deliveries for a room without events: got %v, want %v", got, want)
	}
}

// assertRecentEvents checks the recipients of the recent events in sent, and that each
// delivery carries what recentOf returned for its room.
func assertRecentEvents(t *testing.T, sent []sendCall, want []string) {
	t.Helper()
	if got := recentDeliveries(sent); !slices.Equal(got, want) {
		t.Errorf("deliveries: got %v, want %v", got, want)
	}
	for _, c := range sent {
		d, ok := c.Msg.(*userpb.RecentEventsDelivery)
		if !ok {
			continue
		}
		if events := d.GetRecent().GetEvents(); len(events) != 1 || events[0].GetText() != "in "+d.GetRoom().GetRoomId() {
			t.Errorf("recent events for %s: got %v", c.PID.GetId(), events)
		}
		if got := d.GetRoom().GetPublicCode(); got != stubRoomCode {
			t.Errorf("room public code: got %q, want %q", got, stubRoomCode)
		}
	}
}

func TestGrain_NotifyRoomEvent_RecentEventsFollowOwnJoin(t *testing.T) {
	const (
		joined = userpb.RoomEventType_ROOM_EVENT_TYPE_JOINED
		left   = userpb.RoomEventType_ROOM_EVENT_TYPE_LEFT
	)
	tests := []struct {
		name      string
		eventType userpb.RoomEventType
		userID    string
		fail      bool
		wantAsked int
		want      []string // the recipients of the recent events
	}{
		{name: "own join", eventType: joined, userID: "1", wantAsked: 1, want: []string{"conn-1 4", "conn-2 4"}},
		{name: "own join without readable recent events", eventType: joined, userID: "1", fail: true, wantAsked: 1},
		{name: "join of another user", eventType: joined, userID: "2"},
		{name: "own leave", eventType: left, userID: "1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newGrain(t)
			mustRegister(t, h, actor.NewPID("addr", "conn-1"))
			mustRegister(t, h, actor.NewPID("addr", "conn-2"))
			event := &userpb.NotifyRoomEventRequest{
				Room: stubRoomRef("4"), User: &commonpb.UserRef{Id: tt.userID, Name: "Someone"}, EventType: tt.eventType,
			}
			sentWhenAsked := -1
			h.rooms.recentFn = func(roomID id.RoomID, req *roompb.GetRecentEventsRequest) (*roompb.GetRecentEventsResponse, error) {
				sentWhenAsked = len(h.sender.Calls())
				if req.GetUserId() != "1" {
					t.Errorf("GetRecentEvents user_id: got %q, want the joining user", req.GetUserId())
				}
				if tt.fail {
					return nil, errors.New("timeout")
				}
				return recentOf(roomID, req)
			}

			if _, err := h.g.NotifyRoomEvent(event, fakeUserCtx("1")); err != nil {
				t.Fatalf("NotifyRoomEvent: %v", err)
			}

			sent := h.sender.Calls()
			if len(sent) < 2 || sent[0].Msg != event || sent[1].Msg != event {
				t.Fatalf("the event must reach both connections first; sent %v", sent)
			}
			assertRecentEvents(t, sent[2:], tt.want)
			if got := len(h.rooms.recentCalls); got != tt.wantAsked {
				t.Errorf("GetRecentEvents calls: got %d, want %d", got, tt.wantAsked)
			}
			if tt.wantAsked > 0 && sentWhenAsked != 2 {
				t.Errorf("messages sent before the room was asked: got %d, want the event on both connections", sentWhenAsked)
			}
			if got := h.g.JoinedRooms(); len(got) != 0 {
				t.Errorf("JoinedRooms: got %v, want it unchanged", got)
			}
		})
	}
}

func TestGrain_AsksNoRoomForRecentEventsWithoutConnections(t *testing.T) {
	h := newGrain(t)
	if _, err := h.g.NotifyRoomEvent(&userpb.NotifyRoomEventRequest{
		Room: stubRoomRef("4"), User: &commonpb.UserRef{Id: "1", Name: "Alice"}, EventType: userpb.RoomEventType_ROOM_EVENT_TYPE_JOINED,
	}, fakeUserCtx("1")); err != nil {
		t.Fatalf("NotifyRoomEvent: %v", err)
	}
	if got := len(h.rooms.recentCalls); got != 0 {
		t.Errorf("GetRecentEvents calls: got %d, want none", got)
	}
}
