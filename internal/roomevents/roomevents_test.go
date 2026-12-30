package roomevents_test

import (
	"encoding/json"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonpb "github.com/oklahomer/blabby/gen/common"
	"github.com/oklahomer/blabby/internal/roomevents"
)

func event(eventID string, kind commonpb.TimelineEvent_Kind, text string) *commonpb.TimelineEvent {
	return &commonpb.TimelineEvent{
		EventId: eventID, Kind: kind, PublicCode: "A000000001", DisplayName: "alice", Text: text,
		Timestamp: timestamppb.New(time.UnixMilli(1_700_000_000_000)),
	}
}

func TestFromProto_JSON(t *testing.T) {
	tests := []struct {
		name   string
		recent *commonpb.RecentRoomEvents
		want   string
	}{
		{
			name: "every kind, with older events",
			recent: &commonpb.RecentRoomEvents{HasMore: true, Events: []*commonpb.TimelineEvent{
				event("103", commonpb.TimelineEvent_KIND_MEMBER_LEFT, ""),
				event("102", commonpb.TimelineEvent_KIND_MESSAGE, "hello"),
				event("101", commonpb.TimelineEvent_KIND_MEMBER_JOINED, ""),
			}},
			want: `{"events":[` +
				`{"id":"103","type":"member_left","user":{"id":"UA000000001","name":"alice"},"timestamp":1700000000000},` +
				`{"id":"102","type":"message","sender":{"id":"UA000000001","name":"alice"},"text":"hello","timestamp":1700000000000},` +
				`{"id":"101","type":"member_joined","user":{"id":"UA000000001","name":"alice"},"timestamp":1700000000000}` +
				`],"next":"101"}`,
		},
		{
			name:   "complete timeline has no cursor",
			recent: &commonpb.RecentRoomEvents{Events: []*commonpb.TimelineEvent{event("101", commonpb.TimelineEvent_KIND_MESSAGE, "hi")}},
			want:   `{"events":[{"id":"101","type":"message","sender":{"id":"UA000000001","name":"alice"},"text":"hi","timestamp":1700000000000}],"next":null}`,
		},
		{
			name:   "no events",
			recent: &commonpb.RecentRoomEvents{},
			want:   `{"events":[],"next":null}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			page, err := roomevents.FromProto(tt.recent)
			if err != nil {
				t.Fatalf("FromProto: %v", err)
			}
			got, err := json.Marshal(page)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			if string(got) != tt.want {
				t.Errorf("JSON:\n got %s\nwant %s", got, tt.want)
			}
		})
	}
}

func TestFromProto_RejectsMalformedEvent(t *testing.T) {
	valid := event("101", commonpb.TimelineEvent_KIND_MESSAGE, "hi")
	tests := map[string]func(*commonpb.TimelineEvent){
		"event id":    func(e *commonpb.TimelineEvent) { e.EventId = "" },
		"public code": func(e *commonpb.TimelineEvent) { e.PublicCode = "1" },
		"kind":        func(e *commonpb.TimelineEvent) { e.Kind = commonpb.TimelineEvent_KIND_UNSPECIFIED },
	}
	for name, spoil := range tests {
		t.Run(name, func(t *testing.T) {
			bad := proto.Clone(valid).(*commonpb.TimelineEvent)
			spoil(bad)
			if _, err := roomevents.FromProto(&commonpb.RecentRoomEvents{Events: []*commonpb.TimelineEvent{valid, bad}}); err == nil {
				t.Error("FromProto accepted a malformed event")
			}
		})
	}
}
