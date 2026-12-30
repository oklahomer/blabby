package app

import (
	"slices"
	"sort"

	"github.com/charmbracelet/bubbles/textinput"

	"github.com/oklahomer/blabby/cmd/client/internal/api"
	"github.com/oklahomer/blabby/cmd/client/internal/chrome"
	"github.com/oklahomer/blabby/cmd/client/internal/panes/mainview"
	"github.com/oklahomer/blabby/cmd/client/internal/timeline"
)

// roomHistory tracks a room's backfill pagination. next is the `before`
// cursor for the next older page; exhausted is set once the server reports
// no more history. fetched records that the room's newest events are here,
// from its recent events or a newest-page load, so opening the room needs no
// request. loading is the single-flight latch admitting one in-flight fetch
// per room. mustContain is the user's own join or leave that arrived during that
// fetch, or zero: a page without that event was read before it and must not be merged.
type roomHistory struct {
	fetched     bool
	loading     bool
	mustContain timeline.EventID
	next        string
	exhausted   bool
}

const (
	// eventBucketCap bounds the per-room scrollback in memory. Once a
	// bucket exceeds it, the oldest entries are dropped from the front so
	// the newest are always retained; the trimmed region can be re-fetched
	// by scrolling up, since history backfill re-reads the server timeline.
	eventBucketCap = 1000

	// minComposerWidth floors the composer width so the cursor and a
	// few characters always render even on a very narrow terminal.
	minComposerWidth = 10

	// composerCharLimit is a loose client-side guard on composer
	// length. The server's 4 KiB text cap is authoritative; this just
	// stops a runaway paste from growing the field without bound.
	composerCharLimit = 4096
)

// newComposer builds the Main-pane message input. The component mirrors
// the login/search modals' textinput usage so focus, blur, and
// enter-submit behave consistently across the client.
func newComposer(width int) textinput.Model {
	ti := textinput.New()
	ti.Placeholder = "type a message…"
	ti.CharLimit = composerCharLimit
	ti.Width = width
	ti.Prompt = "> "
	return ti
}

// appendChatMessage inserts a decoded inbound message into its room's
// bucket, ordered and deduped by event id. The sender name is resolved
// here and the user's own messages are flagged Self; mainview owns how
// Self is styled and never sees the raw user code logic.
func (m Model) appendChatMessage(cm api.ChatMessageReceived) Model {
	// Show the human-readable name, falling back to the raw code only if the
	// server sent no name (a directory miss). The user's own messages are
	// flagged Self so mainview can mute them — the name is still shown, just
	// dimmed, so other members stand out.
	sender := cm.Sender.Name
	if sender == "" {
		sender = cm.Sender.ID
	}
	return m.appendEvent(cm.RoomID, mainview.Message{
		ID:     cm.EventID,
		Kind:   mainview.KindChat,
		Sender: sender,
		Text:   cm.Text,
		At:     cm.At,
		Self:   cm.Sender.ID == m.userID,
	})
}

// appendMemberEvent inserts a decoded membership frame as a system line in
// its room's bucket, ordered and deduped by event id like a chat message.
func (m Model) appendMemberEvent(me api.MemberEventReceived) Model {
	name := me.User.Name
	if name == "" {
		name = me.User.ID
	}
	kind := mainview.KindJoined
	if me.Kind == api.MemberLeft {
		kind = mainview.KindLeft
	}
	return m.appendEvent(me.RoomID, mainview.Message{
		ID:     me.EventID,
		Kind:   kind,
		Sender: name,
		At:     me.At,
	})
}

// appendTimelineEvent inserts one backfilled history entry into its room's
// bucket, mapping the timeline kind to the render kind. It shares the
// ordering, dedup, and trim-heal path with the live frames, so a
// backfilled event that also arrived live is inserted once.
func (m Model) appendTimelineEvent(roomID string, te api.TimelineEvent) Model {
	name := te.Person.Name
	if name == "" {
		name = te.Person.ID
	}
	kind := mainview.KindChat
	switch te.Kind {
	case api.TimelineJoined:
		kind = mainview.KindJoined
	case api.TimelineLeft:
		kind = mainview.KindLeft
	}
	return m.appendEvent(roomID, mainview.Message{
		ID:     te.EventID,
		Kind:   kind,
		Sender: name,
		Text:   te.Text,
		At:     te.At,
		Self:   te.Person.ID == m.userID,
	})
}

// mergeRecentEvents applies a room's recent events, which arrive over the WebSocket
// when the connection starts and when the user joins the room from any device. The
// server sends them again whenever the connection registers again: after a failure
// that may have lost live frames, and regularly while the user is idle. A repeat that does not meet the local history leaves a
// gap of unknown size, so the older local events are dropped and scrolling up
// fetches them again from the new cursor.
func (m Model) mergeRecentEvents(roomID string, recent api.RecentEvents) Model {
	if m.histories == nil {
		m.histories = map[string]roomHistory{}
	}
	h := m.histories[roomID]
	switch {
	case recent.Next == 0:
		// The recent events are the whole timeline.
		h.next, h.exhausted = "", true
	case !h.fetched || !hasEvent(m.messages[roomID], recent.Next):
		m = m.dropEventsBefore(roomID, recent.Next)
		h.next, h.exhausted = recent.Next.String(), false
	}
	h.fetched = true
	m.histories[roomID] = h
	for _, ev := range recent.Events {
		m = m.appendTimelineEvent(roomID, ev)
	}
	return m
}

// dropEventsBefore removes the events older than oldest from a room's bucket. It
// builds a new slice, for the reason given on insertOrdered.
func (m Model) dropEventsBefore(roomID string, oldest timeline.EventID) Model {
	bucket := m.messages[roomID]
	if len(bucket) == 0 {
		return m
	}
	m.messages[roomID] = slices.Clone(bucket[searchEvent(bucket, oldest):])
	return m
}

// forgetRoom drops a room's events and pagination because the user left it or joined it
// again with the event eventID, so its newest page is fetched when it is opened again.
// A request in flight keeps its latch, but its page counts only if it contains that
// event: an earlier page can predate events that this connection never received.
func (m Model) forgetRoom(roomID string, eventID timeline.EventID) Model {
	delete(m.messages, roomID)
	if h, ok := m.histories[roomID]; ok {
		forgotten := roomHistory{loading: h.loading}
		if h.loading {
			forgotten.mustContain = eventID
		}
		m.histories[roomID] = forgotten
	}
	return m
}

// searchEvent returns the index of the first event in bucket whose id is not
// smaller than eventID.
func searchEvent(bucket []mainview.Message, eventID timeline.EventID) int {
	return sort.Search(len(bucket), func(i int) bool {
		return bucket[i].ID >= eventID
	})
}

func hasEvent(bucket []mainview.Message, eventID timeline.EventID) bool {
	idx := searchEvent(bucket, eventID)
	return idx < len(bucket) && bucket[idx].ID == eventID
}

// isNewest reports whether eventID belongs to the last event in bucket.
func isNewest(bucket []mainview.Message, eventID timeline.EventID) bool {
	return len(bucket) > 0 && bucket[len(bucket)-1].ID == eventID
}

// appendEvent is the single insertion point every live frame and every
// backfilled entry flows through: it inserts msg into roomID's bucket,
// ordered and deduped by event id. When the insert overflows the in-memory
// cap and trims the oldest entries, it heals the room's backfill cursor so
// scrolling up re-fetches the trimmed region instead of skipping it.
func (m Model) appendEvent(roomID string, msg mainview.Message) Model {
	if m.messages == nil {
		m.messages = map[string][]mainview.Message{}
	}
	next, _, trimmed := insertOrdered(m.messages[roomID], msg, eventBucketCap)
	m.messages[roomID] = next
	if trimmed > 0 {
		m = m.healTrimmedHistory(roomID, next)
	}
	return m
}

// healTrimmedHistory resets a room's backfill cursor after the in-memory
// bucket dropped its oldest entries, so a scroll-up re-fetches the trimmed
// region rather than skipping past it. The new cursor is the id of the
// bucket's current oldest entry.
func (m Model) healTrimmedHistory(roomID string, bucket []mainview.Message) Model {
	if len(bucket) == 0 {
		return m
	}
	if m.histories == nil {
		m.histories = map[string]roomHistory{}
	}
	h := m.histories[roomID]
	h.fetched = true
	h.next = bucket[0].ID.String()
	h.exhausted = false
	m.histories[roomID] = h
	return m
}

// insertOrdered returns a new slice with msg inserted into bucket by
// ascending event id, together with whether it was inserted (false when
// the id was already present — a duplicate, e.g. a live frame that also
// arrived via backfill) and how many oldest entries were trimmed to
// respect cap. The bucket is never mutated in place: on insertion a fresh
// backing array is allocated so a value-copied Model cannot alias
// another's scrollback; a duplicate returns the original slice unchanged.
func insertOrdered(bucket []mainview.Message, msg mainview.Message, cap int) (next []mainview.Message, inserted bool, trimmed int) {
	idx := searchEvent(bucket, msg.ID)
	if idx < len(bucket) && bucket[idx].ID == msg.ID {
		return bucket, false, 0
	}
	next = make([]mainview.Message, 0, len(bucket)+1)
	next = append(next, bucket[:idx]...)
	next = append(next, msg)
	next = append(next, bucket[idx:]...)
	if len(next) > cap {
		trimmed = len(next) - cap
		next = next[trimmed:]
	}
	return next, true, trimmed
}

// mainInnerDims returns the Main pane's inner content width and height
// for the current terminal size, or (0, 0) when the terminal is too
// small to lay out (the chrome paints a resize prompt in that case and
// the Main pane string is unused).
func mainInnerDims(termWidth, termHeight int) (width, height int) {
	layout, err := chrome.Compute(termWidth, termHeight)
	if err != nil {
		return 0, 0
	}
	return layout.MiddleInnerWidth(), layout.InnerHeight()
}

// composerWidth derives the textinput width from the Main pane's inner
// width, leaving a little room for the cursor and floored so the field
// is always usable.
func composerWidth(termWidth, termHeight int) int {
	w, _ := mainInnerDims(termWidth, termHeight)
	w -= 2
	if w < minComposerWidth {
		w = minComposerWidth
	}
	return w
}
