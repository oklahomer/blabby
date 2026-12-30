package user

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/asynkron/protoactor-go/actor"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/oklahomer/blabby/gen/common"
	roompb "github.com/oklahomer/blabby/gen/room"
	userpb "github.com/oklahomer/blabby/gen/user"
	"github.com/oklahomer/blabby/internal/domain"
	"github.com/oklahomer/blabby/internal/id"
)

// recentEventsJob asks for one room's recent events to be sent to one newly
// registered connection. It names a single recipient, so the events cannot reach the user's other
// connections, which hold them already. The log-context strings are captured from
// the grain context because the worker must not touch it.
type recentEventsJob struct {
	recipient *actor.PID
	room      domain.RoomRef
	userID    string
	grainKind string
}

// recentEventsDispatcher decouples the registration handler from where the rooms
// are asked.
type recentEventsDispatcher interface {
	dispatch(ctx actor.Context, job *recentEventsJob)
}

// actorRecentEventsDispatcher is the production dispatcher: it enqueues the job on
// the grain's long-lived child.
type actorRecentEventsDispatcher struct {
	pid *actor.PID
}

func (d *actorRecentEventsDispatcher) dispatch(ctx actor.Context, job *recentEventsJob) {
	ctx.Send(d.pid, job)
}

// syncRecentEventsDispatcher runs the job inline. It is the unit-test path,
// installed via the export_test seam.
type syncRecentEventsDispatcher struct {
	rooms roomClient
	send  pidSender
}

func (d *syncRecentEventsDispatcher) dispatch(_ actor.Context, job *recentEventsJob) {
	runRecentEvents(d.rooms, d.send, job)
}

// recentEventsWorker is the User grain's child actor that asks Room grains for
// their recent events. It keeps the grain's own mailbox free: a user can be in
// many rooms, and each request can activate a grain. Each room is a separate job,
// so a failure costs one room, and a stopping worker does not first visit the
// rooms that remain.
type recentEventsWorker struct {
	rooms roomClient
}

func (w *recentEventsWorker) Receive(ctx actor.Context) {
	if job, ok := ctx.Message().(*recentEventsJob); ok {
		runRecentEvents(w.rooms, func(pid *actor.PID, msg proto.Message) { ctx.Send(pid, msg) }, job)
	}
}

// runRecentEvents fetches one room's recent events and sends them to the job's
// recipient. On a failure it sends nothing; a client that holds no recent events for
// the room reads the history endpoint.
func runRecentEvents(rooms roomClient, send pidSender, job *recentEventsJob) {
	recent, err := fetchRecentEvents(rooms, job.room.ID(), job.userID)
	if err != nil {
		slog.Warn(eventUserRecentEventsFetchFailed,
			"grain_type", job.grainKind,
			"grain_id", job.userID,
			"room_id", job.room.ID(),
			"error", err,
		)
		return
	}
	send(job.recipient, &userpb.RecentEventsDelivery{Room: protoRoomRef(job.room), Recent: recent})
}

// fetchRecentEvents asks a Room grain for its recent events on behalf of userID.
// The result is never nil when the error is nil.
func fetchRecentEvents(rooms roomClient, roomID id.RoomID, userID string) (*commonpb.RecentRoomEvents, error) {
	resp, err := rooms.GetRecentEvents(roomID, &roompb.GetRecentEventsRequest{UserId: userID})
	if err != nil {
		return nil, err
	}
	if roomErr := resp.GetError(); roomErr != nil {
		return nil, fmt.Errorf("room refused: %s", roomErr.GetStatus())
	}
	if resp.GetRecent() == nil {
		return nil, errors.New("room response carries no recent events")
	}
	return resp.GetRecent(), nil
}
