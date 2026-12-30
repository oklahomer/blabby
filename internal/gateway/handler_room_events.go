package gateway

import (
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/oklahomer/blabby/internal/domain"
	"github.com/oklahomer/blabby/internal/id"
	"github.com/oklahomer/blabby/internal/roomevents"
)

// endpointRoomEvents doubles as the mux pattern and the structured-log
// endpoint field, like every room endpoint label.
const endpointRoomEvents = "GET /rooms/{id}/events"

// Bounds for the GET /rooms/{id}/events `limit` query parameter.
const (
	roomEventsDefaultLimit = 50
	roomEventsMaxLimit     = 200
)

// roomEventsParams is the parsed form of GET /rooms/{id}/events' query
// parameters. The zero values of query and before mean "no message-text
// filter" and "newest page".
type roomEventsParams struct {
	query  domain.MessageQuery
	before id.EventID
	limit  int
}

// parseRoomEventsQuery parses and validates the q / before / limit query
// parameters. A blank q or before is treated as absent; limit defaults to
// roomEventsDefaultLimit and is rejected outside [1, roomEventsMaxLimit].
func parseRoomEventsQuery(r *http.Request) (roomEventsParams, *requestError) {
	params := roomEventsParams{limit: roomEventsDefaultLimit}
	values := r.URL.Query()

	if raw := strings.TrimSpace(values.Get("q")); raw != "" {
		query, err := domain.NewMessageQuery(raw)
		if err != nil {
			return roomEventsParams{}, &requestError{
				reason: "invalid_query",
				detail: ErrInvalidRequest("q must be 1-256 bytes of valid UTF-8"),
			}
		}
		params.query = query
	}
	if raw := strings.TrimSpace(values.Get("before")); raw != "" {
		before, err := id.ParseEventID(raw)
		if err != nil {
			return roomEventsParams{}, &requestError{
				reason: "invalid_before",
				detail: ErrInvalidRequest("before is not a valid event id"),
			}
		}
		params.before = before
	}
	if raw := values.Get("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > roomEventsMaxLimit {
			return roomEventsParams{}, &requestError{
				reason: "invalid_limit",
				detail: ErrInvalidRequest(fmt.Sprintf("limit must be an integer between 1 and %d", roomEventsMaxLimit)),
			}
		}
		params.limit = limit
	}
	return params, nil
}

// handleRoomEvents returns one newest-first page of the room's timeline —
// messages and membership events interleaved — to a current member. The page
// is narrowed by `q` (full-text over message text; every whitespace-separated
// term must match, literally) and continued with `before`/`limit` keyset
// pagination; the response's `next` cursor is null once the history is
// exhausted.
func (g *Gateway) handleRoomEvents(w http.ResponseWriter, r *http.Request) {
	userID, ok := authenticatedUserID(w, r, endpointRoomEvents)
	if !ok {
		return
	}
	roomID, ok := g.requireRoomID(w, r, endpointRoomEvents, userID)
	if !ok {
		return
	}
	params, perr := parseRoomEventsQuery(r)
	if perr != nil {
		slog.Warn("gateway.room.rejected",
			"endpoint", endpointRoomEvents, "method", r.Method,
			"user_id", userID, "room_id", roomID, "reason", perr.reason)
		WriteErrorResponse(w, httpStatus(perr.detail.Code), perr.detail)
		return
	}
	op := roomOp{endpoint: endpointRoomEvents, method: r.Method, userID: userID, roomID: roomID}
	logRoomEntry(op)

	member, err := g.timeline.IsMember(r.Context(), roomID, userID)
	if err != nil {
		logRoomTransportError(op)
		WriteErrorResponse(w, http.StatusServiceUnavailable, ErrServiceUnavailable("failed to check membership"))
		return
	}
	if !member {
		slog.Warn("gateway.room.rejected",
			"endpoint", endpointRoomEvents, "method", r.Method,
			"user_id", userID, "room_id", roomID, "reason", "not_member")
		WriteErrorResponse(w, http.StatusForbidden, ErrRoomNotMember("not a member of this room"))
		return
	}

	page, err := g.timeline.Events(r.Context(), TimelineQuery{
		RoomID: roomID,
		Query:  params.query,
		Before: params.before,
		Limit:  params.limit,
	})
	if err != nil {
		logRoomTransportError(op)
		WriteErrorResponse(w, http.StatusServiceUnavailable, ErrServiceUnavailable("failed to load events"))
		return
	}

	resp, err := roomevents.NewPage(page.Events, page.HasMore)
	if err != nil {
		// An unmapped entry kind is a server-side bug (see roomevents.NewPage), so
		// fail closed rather than serve a page with an untyped event.
		slog.Error("gateway.room.internal_error",
			"endpoint", endpointRoomEvents, "method", r.Method,
			"user_id", userID, "room_id", roomID, "error", err)
		WriteErrorResponse(w, http.StatusInternalServerError, ErrInternalError("failed to render events"))
		return
	}

	logRoomExit(op, outcomeOK, 0)
	writeJSON(w, http.StatusOK, resp)
}
