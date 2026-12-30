package room_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/asynkron/protoactor-go/actor"

	userpb "github.com/oklahomer/blabby/gen/user"
	"github.com/oklahomer/blabby/internal/domain"
	"github.com/oklahomer/blabby/internal/grain/room"
	"github.com/oklahomer/blabby/internal/grain/user"
	"github.com/oklahomer/blabby/internal/id"
	clustertest "github.com/oklahomer/blabby/internal/testutil/cluster"
)

// stubDirectory is a user.Directory returning a fixed display name for any id,
// so the test can prove the seeded name propagates end-to-end through both
// real grains to the connection.
type stubDirectory struct{ name string }

func (d stubDirectory) Resolve(_ context.Context, uid id.UserID) (domain.UserRef, error) {
	code, _ := id.NewPublicCode()
	return domain.NewUserRef(uid, code, d.name)
}

// fanoutProbe is a regular actor that records the fan-out messages a User
// grain delivers to a registered connection PID. It stands in for a
// UserConnection actor so the test can observe end-to-end fan-out delivery.
type fanoutProbe struct {
	mu       sync.Mutex
	notifies []*userpb.NotifyRoomEventRequest
	forwards []*userpb.ForwardMessageRequest
	recents  []*userpb.RecentEventsDelivery
	kinds    []string // every message above, in arrival order
}

func (p *fanoutProbe) Receive(ctx actor.Context) {
	switch msg := ctx.Message().(type) {
	case *userpb.NotifyRoomEventRequest:
		p.mu.Lock()
		p.notifies = append(p.notifies, msg)
		p.kinds = append(p.kinds, "notify")
		p.mu.Unlock()
	case *userpb.ForwardMessageRequest:
		p.mu.Lock()
		p.forwards = append(p.forwards, msg)
		p.kinds = append(p.kinds, "forward")
		p.mu.Unlock()
	case *userpb.RecentEventsDelivery:
		p.mu.Lock()
		p.recents = append(p.recents, msg)
		p.kinds = append(p.kinds, "recent")
		p.mu.Unlock()
	}
}

func (p *fanoutProbe) firstNotify() (*userpb.NotifyRoomEventRequest, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.notifies) == 0 {
		return nil, false
	}
	return p.notifies[0], true
}

func (p *fanoutProbe) firstForward() (*userpb.ForwardMessageRequest, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.forwards) == 0 {
		return nil, false
	}
	return p.forwards[0], true
}

func (p *fanoutProbe) recentDeliveries() []*userpb.RecentEventsDelivery {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.recents)
}

func (p *fanoutProbe) arrivals() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.kinds)
}

// recentEventsCluster starts a cluster with both real grain kinds and returns the
// client of user 1's grain with a function that registers another connection.
func recentEventsCluster(t *testing.T, roomID string) (*userpb.UserGrainGrainClient, func() *fanoutProbe) {
	t.Helper()
	const userID = "1"
	journal := &fakeJournal{}
	c := clustertest.Start(t, user.NewKind(stubDirectory{name: "Alice"}), room.NewKind(
		seededLoader(activeRoomRef(t, roomID)),
		room.WithMembership(journal), room.WithMessages(journal), room.WithRecentEvents(journal),
	))
	uc := userpb.GetUserGrainGrainClient(c, userID)
	return uc, func() *fanoutProbe {
		t.Helper()
		probe := &fanoutProbe{}
		pid := c.ActorSystem.Root.Spawn(actor.PropsFromProducer(func() actor.Actor { return probe }))
		resp, err := uc.RegisterConnection(&userpb.RegisterConnectionRequest{RequesterPid: &userpb.PID{Address: pid.Address, Id: pid.Id}})
		if err != nil || resp.GetError() != nil {
			t.Fatalf("RegisterConnection: err=%v resp_error=%+v", err, resp.GetError())
		}
		return probe
	}
}

func mustJoinThrough(t *testing.T, uc *userpb.UserGrainGrainClient, roomID string) {
	t.Helper()
	resp, err := uc.JoinRoom(&userpb.JoinRoomRequest{RoomId: roomID})
	if err != nil || resp.GetError() != nil {
		t.Fatalf("JoinRoom: err=%v resp_error=%+v", err, resp.GetError())
	}
}

// TestRecentEvents_FollowJoinOnEveryConnection covers the order on which a client
// relies: the user's own join, then the recent events, then live messages.
func TestRecentEvents_FollowJoinOnEveryConnection(t *testing.T) {
	const roomID = "4"
	uc, register := recentEventsCluster(t, roomID)
	probes := map[string]*fanoutProbe{"first": register(), "second": register()}

	mustJoinThrough(t, uc, roomID)
	if _, err := uc.SendMessage(&userpb.SendMessageRequest{RoomId: roomID, Text: "live"}); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	for name, probe := range probes {
		waitFor(t, "live message on the "+name+" connection", func() bool { _, ok := probe.firstForward(); return ok })
		if got, want := probe.arrivals(), []string{"notify", "recent", "forward"}; !slices.Equal(got, want) {
			t.Errorf("%s connection received %v, want %v", name, got, want)
		}
		// The live message can be posted before the recent events are read, and is
		// then part of them too.
		if got := eventIDs(probe.recentDeliveries()[0].GetRecent()); !slices.Contains(got, "1") {
			t.Errorf("%s connection's recent events: got %v, want them to contain the user's own join", name, got)
		}
	}
}

// TestRecentEvents_ConnectReachesOnlyTheRegisteringConnection covers the path between
// the two real grains: a second connection of a user receives the joined room's
// recent events, and the first one, which holds them already, receives none.
func TestRecentEvents_ConnectReachesOnlyTheRegisteringConnection(t *testing.T) {
	const roomID = "4"
	uc, register := recentEventsCluster(t, roomID)

	first := register()
	mustJoinThrough(t, uc, roomID)
	waitFor(t, "recent events delivered to the first connection", func() bool { return len(first.recentDeliveries()) == 1 })
	if _, err := uc.SendMessage(&userpb.SendMessageRequest{RoomId: roomID, Text: "hello"}); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	second := register()
	waitFor(t, "recent events delivered to the second connection", func() bool { return len(second.recentDeliveries()) == 1 })
	if got := eventIDs(second.recentDeliveries()[0].GetRecent()); !slices.Equal(got, []string{"2", "1"}) {
		t.Errorf("second connection's recent events: got %v, want [2 1]", got)
	}

	if _, err := uc.SendMessage(&userpb.SendMessageRequest{RoomId: roomID, Text: "live"}); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	for name, probe := range map[string]*fanoutProbe{"first": first, "second": second} {
		waitFor(t, "live message on the "+name+" connection", func() bool {
			probe.mu.Lock()
			defer probe.mu.Unlock()
			return slices.ContainsFunc(probe.forwards, func(m *userpb.ForwardMessageRequest) bool { return m.GetText() == "live" })
		})
	}
	if got := first.recentDeliveries(); len(got) != 1 {
		t.Errorf("first connection received %d recent-event deliveries, want only the one of the join", len(got))
	}
}

// TestFanout_SelfEcho_NoDeadlock_AndDelivers brings up a real single-member
// cluster with both grain kinds and verifies the ADR-015 fan-out fix:
//
//   - A sole member's JoinRoom and SendMessage return success rather than
//     timing out. Before the fix the Room grain fanned the event back into the
//     same User grain that was still blocked awaiting the command, deadlocking
//     until the request timeout.
//   - The events are still delivered: a probe registered as the user's
//     connection receives the JOINED event and the forwarded message.
func TestFanout_SelfEcho_NoDeadlock_AndDelivers(t *testing.T) {
	const displayName = "Alice Example"
	const userID = "1"
	const roomID = "4"
	c := clustertest.Start(t, user.NewKind(stubDirectory{name: displayName}), room.NewKind(seededLoader(activeRoomRef(t, roomID))))

	probe := &fanoutProbe{}
	probePID := c.ActorSystem.Root.Spawn(actor.PropsFromProducer(func() actor.Actor { return probe }))

	uc := userpb.GetUserGrainGrainClient(c, userID)

	// Register the probe as the user's connection so fan-out has a target.
	if _, err := uc.RegisterConnection(&userpb.RegisterConnectionRequest{
		RequesterPid: &userpb.PID{Address: probePID.Address, Id: probePID.Id},
	}); err != nil {
		t.Fatalf("RegisterConnection: %v", err)
	}

	// Join — the deadlock case. Must return success well within the cluster
	// request timeout instead of timing out.
	joinResp, err := uc.JoinRoom(&userpb.JoinRoomRequest{RoomId: roomID})
	if err != nil {
		t.Fatalf("JoinRoom returned a transport error (deadlock regression): %v", err)
	}
	if ed := joinResp.GetError(); ed != nil {
		t.Fatalf("JoinRoom business error: code=%d status=%q", ed.GetCode(), ed.GetStatus())
	}

	// Send — the message-echo deadlock case.
	sendResp, err := uc.SendMessage(&userpb.SendMessageRequest{RoomId: roomID, Text: "hello"})
	if err != nil {
		t.Fatalf("SendMessage returned a transport error (deadlock regression): %v", err)
	}
	if ed := sendResp.GetError(); ed != nil {
		t.Fatalf("SendMessage business error: code=%d status=%q", ed.GetCode(), ed.GetStatus())
	}
	if sendResp.GetTimestamp() == nil {
		t.Error("SendMessage response missing the server timestamp")
	}

	// Fan-out is asynchronous, so the echoes arrive shortly after the command
	// responses. Poll until both land (or fail on timeout).
	waitFor(t, "JOINED event delivered to connection", func() bool {
		_, ok := probe.firstNotify()
		return ok
	})
	waitFor(t, "forwarded message delivered to connection", func() bool {
		_, ok := probe.firstForward()
		return ok
	})

	notify, _ := probe.firstNotify()
	if notify.GetRoom().GetRoomId() != roomID || notify.GetEventType() != userpb.RoomEventType_ROOM_EVENT_TYPE_JOINED {
		t.Errorf("notify: got room=%q type=%v, want room=%q JOINED",
			notify.GetRoom().GetRoomId(), notify.GetEventType(), roomID)
	}
	if got := notify.GetUser().GetName(); got != displayName {
		t.Errorf("JOINED user name: got %q, want %q (the directory-seeded name must reach the connection)", got, displayName)
	}
	forward, _ := probe.firstForward()
	if forward.GetRoom().GetRoomId() != roomID || forward.GetText() != "hello" {
		t.Errorf("forward: got room=%q text=%q, want room=%q text=%q",
			forward.GetRoom().GetRoomId(), forward.GetText(), roomID, "hello")
	}
	if got := forward.GetSender().GetName(); got != displayName {
		t.Errorf("forwarded sender name: got %q, want %q (the directory-seeded name must reach the connection)", got, displayName)
	}
}

// waitFor polls cond up to a generous deadline, failing the test if it never
// becomes true. Used for the asynchronous fan-out delivery.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}
