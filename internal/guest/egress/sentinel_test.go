package egress

import (
	"net/netip"
	"testing"
)

func TestSentinelAllocatorHandsOutSequentialStableAddresses(t *testing.T) {
	allocator := newSentinelAllocator()
	first, ok := allocator.allocate("a.test")
	if !ok || first != netip.MustParseAddr("127.99.0.1") {
		t.Fatalf("allocate(a.test) = %v, %v, want 127.99.0.1, true", first, ok)
	}
	second, _ := allocator.allocate("b.test")
	if second != netip.MustParseAddr("127.99.0.2") {
		t.Fatalf("allocate(b.test) = %v, want 127.99.0.2", second)
	}
	again, _ := allocator.allocate("a.test")
	if again != first {
		t.Fatalf("allocate(a.test) again = %v, want %v", again, first)
	}
	if name, ok := allocator.lookup(second); !ok || name != "b.test" {
		t.Fatalf("lookup(%v) = %q, %v, want b.test, true", second, name, ok)
	}
	if _, ok := allocator.lookup(netip.MustParseAddr("127.99.0.9")); ok {
		t.Fatal("lookup(127.99.0.9) = found, want not found")
	}
}

func TestSentinelAllocatorCrossesOctetBoundary(t *testing.T) {
	allocator := newSentinelAllocator()
	var last netip.Addr
	for index := 0; index < 256; index++ {
		last, _ = allocator.allocate(string(rune('a'+index%26)) +
			string(rune('a'+index/26)) + ".test")
	}
	if last != netip.MustParseAddr("127.99.1.0") {
		t.Fatalf("256th address = %v, want 127.99.1.0", last)
	}
}

func TestSentinelAllocatorExhausts(t *testing.T) {
	allocator := newSentinelAllocator()
	allocator.nextOffset = 65533
	last, ok := allocator.allocate("last.test")
	if !ok || last != lastSentinel {
		t.Fatalf("allocate(last.test) = %v, %v, want %v, true", last, ok,
			lastSentinel)
	}
	if _, ok := allocator.allocate("one-too-many.test"); ok {
		t.Fatal("allocate(past range) = ok, want not ok")
	}
}
