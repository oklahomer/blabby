//go:build !race

package clusterboot

import (
	"strings"
	"testing"
	"time"

	"github.com/asynkron/protoactor-go/actor"
	"github.com/asynkron/protoactor-go/remote"

	commonpb "github.com/oklahomer/blabby/gen/common"
	userpb "github.com/oklahomer/blabby/gen/user"
	"github.com/oklahomer/blabby/internal/domain"
)

// largestDelivery is a room's recent events at their largest: 30 messages of the
// maximum length from an author with a long name.
func largestDelivery() *userpb.RecentEventsDelivery {
	events := make([]*commonpb.TimelineEvent, 30)
	for i := range events {
		events[i] = &commonpb.TimelineEvent{
			EventId:     strings.Repeat("9", 19),
			Kind:        commonpb.TimelineEvent_KIND_MESSAGE,
			PublicCode:  stubRoomPublicCode,
			DisplayName: strings.Repeat("n", 256),
			Text:        strings.Repeat("x", domain.MaxMessageTextBytes),
		}
	}
	return &userpb.RecentEventsDelivery{Recent: &commonpb.RecentRoomEvents{Events: events, HasMore: true}}
}

// TestMultiMemberLargeMessageBurst sends a user's recent events for many
// rooms at once. The remote packs queued messages into one gRPC message, and one
// above the receiver's limit would cut the stream that every actor on the two nodes
// shares.
func TestMultiMemberLargeMessageBurst(t *testing.T) {
	const burst = 200
	start := func() *actor.ActorSystem {
		sysCfg := actor.NewConfig()
		sysCfg.LoggerFactory = protoActorLogger
		system := actor.NewActorSystemWithConfig(sysCfg)
		r := remote.NewRemote(system, remoteConfig(Config{bindHost: "127.0.0.1"}))
		r.Start()
		t.Cleanup(func() { r.Shutdown(true) })
		return system
	}
	sender, receiver := start(), start()

	received := make(chan struct{}, burst)
	pid := receiver.Root.Spawn(actor.PropsFromFunc(func(ctx actor.Context) {
		if _, ok := ctx.Message().(*userpb.RecentEventsDelivery); ok {
			received <- struct{}{}
		}
	}))

	msg := largestDelivery()
	for range burst {
		sender.Root.Send(pid, msg)
	}
	deadline := time.After(20 * time.Second)
	for got := range burst {
		select {
		case <-received:
		case <-deadline:
			t.Fatalf("received %d of %d messages", got, burst)
		}
	}
}
