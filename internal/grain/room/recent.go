package room

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/oklahomer/blabby/internal/id"
	"github.com/oklahomer/blabby/internal/persistence"
	"github.com/oklahomer/blabby/internal/persistence/postgres"
)

// recentEventLimit is the number of timeline events a Room grain keeps in memory
// (ADR-008). It also bounds what a client receives in one frame: 30 messages of
// 4 KiB stay below the bundled client's 1 MiB read limit even when JSON escaping
// expands every byte to six.
const recentEventLimit = 30

// RecentEvents is the newest part of a room's timeline, newest first. HasMore
// reports whether the timeline holds an event older than the last entry.
type RecentEvents struct {
	Entries []persistence.TimelineEntry
	HasMore bool
}

// add places entry at its position in event-id order and evicts the oldest entry
// once the limit is exceeded. Ids can arrive out of order because the minting
// nodes' clocks differ (ADR-019), so the newest event is not always the last one
// added.
func (r *RecentEvents) add(entry persistence.TimelineEntry) {
	i, _ := slices.BinarySearchFunc(r.Entries, entry, func(a, b persistence.TimelineEntry) int {
		return cmp.Compare(b.ID.Int64(), a.ID.Int64())
	})
	r.Entries = slices.Insert(r.Entries, i, entry)
	if len(r.Entries) > recentEventLimit {
		r.Entries = slices.Delete(r.Entries, recentEventLimit, len(r.Entries))
		r.HasMore = true
	}
}

// RecentEventLoader is the Room grain's port for reading the newest events of its
// own timeline.
//
// The implementation owns its own latency budget, as RoomLoader does.
type RecentEventLoader interface {
	// LoadRecentEvents returns the newest limit events of the room's timeline. A
	// room without events yields no entries, not an error.
	LoadRecentEvents(ctx context.Context, roomID id.RoomID, limit int) (RecentEvents, error)
}

// recentEventLoadTimeout bounds a single read of the recent events.
const recentEventLoadTimeout = 3 * time.Second

// journalRecentEventLoader is the production RecentEventLoader: the journal over
// the backend's pool.
type journalRecentEventLoader struct {
	journal *persistence.Journal
	pool    postgres.Querier
}

// NewRecentEventLoader builds the production RecentEventLoader over pool. The
// journal has no id source because the loader only reads events.
func NewRecentEventLoader(pool postgres.Querier) RecentEventLoader {
	return &journalRecentEventLoader{journal: persistence.NewJournal(nil), pool: pool}
}

func (l *journalRecentEventLoader) LoadRecentEvents(ctx context.Context, roomID id.RoomID, limit int) (RecentEvents, error) {
	ctx, cancel := context.WithTimeout(ctx, recentEventLoadTimeout)
	defer cancel()

	entries, hasMore, err := l.journal.Timeline(ctx, l.pool, roomID, persistence.TimelineParams{Limit: limit})
	if err != nil {
		return RecentEvents{}, err
	}
	return RecentEvents{Entries: entries, HasMore: hasMore}, nil
}
