package main

import (
	"fmt"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types/events"
)

func TestDeliverMediaRetryReachesWaiter(t *testing.T) {
	ch, done := registerMediaRetryWaiter("ABC")
	defer done()
	if !deliverMediaRetry(&events.MediaRetry{MessageID: "ABC"}) {
		t.Fatal("expected the waiter to receive the event")
	}
	if evt := <-ch; evt.MessageID != "ABC" {
		t.Fatalf("unexpected event %v", evt.MessageID)
	}
}

func TestDeliverMediaRetryWithoutWaiter(t *testing.T) {
	if deliverMediaRetry(&events.MediaRetry{MessageID: "NOPE"}) {
		t.Fatal("no waiter should be found")
	}
}

func TestWaiterRemovedAfterDone(t *testing.T) {
	_, done := registerMediaRetryWaiter("GONE")
	done()
	if deliverMediaRetry(&events.MediaRetry{MessageID: "GONE"}) {
		t.Fatal("waiter should be removed")
	}
}

func TestMediaRetryDirectPathPhoneError(t *testing.T) {
	_, err := mediaRetryDirectPath(&events.MediaRetry{Error: &events.MediaRetryError{Code: 2}}, make([]byte, 32))
	if err == nil {
		t.Fatal("expected an error when the phone refuses")
	}
}

func TestIsExpiredMediaError(t *testing.T) {
	if !isExpiredMediaError(fmt.Errorf("wrap: %w", whatsmeow.ErrMediaDownloadFailedWith404)) {
		t.Fatal("404 should count as expired")
	}
	if isExpiredMediaError(fmt.Errorf("other")) {
		t.Fatal("other errors are not expired")
	}
}
