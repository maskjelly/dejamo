package engine

import (
	"context"
	"testing"
	"time"
)

func served(t *ticket) bool {
	select {
	case <-t.ready:
		return true
	default:
		return false
	}
}

func TestSlotsServeTheLowestRankFirst(t *testing.T) {
	s := newSlots(1)
	first := s.enqueue(1, 5)
	if !served(first) {
		t.Fatal("a free place was not given to the only ticket")
	}
	late := s.enqueue(1, 9)
	early := s.enqueue(1, 2)
	mid := s.enqueue(1, 4)
	for _, want := range []*ticket{early, mid, late} {
		s.release(1)
		for _, other := range []*ticket{early, mid, late} {
			if got := served(other); other == want && !got {
				t.Fatalf("rank %d was not served in its turn", other.rank)
			} else if other.rank > want.rank && got {
				t.Fatalf("rank %d was served before rank %d", other.rank, want.rank)
			}
		}
	}
}

func TestSlotsKeepArrivalOrderForEqualRanks(t *testing.T) {
	s := newSlots(1)
	s.enqueue(1, 0)
	a := s.enqueue(1, 3)
	b := s.enqueue(1, 3)
	s.release(1)
	if !served(a) || served(b) {
		t.Fatal("of two tickets of one rank, the later one was served first")
	}
}

// A ticket that needs every place must not be passed over by smaller ones
// behind it, or a steady supply of those would keep it waiting for ever.
func TestSlotsDoNotPassOverTheHeadOfTheQueue(t *testing.T) {
	s := newSlots(2)
	s.enqueue(1, 0)
	big := s.enqueue(2, 1)
	small := s.enqueue(1, 2)
	if served(big) || served(small) {
		t.Fatal("a ticket behind one that does not fit was served")
	}
	s.release(1)
	if !served(big) || served(small) {
		t.Fatalf("after a release: big served = %v, small served = %v", served(big), served(small))
	}
	s.release(2)
	if !served(small) {
		t.Fatal("the last ticket was never served")
	}
}

func TestSlotsLeaveFreesTheQueueOrThePlaces(t *testing.T) {
	s := newSlots(1)
	holder := s.enqueue(1, 0)
	waiting := s.enqueue(1, 1)
	next := s.enqueue(1, 2)
	s.leave(waiting) // still in the queue
	s.leave(holder)  // already has the place
	if served(waiting) {
		t.Fatal("a ticket that left the queue was served")
	}
	if !served(next) {
		t.Fatal("the place of a ticket that left was not passed on")
	}
}

func TestSlotsWaitEndsWithTheContext(t *testing.T) {
	s := newSlots(1)
	s.enqueue(1, 0)
	waiting := s.enqueue(1, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := s.wait(ctx, waiting); err == nil {
		t.Fatal("wait returned without the place and without an error")
	}
	s.release(1)
	if served(waiting) {
		t.Fatal("a ticket whose wait was given up was served")
	}
	if got := s.enqueue(1, 2); !served(got) {
		t.Fatal("the place was lost")
	}
}
