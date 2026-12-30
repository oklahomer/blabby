package user

import (
	"log/slog"

	"github.com/asynkron/protoactor-go/actor"

	"github.com/oklahomer/blabby/internal/supervision"
)

// classifyRecentEventsFailure restarts the stateless recent-events worker after an
// unexpected panic. The job that panicked is dropped, and the worker continues
// with its remaining mailbox under the same PID. The restart budget is unlimited
// for the reason ADR-017 gives: a stopped worker would leave the grain sending
// jobs to a dead PID.
func classifyRecentEventsFailure(_ any) actor.Directive {
	return actor.RestartDirective
}

// recentEventsAttrs builds the supervision log envelope from the job the worker
// panicked on. An unrecognized message falls back to the worker PID.
func recentEventsAttrs(child *actor.PID, message any) []slog.Attr {
	job, ok := message.(*recentEventsJob)
	if !ok {
		return []slog.Attr{
			slog.String("grain_type", userGrainKind),
			slog.String("actor_path", child.String()),
		}
	}
	return []slog.Attr{
		slog.String("grain_type", job.grainKind),
		slog.String("grain_id", job.userID),
		slog.String("room_id", job.room.ID().String()),
	}
}

// newRecentEventsSupervisor builds the strategy that governs the User grain's
// recent-events worker. A nil logger falls back to slog.Default().
func newRecentEventsSupervisor(logger *slog.Logger) actor.SupervisorStrategy {
	strategy, err := supervision.NewLoggingStrategy(supervision.Config{
		Event:   eventUserRecentEventsSupervision,
		Decider: classifyRecentEventsFailure,
		Attrs:   recentEventsAttrs,
		Logger:  logger,
		Apply:   actor.NewRestartingStrategy(),
	})
	if err != nil {
		panic(err)
	}
	return strategy
}
