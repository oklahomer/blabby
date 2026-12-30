package app

import (
	"net/http"
	"slices"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/oklahomer/blabby/cmd/client/internal/api"
)

// updateChat handles the chat/backfill message family: timeline history
// pages, live WebSocket frames, and message-send completions. It reports
// handled=false for anything outside the family so Update can probe the
// next one.
func (m Model) updateChat(msg tea.Msg) (Model, tea.Cmd, bool) {
	switch v := msg.(type) {
	case api.RoomEventsLoaded:
		if !m.liveRoomResult(v.Generation) {
			return m, nil, true
		}
		oldActive := m.activeLines()
		if m.histories == nil {
			m.histories = map[string]roomHistory{}
		}
		h := m.histories[v.RoomID]
		prevFetched := h.fetched
		outdated := h.mustContain != 0 && !slices.ContainsFunc(v.Events, func(ev api.TimelineEvent) bool {
			return ev.EventID == h.mustContain
		})
		cursorMoved := v.Before != "" && v.Before != h.next
		h.loading, h.mustContain = false, 0
		if outdated || cursorMoved {
			// The page no longer adjoins the local history, and merging it would
			// hide the events in between.
			m.histories[v.RoomID] = h
			if v.RoomID != m.activeRoomID {
				return m, nil, true
			}
			next, cmd := m.beginBackfill(v.RoomID)
			return next, cmd, true
		}
		h.fetched = true
		// Advance the pagination cursor: an older page (before != "") always
		// adopts the server's next cursor, while a newest-page load seeds it
		// only on the first fetch, so a page that was in flight when the recent
		// events arrived cannot replace their cursor. The cursor is set before the merge so a
		// trim during the merge (the fetched region overflowing the cap)
		// re-heals it to the surviving oldest entry.
		if v.Before != "" || !prevFetched {
			h.next = v.Next
			h.exhausted = v.Next == ""
		}
		m.histories[v.RoomID] = h
		for _, ev := range v.Events {
			m = m.appendTimelineEvent(v.RoomID, ev)
		}
		m = m.reanchor(oldActive)
		return m, nil, true

	case api.RoomEventsLoadFailed:
		if !m.liveRoomResult(v.Generation) {
			return m, nil, true
		}
		if v.HTTPStatus == http.StatusUnauthorized {
			next, cmd := m.handleSessionExpiry()
			return next, cmd, true
		}
		m = m.endHistoryFetch(v.RoomID)
		if v.RoomID == m.activeRoomID {
			m.mainError = api.Humanise(v.Status, v.Message)
		}
		return m, nil, true

	case api.WSFrameReceived:
		if v.Generation != m.sessionGeneration {
			return m, nil, true
		}
		// message, joined, left, and recent_events frames render into their
		// room's scrollback; error sets the inline Main-pane error; ping is
		// delivered but not yet answered (the pong reply is parked with the
		// heartbeat arc). Each decoder fails closed, dropping a frame the
		// server sent malformed or without an event id. A scrolled-up view
		// is re-anchored so an inbound frame does not slide it.
		oldActive := m.activeLines()
		// The user's own joined and left frames, and recent events for a room that is
		// not listed, can stem from another device. They update the room list, but
		// never open a room here.
		var cmd, listCmd tea.Cmd
		switch v.Type {
		case "message":
			if cm, ok := api.DecodeChatMessage(v.Raw); ok {
				m = m.appendChatMessage(cm)
			}
		case "joined", "left":
			if me, ok := api.DecodeMemberEvent(v.Raw); ok {
				// The user's own join, unless recent events already cover it,
				// starts a membership: events from before it may be missing here.
				own := me.User.ID == m.userID
				rejoined := me.Kind == api.MemberJoined && own &&
					!hasEvent(m.messages[me.RoomID], me.EventID)
				if rejoined {
					m = m.forgetRoom(me.RoomID, me.EventID)
				}
				m = m.appendMemberEvent(me)
				if rejoined && me.RoomID == m.activeRoomID {
					m, cmd = m.beginBackfill(me.RoomID)
				}
				if own {
					// Nothing newer than the user's leave arrives unless they are
					// back in the room, so a newer event means a late frame. Events
					// posted from here on are missed, even if the frames of a later
					// join are lost, so the history must be read again then.
					if me.Kind == api.MemberLeft && isNewest(m.messages[me.RoomID], me.EventID) {
						m = m.closeRoom(me.RoomID)
						m = m.forgetRoom(me.RoomID, me.EventID)
					}
					m, listCmd = m.syncRoomList(me.RoomID, me.Kind == api.MemberJoined)
				}
			}
		case "recent_events":
			if re, ok := api.DecodeRecentEvents(v.Raw); ok {
				m = m.mergeRecentEvents(re.RoomID, re.Recent)
				m, listCmd = m.syncRoomList(re.RoomID, true)
			}
		case "error":
			if ef, ok := api.DecodeErrorFrame(v.Raw); ok {
				m.mainError = api.Humanise(ef.Status, ef.Message)
			}
		}
		m = m.reanchor(oldActive)
		return m, tea.Batch(cmd, listCmd), true

	case api.SendMessageSucceeded:
		if m.token == "" || m.conn == nil || v.Generation != m.sessionGeneration {
			return m, nil, true
		}
		// The sent message renders when its echo frame arrives over the
		// WebSocket, not here; the HTTP 200 only clears any prior error.
		m.mainError = ""
		return m, nil, true

	case api.SendMessageFailed:
		if m.token == "" || m.conn == nil || v.Generation != m.sessionGeneration {
			return m, nil, true
		}
		if v.HTTPStatus == http.StatusUnauthorized {
			next, cmd := m.handleSessionExpiry()
			return next, cmd, true
		}
		// Restore the attempted text so the user can retry without retyping —
		// only into the still-empty composer of the room it was sent from, so
		// it never clobbers text typed since nor lands in another room.
		if v.RoomID == m.activeRoomID && strings.TrimSpace(m.composer.Value()) == "" {
			m.composer.SetValue(v.Text)
		}
		m.mainError = api.Humanise(v.Status, v.Message)
		return m, nil, true
	}
	return m, nil, false
}
