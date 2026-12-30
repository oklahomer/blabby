package connection

import (
	"testing"
	"time"

	"github.com/asynkron/protoactor-go/actor"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonpb "github.com/oklahomer/blabby/gen/common"
	userpb "github.com/oklahomer/blabby/gen/user"
)

func recentDelivery(events ...*commonpb.TimelineEvent) *userpb.RecentEventsDelivery {
	return &userpb.RecentEventsDelivery{
		Room:   fanoutRoom(),
		Recent: &commonpb.RecentRoomEvents{Events: events, HasMore: len(events) > 0},
	}
}

func recentMessage(eventID, text string) *commonpb.TimelineEvent {
	return &commonpb.TimelineEvent{
		EventId: eventID, Kind: commonpb.TimelineEvent_KIND_MESSAGE, PublicCode: "B000000002", DisplayName: "Bob",
		Text: text, Timestamp: timestamppb.New(time.UnixMilli(1_700_000_000_000)),
	}
}

func TestRecentEvents_SerialiseToWire(t *testing.T) {
	tests := []struct {
		name     string
		delivery *userpb.RecentEventsDelivery
		want     string
	}{
		{
			name:     "events with an older page",
			delivery: recentDelivery(recentMessage("101", "hello")),
			want:     `{"type":"recent_events","room_id":"RG000000004","events":[{"id":"101","type":"message","sender":{"id":"UB000000002","name":"Bob"},"text":"hello","timestamp":1700000000000}],"next":"101"}`,
		},
		{
			name:     "room without events",
			delivery: recentDelivery(),
			want:     `{"type":"recent_events","room_id":"RG000000004","events":[],"next":null}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sess := startSession(t, aliceAuthenticator(), &recordingGrainCaller{})
			authenticate(t, sess)
			sess.system.Root.Send(sess.pid, tt.delivery)

			if err := sess.client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatalf("SetReadDeadline: %v", err)
			}
			_, data, err := sess.client.ReadMessage()
			if err != nil {
				t.Fatalf("ReadMessage: %v", err)
			}
			if string(data) != tt.want {
				t.Errorf("frame:\n got %s\nwant %s", data, tt.want)
			}
		})
	}
}

// deliveringGrainCaller sends a recent-events delivery to the registering actor
// before the registration returns, as a fast Room grain can.
type deliveringGrainCaller struct {
	system chan *actor.ActorSystem
}

func (c *deliveringGrainCaller) RegisterConnection(_ string, req *userpb.RegisterConnectionRequest) (*userpb.RegisterConnectionResponse, error) {
	pid := req.GetRequesterPid()
	(<-c.system).Root.Send(actor.NewPID(pid.GetAddress(), pid.GetId()), recentDelivery(recentMessage("101", "hello")))
	return &userpb.RegisterConnectionResponse{}, nil
}

func TestRecentEvents_FollowAuthOk(t *testing.T) {
	caller := &deliveringGrainCaller{system: make(chan *actor.ActorSystem, 1)}
	sess := startSession(t, aliceAuthenticator(), caller)
	caller.system <- sess.system

	authenticate(t, sess)
	if got := readJSON(t, sess.client); got["type"] != "recent_events" {
		t.Errorf("second frame = %v, want recent_events", got)
	}
}

func TestRecentEvents_MalformedDeliveryDropsFrame(t *testing.T) {
	noRoom := recentDelivery(recentMessage("101", "hello"))
	noRoom.Room = nil
	noRecent := &userpb.RecentEventsDelivery{Room: fanoutRoom()}
	for name, delivery := range map[string]*userpb.RecentEventsDelivery{
		"missing room":          noRoom,
		"missing recent events": noRecent,
		"malformed event":       recentDelivery(recentMessage("", "hello")),
	} {
		t.Run(name, func(t *testing.T) {
			sess := startSession(t, aliceAuthenticator(), &recordingGrainCaller{})
			authenticate(t, sess)
			sess.system.Root.Send(sess.pid, delivery)
			assertDeliveryFlows(t, sess, "still open")
		})
	}
}

// TestRecentEvents_ManyRoomsLeaveRoomForLiveTraffic sends more rooms than the
// outbound buffer holds to a connection whose client reads nothing. The surplus is
// dropped, and live messages, whose overflow stops the actor, still fit.
func TestRecentEvents_ManyRoomsLeaveRoomForLiveTraffic(t *testing.T) {
	system := actor.NewActorSystem()
	t.Cleanup(system.Shutdown)
	uc := &UserConnection{outbound: make(chan any, outboundBufferSize)}
	recovered := make(chan any, 1)
	pid := system.Root.Spawn(actor.PropsFromFunc(func(ctx actor.Context) {
		if _, ok := ctx.Message().(*userpb.RecentEventsDelivery); !ok {
			return
		}
		defer func() { recovered <- recover() }()
		for range 2 * outboundBufferSize {
			uc.postAuthBehavior(ctx)
		}
		for range outboundBufferSize / 4 {
			uc.sendOutbound(ctx, &AppPing{})
		}
	}))
	system.Root.Send(pid, recentDelivery(recentMessage("101", "hello")))

	select {
	case r := <-recovered:
		if r != nil {
			t.Fatalf("recent events used up the outbound buffer: %v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the behavior never ran")
	}
	if len(uc.outbound) <= outboundBufferSize/4 {
		t.Errorf("outbound holds %d messages, want recent events among them", len(uc.outbound))
	}
}
