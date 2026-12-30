package app

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/oklahomer/blabby/cmd/client/internal/api"
)

// roomListHarness runs a Model against a server that counts the requests for the room
// list and for room histories.
// Results are fed back by hand, so a test decides what arrives while a request is in
// flight.
type roomListHarness struct {
	t               *testing.T
	m               Model
	requests        atomic.Int32
	historyRequests atomic.Int32
}

func newRoomListHarness(t *testing.T, joined ...string) *roomListHarness {
	t.Helper()
	h := &roomListHarness{t: t, m: chatReadyModel(t)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/rooms/joined":
			h.requests.Add(1)
		case strings.HasSuffix(r.URL.Path, "/events"):
			h.historyRequests.Add(1)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	server, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	h.m.server, h.m.httpClient = server, srv.Client()
	h.m.activeRoomID = ""
	h.m.roomsState.JoinedIDs = joined
	return h
}

// send applies msg and issues the requests it dispatches, dropping their results.
func (h *roomListHarness) send(msg tea.Msg) {
	h.t.Helper()
	next, cmd := h.m.Update(msg)
	h.m = next.(Model)
	runCmd(cmd)
}

func runCmd(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	if batch, ok := cmd().(tea.BatchMsg); ok {
		for _, c := range batch {
			runCmd(c)
		}
	}
}

func ownFrame(kind, room string, id int64) api.WSFrameReceived {
	return api.WSFrameReceived{Type: kind, Raw: memberFrameJSON(kind, room, "u-rina-1", "me", id, 1), Generation: 1}
}
