package discovery_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/discovery"
)

func remoteServer(name string) config.ServerConfig {
	return config.ServerConfig{Name: name, Transport: config.TransportHTTP, URL: "http://127.0.0.1:9/" + name}
}

// With nobody draining the event channel, registrations beyond its capacity must fail
// with ErrBusy and leave no trace, instead of succeeding with a dropped event.
func TestPushRegisterReportsBusyInsteadOfDroppingEvents(t *testing.T) {
	p := discovery.NewPushProvider(nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, err := p.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}

	accepted := 0
	var busy error
	for i := 0; i < 200 && busy == nil; i++ {
		if err := p.Register(remoteServer(fmt.Sprintf("s%d", i)), time.Minute); err != nil {
			busy = err
			break
		}
		accepted++
	}
	if !errors.Is(busy, discovery.ErrBusy) {
		t.Fatalf("after %d registrations: err = %v, want ErrBusy", accepted, busy)
	}
	rejected := fmt.Sprintf("s%d", accepted)
	if _, ok := p.ExpiresAt(rejected); ok {
		t.Fatal("a rejected registration must not be recorded")
	}

	// Every accepted registration has exactly one queued event.
	for i := 0; i < accepted; i++ {
		ev := <-events
		if ev.Type != discovery.EventAdded || ev.Server.Name != fmt.Sprintf("s%d", i) {
			t.Fatalf("event %d = %+v", i, ev)
		}
	}

	// Once there is room, the same registration succeeds and emits its event.
	if err := p.Register(remoteServer(rejected), time.Minute); err != nil {
		t.Fatalf("retry after drain: %v", err)
	}
	if ev := <-events; ev.Server.Name != rejected {
		t.Fatalf("retry event = %+v", ev)
	}
}

func TestPushUnregisterReportsBusyAndKeepsEntry(t *testing.T) {
	p := discovery.NewPushProvider(nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, err := p.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Register(remoteServer("keep"), time.Minute); err != nil {
		t.Fatal(err)
	}
	// Fill the queue with other registrations.
	for i := 0; ; i++ {
		if err := p.Register(remoteServer(fmt.Sprintf("fill%d", i)), time.Minute); err != nil {
			break
		}
	}
	if err := p.Unregister("keep"); !errors.Is(err, discovery.ErrBusy) {
		t.Fatalf("unregister with a full queue: err = %v, want ErrBusy", err)
	}
	if _, ok := p.ExpiresAt("keep"); !ok {
		t.Fatal("a failed unregister must keep the registration")
	}
	<-events // make room
	if err := p.Unregister("keep"); err != nil {
		t.Fatalf("unregister after drain: %v", err)
	}
}
