package wa

import (
	"context"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types/events"
)

func waitReturns(s *Settler, quiet, maxWait time.Duration) <-chan time.Duration {
	done := make(chan time.Duration, 1)
	start := time.Now()
	go func() {
		s.Wait(context.Background(), quiet, maxWait)
		done <- time.Since(start)
	}()
	return done
}

func TestSettlerWaitsForOfflineSync(t *testing.T) {
	s := NewSettler()
	done := waitReturns(s, 20*time.Millisecond, 2*time.Second)
	select {
	case <-done:
		t.Fatal("returned before the offline sync finished")
	case <-time.After(100 * time.Millisecond):
	}
	s.Observe(&events.OfflineSyncCompleted{})
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("did not return after the offline sync and a quiet period")
	}
}

func TestSettlerWaitsForEveryAppStatePatch(t *testing.T) {
	s := NewSettler()
	s.Observe(&events.OfflineSyncCompleted{})
	s.Observe(&events.AppStateSyncComplete{Name: appstate.AllPatchNames[0]})
	done := waitReturns(s, 20*time.Millisecond, 2*time.Second)
	for _, name := range appstate.AllPatchNames[1:] {
		select {
		case <-done:
			t.Fatalf("returned while patch %s was still pending", name)
		case <-time.After(50 * time.Millisecond):
		}
		if name == appstate.WAPatchRegular {
			s.Observe(&events.AppStateSyncError{Name: name}) // a failed patch also counts as finished
		} else {
			s.Observe(&events.AppStateSyncComplete{Name: name})
		}
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("did not return after all patches finished")
	}
}

func TestSettlerGivesUpAtMax(t *testing.T) {
	s := NewSettler() // offline sync never completes
	select {
	case took := <-waitReturns(s, 10*time.Millisecond, 100*time.Millisecond):
		if took < 100*time.Millisecond {
			t.Fatalf("returned too early: %s", took)
		}
	case <-time.After(time.Second):
		t.Fatal("did not give up at max")
	}
}
