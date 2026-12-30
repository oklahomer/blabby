package room_test

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/oklahomer/blabby/internal/grain/room"
	"github.com/oklahomer/blabby/internal/id"
	"github.com/oklahomer/blabby/internal/persistence"
	"github.com/oklahomer/blabby/internal/persistence/postgres"
)

// skewedIDSource mints ids that go back by one step on every second call, as when
// nodes with different clocks append to the same room.
type skewedIDSource struct{ calls, base int64 }

func (s *skewedIDSource) Next() (int64, error) {
	s.calls++
	next := s.base + 10*s.calls
	if s.calls%2 == 0 {
		next -= 15
	}
	return next, nil
}

// TestGrain_RecentEvents_Integration runs the Room grain over its production
// stores. It proves that the recent events equal the newest page of the timeline,
// before and after a reactivation, and that paging back from them yields every
// event of the room exactly once. Skipped unless BLABBY_DATABASE_URL points at a
// reachable PostgreSQL with the schema and the dev seed applied.
func TestGrain_RecentEvents_Integration(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("BLABBY_DATABASE_URL"))
	if dsn == "" {
		t.Skip("BLABBY_DATABASE_URL not set; skipping database integration test")
	}
	ctx := context.Background()
	pool, err := postgres.NewPool(ctx, postgres.Config{
		DSN: dsn, MaxConns: 4, MaxConnIdleTime: time.Minute, MaxConnLifetime: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)

	const roomNumber = 8_100_000_001
	roomID, err := id.NewRoomID(roomNumber)
	if err != nil {
		t.Fatalf("NewRoomID: %v", err)
	}
	clean := func() error {
		for _, table := range []string{"event WHERE room_id", "room_membership WHERE room_id", "room WHERE id"} {
			if _, err := pool.Exec(context.Background(), "DELETE FROM "+table+" = $1", int64(roomNumber)); err != nil {
				return err
			}
		}
		return nil
	}
	if err := clean(); err != nil {
		t.Fatalf("clean fixtures: %v", err)
	}
	t.Cleanup(func() {
		if err := clean(); err != nil {
			t.Errorf("clean fixtures: %v", err)
		}
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO room (id, public_code, display_name, created_by, status)
		VALUES ($1, $2, 'Recent events test', 1, 'active')`, int64(roomNumber), fmt.Sprint(roomNumber)); err != nil {
		t.Fatalf("insert room: %v", err)
	}

	ids := &skewedIDSource{base: 8_100_000_000_000}
	activate := func() *room.Grain {
		g := &room.Grain{}
		g.SetNotifier(&fakeNotifier{})
		g.SetLoader(room.NewRoomRepoLoader(pool))
		g.SetMembershipStore(room.NewMembershipStore(pool, ids))
		g.SetMessageStore(room.NewMessageStore(pool, ids))
		g.SetRecentEventLoader(room.NewRecentEventLoader(pool))
		g.UseSyncFanout()
		g.Init(fakeRoomCtx(roomID.String()))
		return g
	}
	journal := persistence.NewJournal(nil)
	page := func(before id.EventID, limit int) ([]string, id.EventID, bool) {
		t.Helper()
		entries, hasMore, err := journal.Timeline(ctx, pool, roomID, persistence.TimelineParams{Before: before, Limit: limit})
		if err != nil {
			t.Fatalf("Timeline: %v", err)
		}
		got := make([]string, len(entries))
		for i, e := range entries {
			got[i] = e.ID.String()
		}
		if len(entries) == 0 {
			return got, id.EventID{}, hasMore
		}
		return got, entries[len(entries)-1].ID, hasMore
	}
	assertNewestPage := func(g *room.Grain, when string) {
		t.Helper()
		recent := mustRecent(t, g, "1")
		want, _, hasMore := page(id.EventID{}, room.RecentEventLimit)
		if got := eventIDs(recent); !slices.Equal(got, want) || recent.GetHasMore() != hasMore {
			t.Fatalf("%s:\n got %v (has_more=%v)\nwant %v (has_more=%v)", when, got, recent.GetHasMore(), want, hasMore)
		}
	}

	first := activate()
	mustJoin(t, first, "1")
	assertNewestPage(first, "after the first event")
	const messages = 75
	for i := range messages {
		mustPost(t, first, "1", fmt.Sprintf("m%d", i))
		assertNewestPage(first, fmt.Sprintf("after message %d", i))
	}

	second := activate()
	assertNewestPage(second, "after a reactivation")
	mustPost(t, second, "1", "after reactivation")
	assertNewestPage(second, "after a message in the new activation")

	recent := mustRecent(t, second, "1")
	paged := eventIDs(recent)
	next, err := id.ParseEventID(paged[len(paged)-1])
	if err != nil {
		t.Fatalf("ParseEventID: %v", err)
	}
	for hasMore := recent.GetHasMore(); hasMore; {
		var older []string
		older, next, hasMore = page(next, 7)
		paged = append(paged, older...)
	}
	all, _, _ := page(id.EventID{}, 1000)
	if !slices.Equal(paged, all) {
		t.Errorf("paging back from the recent events:\n got %v\nwant %v", paged, all)
	}
	if want := 1 + messages + 1; len(all) != want {
		t.Errorf("timeline has %d events, want %d", len(all), want)
	}
}
