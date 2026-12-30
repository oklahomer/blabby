package app

import (
	"slices"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/oklahomer/blabby/cmd/client/internal/api"
)

// roomListLoad tracks the request for the joined-room list. At most one is in
// flight. expected records the membership changes learned meanwhile, as room ID to
// joined, because the server may have built its answer before them.
type roomListLoad struct {
	inFlight bool
	expected map[string]bool
}

// contradictedBy reports whether ids lacks a change learned during the request.
func (l roomListLoad) contradictedBy(ids []string) bool {
	for roomID, joined := range l.expected {
		if slices.Contains(ids, roomID) != joined {
			return true
		}
	}
	return false
}

// loadRoomList requests the joined-room list unless a request is in flight. Every
// request for the list goes through here.
func (m Model) loadRoomList() (Model, tea.Cmd) {
	if m.roomList.inFlight {
		return m, nil
	}
	m.roomList = roomListLoad{inFlight: true}
	return m, api.LoadJoinedRoomsCmd(m.httpClient, m.server.String(), m.token, m.sessionGeneration, api.DefaultRoomCallTimeout)
}

// syncRoomList brings the list in line with a membership change, which can come from
// any of the user's devices. It requests the list only if the local one does not show
// the change yet. During a request it records the change instead, and the arriving
// list decides whether one more request is needed.
func (m Model) syncRoomList(roomID string, joined bool) (Model, tea.Cmd) {
	if m.roomList.inFlight {
		expected := map[string]bool{roomID: joined}
		for id, j := range m.roomList.expected {
			if id != roomID {
				expected[id] = j
			}
		}
		m.roomList.expected = expected
		return m, nil
	}
	if m.roomsState.LoadError == "" && slices.Contains(m.roomsState.JoinedIDs, roomID) == joined {
		return m, nil
	}
	return m.loadRoomList()
}

// closeRoom returns the Main pane to its no-room placeholder if roomID is open.
func (m Model) closeRoom(roomID string) Model {
	if m.activeRoomID != roomID {
		return m
	}
	m.activeRoomID = ""
	m.mainviewState.RoomLabel = ""
	m.mainError = ""
	m.composer.Blur()
	return m
}
