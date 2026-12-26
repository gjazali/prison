package ca

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

type memoryAuthorityStore struct {
	mutex       sync.Mutex
	authorities map[string]*Authority
}

func (s *memoryAuthorityStore) Authority(host string) (*Authority, bool, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	record, ok := s.authorities[host]
	return record, ok, nil
}

func (s *memoryAuthorityStore) SetAuthority(
	host string, authority *Authority,
) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.authorities[host] = authority
	return nil
}

func TestLeafCachePrunesExpiredAndBoundsSize(t *testing.T) {
	var clockMutex sync.Mutex
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMutex.Lock()
		defer clockMutex.Unlock()
		return now
	}
	authorities := New(&memoryAuthorityStore{
		authorities: map[string]*Authority{},
	}, clock)
	authorities.maxLeaves = 4

	for index := range 4 {
		host := fmt.Sprintf("old-%d.example.com", index)
		if _, err := authorities.leaf("example.com", host); err != nil {
			t.Fatalf("leaf(%s): %v", host, err)
		}
	}

	clockMutex.Lock()
	now = now.Add(2 * time.Hour)
	clockMutex.Unlock()

	if _, err := authorities.leaf("example.com", "fresh.example.com"); err != nil {
		t.Fatalf("leaf(fresh): %v", err)
	}
	authorities.mutex.Lock()
	afterExpiredPrune := len(authorities.leaves)
	_, hasFresh := authorities.leaves["example.com/fresh.example.com"]
	authorities.mutex.Unlock()
	if afterExpiredPrune != 1 || !hasFresh {
		t.Fatalf("after expired prune len=%d hasFresh=%v, want 1 and true",
			afterExpiredPrune, hasFresh)
	}

	var group sync.WaitGroup
	for index := range 10 {
		group.Add(1)
		go func(i int) {
			defer group.Done()
			host := fmt.Sprintf("live-%d.example.com", i)
			if _, err := authorities.leaf("example.com", host); err != nil {
				t.Errorf("leaf(%s): %v", host, err)
			}
		}(index)
	}
	group.Wait()

	authorities.mutex.Lock()
	bounded := len(authorities.leaves)
	authorities.mutex.Unlock()
	if bounded > authorities.maxLeaves {
		t.Fatalf("leaf cache len = %d, want <= %d", bounded, authorities.maxLeaves)
	}
}
