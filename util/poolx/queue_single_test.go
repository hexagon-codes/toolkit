package poolx

import "testing"

func TestLockFreeQueueSingleSlot(t *testing.T) {
	q := NewLockFreeQueue[int](1)
	if q.Cap() != 1 {
		t.Fatalf("capacity = %d", q.Cap())
	}
	for i := 1; i <= 4; i++ {
		if !q.Enqueue(i) || q.Enqueue(i+1) || q.Len() != 1 || !q.IsFull() {
			t.Fatalf("slot overwritten at %d", i)
		}
		if got, ok := q.Dequeue(); !ok || got != i {
			t.Fatalf("lost item %d: %d %v", i, got, ok)
		}
		if _, ok := q.Dequeue(); ok || !q.IsEmpty() {
			t.Fatal("slot not freed")
		}
	}
}
