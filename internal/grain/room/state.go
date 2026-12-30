package room

import (
	"cmp"
	"slices"

	"github.com/oklahomer/blabby/internal/domain"
	"github.com/oklahomer/blabby/internal/id"
	"github.com/oklahomer/blabby/internal/persistence"
)

// roomState holds a single Room grain's in-memory state. It is mutated
// directly: the actor model's single-threaded guarantee makes the grain the
// sole writer, so copy-on-write ceremony would add allocation without adding
// safety.
type roomState struct {
	// ref is the room's reference metadata, hydrated from the source of truth on
	// activation. refLoaded reports whether hydration succeeded for an active
	// room; until it does, the grain is invalid and every command is rejected.
	ref       domain.RoomRef
	refLoaded bool
	// members caches each member's denormalized UserRef (id + public code +
	// display name), keyed by id. The Room owns this cache so fan-out can label
	// events locally — never a synchronous lookup back to the User grain.
	members map[id.UserID]domain.UserRef
	// recent is the newest part of the room's timeline, or nil until a reader loads
	// it. A room without events has a non-nil value without entries.
	recent *RecentEvents
}

// newRoomState builds an empty roomState. The caller (the Grain) is responsible
// for invoking this from Init.
func newRoomState() roomState {
	return roomState{members: map[id.UserID]domain.UserRef{}}
}

// loadRoom caches the activated reference metadata and marks the grain loaded.
func (s *roomState) loadRoom(ref domain.RoomRef) {
	s.ref = ref
	s.refLoaded = true
}

// isLoaded reports whether the grain hydrated an active room on activation. A
// command on an unloaded grain (absent or archived room) is rejected.
func (s *roomState) isLoaded() bool {
	return s.refLoaded
}

// roomRef returns the cached reference metadata. It is only meaningful once
// isLoaded reports true; callers guard on that before reading it.
func (s *roomState) roomRef() domain.RoomRef {
	return s.ref
}

// addMember records ref as a new member, keyed by its id. Returns false if the
// user was already a member; in that case the cache is unchanged (use
// refreshMember to update an existing member's name).
func (s *roomState) addMember(ref domain.UserRef) bool {
	if _, ok := s.members[ref.ID()]; ok {
		return false
	}
	s.members[ref.ID()] = ref
	return true
}

// refreshMember updates an existing member's cached UserRef (e.g. a newer
// display name carried on a message). It is a no-op if the user is not a
// member, so it never resurrects a removed one.
func (s *roomState) refreshMember(ref domain.UserRef) {
	if _, ok := s.members[ref.ID()]; ok {
		s.members[ref.ID()] = ref
	}
}

// memberRef returns the cached UserRef for userID and whether the user is
// currently a member.
func (s *roomState) memberRef(userID id.UserID) (domain.UserRef, bool) {
	ref, ok := s.members[userID]
	return ref, ok
}

// removeMember erases userID from the member set. Returns false if the user
// was not a member; in that case the state is unchanged.
func (s *roomState) removeMember(userID id.UserID) bool {
	if _, ok := s.members[userID]; !ok {
		return false
	}
	delete(s.members, userID)
	return true
}

// isMember reports whether userID is currently a member of the room.
func (s *roomState) isMember(userID id.UserID) bool {
	_, ok := s.members[userID]
	return ok
}

// needsRecentLoad reports whether a reader must load the recent events first.
func (s *roomState) needsRecentLoad() bool { return s.recent == nil }

// setRecent installs a complete window read from the timeline.
func (s *roomState) setRecent(recent RecentEvents) { s.recent = &recent }

// addRecent adds a committed event to the recent events. Before they are loaded it
// does nothing, because the load reads the event from the timeline. An entry
// without a timestamp has no durable event behind it (no store wired) and is skipped.
func (s *roomState) addRecent(entry persistence.TimelineEntry) {
	if s.needsRecentLoad() || entry.OccurredAt.IsZero() {
		return
	}
	s.recent.add(entry)
}

// invalidateRecent drops the recent events after a failed write, whose event may be
// durable all the same. The next reader loads them again.
func (s *roomState) invalidateRecent() { s.recent = nil }

// memberIDs returns a freshly allocated, lexicographically sorted snapshot
// of the current member set. Sorting yields deterministic fan-out order in
// tests and across nodes; allocating prevents iteration-during-mutation
// bugs when a fan-out loop also mutates the member set.
func (s *roomState) memberIDs() []id.UserID {
	out := make([]id.UserID, 0, len(s.members))
	for userID := range s.members {
		out = append(out, userID)
	}
	slices.SortFunc(out, func(a, b id.UserID) int { return cmp.Compare(a.Int64(), b.Int64()) })
	return out
}
