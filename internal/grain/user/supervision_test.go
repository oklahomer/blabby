package user

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/asynkron/protoactor-go/actor"

	commonpb "github.com/oklahomer/blabby/gen/common"
	roompb "github.com/oklahomer/blabby/gen/room"
	userpb "github.com/oklahomer/blabby/gen/user"
	"github.com/oklahomer/blabby/internal/domain"
	"github.com/oklahomer/blabby/internal/id"
)

// panicOnceRoomClient panics on the first GetRecentEvents call.
type panicOnceRoomClient struct {
	roomClient
	calls int
}

func (c *panicOnceRoomClient) GetRecentEvents(id.RoomID, *roompb.GetRecentEventsRequest) (*roompb.GetRecentEventsResponse, error) {
	c.calls++
	if c.calls == 1 {
		panic("unexpected room client panic")
	}
	return &roompb.GetRecentEventsResponse{Recent: &commonpb.RecentRoomEvents{}}, nil
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) lines() [][]byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Split(bytes.Clone(b.buf.Bytes()), []byte("\n"))
}

func recentJob(t *testing.T, recipient *actor.PID, rawRoomID int64) *recentEventsJob {
	t.Helper()
	roomID, err := id.NewRoomID(rawRoomID)
	if err != nil {
		t.Fatalf("NewRoomID: %v", err)
	}
	code, err := id.NewPublicCode()
	if err != nil {
		t.Fatalf("NewPublicCode: %v", err)
	}
	ref, err := domain.NewRoomRef(domain.RoomRefParams{ID: roomID, PublicCode: code, Name: "Room", Status: domain.RoomStatusActive})
	if err != nil {
		t.Fatalf("NewRoomRef: %v", err)
	}
	return &recentEventsJob{recipient: recipient, room: ref, userID: "1", grainKind: userGrainKind}
}

// TestRecentEventsWorkerRestartDropsOneRoom drives the real worker under its real
// supervisor, installed on the parent's props as NewKind installs it.
func TestRecentEventsWorkerRestartDropsOneRoom(t *testing.T) {
	system := actor.NewActorSystem()
	t.Cleanup(system.Shutdown)
	logs := &syncBuffer{}
	received := make(chan string, 2)
	recipient := system.Root.Spawn(actor.PropsFromFunc(func(ctx actor.Context) {
		if d, ok := ctx.Message().(*userpb.RecentEventsDelivery); ok {
			received <- d.GetRoom().GetRoomId()
		}
	}))
	client := &panicOnceRoomClient{}
	workers := make(chan *actor.PID, 1)
	system.Root.Spawn(actor.PropsFromFunc(func(ctx actor.Context) {
		if _, ok := ctx.Message().(*actor.Started); ok {
			workers <- ctx.Spawn(actor.PropsFromProducer(func() actor.Actor { return &recentEventsWorker{rooms: client} }))
		}
	}, actor.WithSupervisor(newRecentEventsSupervisor(slog.New(slog.NewJSONHandler(logs, nil))))))
	worker := <-workers

	system.Root.Send(worker, recentJob(t, recipient, 4))
	system.Root.Send(worker, recentJob(t, recipient, 5))

	select {
	case got := <-received:
		if got != "5" {
			t.Errorf("delivered room %s, want 5 (room 4 panicked)", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not process the next job after the restart")
	}

	for _, raw := range logs.lines() {
		var line map[string]any
		if err := json.Unmarshal(raw, &line); err != nil || line["msg"] != eventUserRecentEventsSupervision {
			continue
		}
		if line["grain_type"] != userGrainKind || line["grain_id"] != "1" || line["room_id"] != "4" {
			t.Errorf("supervision log identifies %v/%v room %v, want %s/1 room 4", line["grain_type"], line["grain_id"], line["room_id"], userGrainKind)
		}
		return
	}
	t.Errorf("no %s log line emitted", eventUserRecentEventsSupervision)
}
