package room_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	commonpb "github.com/oklahomer/blabby/gen/common"
	roompb "github.com/oklahomer/blabby/gen/room"
	"github.com/oklahomer/blabby/internal/domain"
	"github.com/oklahomer/blabby/internal/grain/room"
	"github.com/oklahomer/blabby/internal/id"
	"github.com/oklahomer/blabby/internal/persistence"
	"github.com/oklahomer/blabby/internal/roomevents"
	graintest "github.com/oklahomer/blabby/internal/testutil/grain"
)

// fakeJournal is an in-memory room timeline behind all three durable ports of the
// Room grain, so a test can compare the grain's recent events with the timeline
// they are derived from.
type fakeJournal struct {
	fakeMembershipStore
	entries []persistence.TimelineEntry
	users   map[id.UserID]domain.UserRef
	// ids queues the event ids to assign; when it is empty, ids count up.
	ids    []int64
	lastID int64
	// commitErr is returned after the event is stored, as when the connection
	// drops while a commit is acknowledged.
	commitErr error
	loadErr   error
	loads     int
}

func (f *fakeJournal) append(kind persistence.TimelineEntryKind, who domain.UserRef, text string) (id.EventID, time.Time, error) {
	raw := f.lastID + 1
	if len(f.ids) > 0 {
		raw, f.ids = f.ids[0], f.ids[1:]
	}
	f.lastID = max(f.lastID, raw)
	eventID, err := id.NewEventID(raw)
	if err != nil {
		return id.EventID{}, time.Time{}, err
	}
	at := time.UnixMilli(1_700_000_000_000 + raw)
	f.entries = append(f.entries, persistence.TimelineEntry{
		ID: eventID, Kind: kind, Text: text, OccurredAt: at,
		User: persistence.TimelineUser{Code: who.PublicCode(), Name: who.Name()},
	})
	return eventID, at, f.commitErr
}

func (f *fakeJournal) RecordJoin(_ context.Context, _ id.RoomID, actor domain.UserRef) (room.MembershipEvent, error) {
	if f.users == nil {
		f.users = map[id.UserID]domain.UserRef{}
	}
	f.users[actor.ID()] = actor
	eventID, at, err := f.append(persistence.EntryMemberJoined, actor, "")
	if err != nil {
		return room.MembershipEvent{}, err
	}
	return room.MembershipEvent{ID: eventID, OccurredAt: at}, nil
}

func (f *fakeJournal) RecordLeave(_ context.Context, _ id.RoomID, actor domain.UserRef) (room.MembershipEvent, error) {
	if f.leaveErr != nil {
		return room.MembershipEvent{}, f.leaveErr
	}
	eventID, at, err := f.append(persistence.EntryMemberLeft, actor, "")
	if err != nil {
		return room.MembershipEvent{}, err
	}
	return room.MembershipEvent{ID: eventID, OccurredAt: at}, nil
}

func (f *fakeJournal) RecordMessage(_ context.Context, _ id.RoomID, author id.UserID, text string) (room.MessageEvent, error) {
	eventID, at, err := f.append(persistence.EntryMessage, f.users[author], text)
	if err != nil {
		return room.MessageEvent{}, err
	}
	return room.MessageEvent{ID: eventID, OccurredAt: at}, nil
}

func (f *fakeJournal) LoadRecentEvents(_ context.Context, _ id.RoomID, limit int) (room.RecentEvents, error) {
	f.loads++
	if f.loadErr != nil {
		return room.RecentEvents{}, f.loadErr
	}
	entries := slices.Clone(f.entries)
	slices.SortFunc(entries, func(a, b persistence.TimelineEntry) int { return int(b.ID.Int64() - a.ID.Int64()) })
	if len(entries) > limit {
		return room.RecentEvents{Entries: entries[:limit], HasMore: true}, nil
	}
	return room.RecentEvents{Entries: entries}, nil
}

// newJournalGrain activates a grain whose durable ports are all backed by journal.
func newJournalGrain(t *testing.T, journal *fakeJournal) *room.Grain {
	t.Helper()
	g := &room.Grain{}
	g.SetNotifier(&fakeNotifier{})
	g.SetLoader(seededLoader(activeRoomRef(t, testRoomID)))
	g.SetMembershipStore(journal)
	g.SetMessageStore(journal)
	g.SetRecentEventLoader(journal)
	g.UseSyncFanout()
	g.Init(fakeRoomCtx(testRoomID))
	return g
}

func mustPost(t *testing.T, g *room.Grain, userID, text string) {
	t.Helper()
	resp, err := g.PostMessage(graintest.NewPostMessageRequest(userID, text), fakeRoomCtx(testRoomID))
	if err != nil || resp.GetError() != nil {
		t.Fatalf("PostMessage(%q): err=%v resp_error=%+v", text, err, resp.GetError())
	}
}

func getRecent(t *testing.T, g *room.Grain, userID string) *roompb.GetRecentEventsResponse {
	t.Helper()
	resp, err := g.GetRecentEvents(&roompb.GetRecentEventsRequest{UserId: userID}, fakeRoomCtx(testRoomID))
	if err != nil {
		t.Fatalf("GetRecentEvents: %v", err)
	}
	return resp
}

func mustRecent(t *testing.T, g *room.Grain, userID string) *commonpb.RecentRoomEvents {
	t.Helper()
	resp := getRecent(t, g, userID)
	if resp.GetError() != nil {
		t.Fatalf("GetRecentEvents: %+v", resp.GetError())
	}
	if resp.GetRecent() == nil {
		t.Fatal("GetRecentEvents: recent is unset on success")
	}
	return resp.GetRecent()
}

func eventIDs(recent *commonpb.RecentRoomEvents) []string {
	ids := make([]string, len(recent.GetEvents()))
	for i, e := range recent.GetEvents() {
		ids[i] = e.GetEventId()
	}
	return ids
}

// assertMatchesTimeline checks the grain's recent events against the newest events
// of the timeline itself.
func assertMatchesTimeline(t *testing.T, g *room.Grain, journal *fakeJournal, userID string) {
	t.Helper()
	recent := mustRecent(t, g, userID)
	want, err := journal.LoadRecentEvents(context.Background(), id.RoomID{}, room.RecentEventLimit)
	if err != nil {
		t.Fatalf("read the timeline: %v", err)
	}
	wantIDs := make([]string, len(want.Entries))
	for i, e := range want.Entries {
		wantIDs[i] = e.ID.String()
	}
	if got := eventIDs(recent); !slices.Equal(got, wantIDs) {
		t.Errorf("recent event ids:\n got %v\nwant %v", got, wantIDs)
	}
	if recent.GetHasMore() != want.HasMore {
		t.Errorf("has_more = %v, want %v", recent.GetHasMore(), want.HasMore)
	}
}

func TestGrain_GetRecentEvents_CarriesMessagesAndMembershipChanges(t *testing.T) {
	g := newJournalGrain(t, &fakeJournal{})
	mustJoin(t, g, "1")
	mustRecent(t, g, "1") // load the window, so that later events are added to it
	mustJoin(t, g, "2")
	mustPost(t, g, "2", "hello")
	if resp, err := g.Leave(&roompb.LeaveRequest{UserId: "2"}, fakeRoomCtx(testRoomID)); err != nil || resp.GetError() != nil {
		t.Fatalf("Leave: err=%v resp_error=%+v", err, resp.GetError())
	}

	recent := mustRecent(t, g, "1")

	type event struct {
		id, code, name, text string
		kind                 commonpb.TimelineEvent_Kind
		at                   int64
	}
	var got []event
	for _, e := range recent.GetEvents() {
		got = append(got, event{
			id: e.GetEventId(), code: e.GetPublicCode(), name: e.GetDisplayName(), text: e.GetText(),
			kind: e.GetKind(), at: e.GetTimestamp().AsTime().UnixMilli(),
		})
	}
	one, two := graintest.BarePublicCodeFor("1"), graintest.BarePublicCodeFor("2")
	want := []event{
		{"4", two, "2", "", commonpb.TimelineEvent_KIND_MEMBER_LEFT, 1_700_000_000_004},
		{"3", two, "2", "hello", commonpb.TimelineEvent_KIND_MESSAGE, 1_700_000_000_003},
		{"2", two, "2", "", commonpb.TimelineEvent_KIND_MEMBER_JOINED, 1_700_000_000_002},
		{"1", one, "1", "", commonpb.TimelineEvent_KIND_MEMBER_JOINED, 1_700_000_000_001},
	}
	if !slices.Equal(got, want) {
		t.Errorf("recent events:\n got %+v\nwant %+v", got, want)
	}
	if recent.GetHasMore() {
		t.Error("has_more = true for a complete timeline, want false")
	}
}

func TestGrain_GetRecentEvents_EvictsOneOldestPerNewEvent(t *testing.T) {
	journal := &fakeJournal{}
	g := newJournalGrain(t, journal)
	mustJoin(t, g, "1")
	mustRecent(t, g, "1") // load the window, so that later events are added to it
	for i := 1; i < room.RecentEventLimit; i++ {
		mustPost(t, g, "1", fmt.Sprintf("m%d", i))
	}

	full := mustRecent(t, g, "1")
	if len(full.GetEvents()) != room.RecentEventLimit || full.GetHasMore() {
		t.Fatalf("at the limit: %d events, has_more=%v; want %d and false", len(full.GetEvents()), full.GetHasMore(), room.RecentEventLimit)
	}

	mustPost(t, g, "1", "one more")

	after := mustRecent(t, g, "1")
	if want := append([]string{"31"}, eventIDs(full)[:room.RecentEventLimit-1]...); !slices.Equal(eventIDs(after), want) {
		t.Errorf("after one more event:\n got %v\nwant %v", eventIDs(after), want)
	}
	if !after.GetHasMore() {
		t.Error("has_more = false after an eviction, want true")
	}
	if journal.loads != 1 {
		t.Errorf("timeline reads = %d, want 1 (the first read only)", journal.loads)
	}
}

func TestGrain_GetRecentEvents_ReactivationMatchesTimeline(t *testing.T) {
	journal := &fakeJournal{}
	first := newJournalGrain(t, journal)
	mustJoin(t, first, "1")
	mustRecent(t, first, "1") // load the window, so that later events are added to it
	for i := range 40 {
		mustPost(t, first, "1", fmt.Sprintf("m%d", i))
	}
	assertMatchesTimeline(t, first, journal, "1")

	journal.loaded = []domain.UserRef{journal.users[mustUserID(t, "1")]}
	second := newJournalGrain(t, journal)
	assertMatchesTimeline(t, second, journal, "1")

	mustPost(t, second, "1", "after reactivation")
	assertMatchesTimeline(t, second, journal, "1")
}

func TestGrain_GetRecentEvents_OrdersByEventIDNotArrival(t *testing.T) {
	ids := []int64{100}
	for i := range int64(room.RecentEventLimit + 5) {
		// Every second id is lower than the one before it, as when a node with a
		// slow clock takes over.
		ids = append(ids, 200+10*i, 195+10*i)
	}
	ids = append(ids, 50) // older than the whole window
	journal := &fakeJournal{ids: slices.Clone(ids)}
	g := newJournalGrain(t, journal)
	mustJoin(t, g, "1")
	for range ids[1:] {
		mustPost(t, g, "1", "m")
		assertMatchesTimeline(t, g, journal, "1")
	}
}

func TestGrain_GetRecentEvents_EmptyRoomIsNotAnError(t *testing.T) {
	journal := &fakeJournal{}
	journal.loaded = []domain.UserRef{userRefFor(t, "1", "Alice")}
	g := newJournalGrain(t, journal)

	recent := mustRecent(t, g, "1")
	if len(recent.GetEvents()) != 0 || recent.GetHasMore() {
		t.Errorf("recent = %+v, want no events and has_more=false", recent)
	}
}

func TestGrain_GetRecentEvents_Rejections(t *testing.T) {
	g := newJournalGrain(t, &fakeJournal{})
	mustJoin(t, g, "1")
	mustPost(t, g, "1", "members only")

	unloaded := &room.Grain{}
	unloaded.SetLoader(seededLoader())
	unloaded.Init(fakeRoomCtx(testRoomID))

	tests := []struct {
		name       string
		grain      *room.Grain
		userID     string
		wantCode   int32
		wantStatus string
	}{
		{"non-member", g, "2", 2001, "ROOM_NOT_MEMBER"},
		{"malformed user id", g, "", 4001, "INVALID_REQUEST"},
		{"unknown room", unloaded, "1", 2003, "ROOM_NOT_FOUND"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := getRecent(t, tt.grain, tt.userID)
			assertErrResponse(t, resp.GetError(), tt.wantCode, tt.wantStatus)
			if resp.GetRecent() != nil {
				t.Errorf("recent = %+v on a rejection, want unset", resp.GetRecent())
			}
		})
	}
}

func TestGrain_GetRecentEvents_ReloadsAfterWriteError(t *testing.T) {
	writes := map[string]func(*room.Grain) error{
		"message": func(g *room.Grain) error {
			_, err := g.PostMessage(graintest.NewPostMessageRequest("1", "lost ack"), fakeRoomCtx(testRoomID))
			return err
		},
		"join": func(g *room.Grain) error {
			_, err := g.Join(graintest.NewJoinRequest("3"), fakeRoomCtx(testRoomID))
			return err
		},
		"leave": func(g *room.Grain) error {
			_, err := g.Leave(&roompb.LeaveRequest{UserId: "2"}, fakeRoomCtx(testRoomID))
			return err
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			journal := &fakeJournal{}
			g := newJournalGrain(t, journal)
			mustJoin(t, g, "1")
			mustJoin(t, g, "2")
			mustRecent(t, g, "1") // load the window that the failed write must invalidate

			journal.commitErr = errFake("connection reset")
			if err := write(g); err != nil {
				t.Fatalf("write: %v", err)
			}
			journal.commitErr = nil
			mustPost(t, g, "1", "next")

			journal.loadErr = errFake("db unreachable")
			resp := getRecent(t, g, "1")
			assertErrResponse(t, resp.GetError(), 5001, "INTERNAL_ERROR")
			if resp.GetRecent() != nil {
				t.Errorf("recent = %+v after a failed reload, want unset", resp.GetRecent())
			}

			journal.loadErr = nil
			assertMatchesTimeline(t, g, journal, "1")
			loads := journal.loads
			mustRecent(t, g, "1")
			if journal.loads != loads {
				t.Error("a second read reloaded the timeline, want the recovered window")
			}
		})
	}
}

func TestGrain_GetRecentEvents_OwnerRefusalKeepsWindow(t *testing.T) {
	journal := &fakeJournal{}
	g := newJournalGrain(t, journal)
	mustJoin(t, g, "1")
	mustRecent(t, g, "1") // load the window that the refusal must keep
	journal.leaveErr = fmt.Errorf("leave: %w", persistence.ErrOwnerCannotLeave)
	if _, err := g.Leave(&roompb.LeaveRequest{UserId: "1"}, fakeRoomCtx(testRoomID)); err != nil {
		t.Fatalf("Leave: %v", err)
	}

	mustRecent(t, g, "1")
	if journal.loads != 1 {
		t.Errorf("timeline reads = %d, want 1 (a refused leave writes nothing)", journal.loads)
	}
}

// TestGrain_GetRecentEvents_WorstCaseFitsClientReadLimit fills the window with the
// largest messages the domain accepts, of a character that JSON escapes to six
// bytes. The bundled client reads at most 1 MiB per frame or response.
func TestGrain_GetRecentEvents_WorstCaseFitsClientReadLimit(t *testing.T) {
	g := newJournalGrain(t, &fakeJournal{})
	name := strings.Repeat("<", 256)
	if resp, err := g.Join(graintest.NewJoinRequestNamed("1", name), fakeRoomCtx(testRoomID)); err != nil || resp.GetError() != nil {
		t.Fatalf("Join: err=%v resp_error=%+v", err, resp.GetError())
	}
	for range room.RecentEventLimit + 1 {
		req := graintest.NewPostMessageRequestNamed("1", name, strings.Repeat("<", domain.MaxMessageTextBytes))
		if resp, err := g.PostMessage(req, fakeRoomCtx(testRoomID)); err != nil || resp.GetError() != nil {
			t.Fatalf("PostMessage: err=%v resp_error=%+v", err, resp.GetError())
		}
	}

	page, err := roomevents.FromProto(mustRecent(t, g, "1"))
	if err != nil {
		t.Fatalf("FromProto: %v", err)
	}
	data, err := json.Marshal(page)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	const envelope = 1 << 10 // the frame or response fields around the page
	if got := len(data) + envelope; got >= 1<<20 {
		t.Errorf("worst-case recent events take %d bytes, want less than 1 MiB", got)
	}
}

// TestGrain_GetRecentEvents_LoadFailureLeavesRoomUsable covers a timeline that cannot
// be read from the start: only the recent events are unavailable, and the first
// successful read contains the events committed before it.
func TestGrain_GetRecentEvents_LoadFailureLeavesRoomUsable(t *testing.T) {
	journal := &fakeJournal{loadErr: errFake("db unreachable")}
	g := newJournalGrain(t, journal)
	mustJoin(t, g, "1")
	mustPost(t, g, "1", "hello")
	if journal.loads != 0 {
		t.Errorf("timeline reads = %d before the first request for recent events, want 0", journal.loads)
	}

	resp := getRecent(t, g, "1")
	assertErrResponse(t, resp.GetError(), 5001, "INTERNAL_ERROR")

	journal.loadErr = nil
	assertMatchesTimeline(t, g, journal, "1")
}
