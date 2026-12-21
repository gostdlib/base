package sets

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestNilMap(t *testing.T) {
	s := Set[int]{}

	if s.Len() != 0 {
		t.Errorf("Expected set length 0, got %d", s.Len())
	}
	if s.Contains(1) {
		t.Errorf("Set contains unexpected element")
	}
	if s.String() != "[]" {
		t.Errorf("Expected empty set string, got %s", s.String())
	}
	if len(s.Members()) != 0 {
		t.Errorf("Expected empty set members, got %v", s.Members())
	}
	union := s.Union(&Set[int]{})
	if union.Len() != 0 {
		t.Errorf("Expected empty union, got %v", union.Members())
	}
	s2 := Set[int]{}
	s2.Add(1, 2, 3)
	union = s.Union(&s2)
	if union.Len() != 3 {
		t.Errorf("Expected union length 3, got %d", union.Len())
	}
	intersection := s.Intersection(&Set[int]{})
	if intersection.Len() != 0 {
		t.Errorf("Expected nil intersection, got %v", intersection.Members())
	}
	intersection = s.Intersection(&s2)
	if intersection.Len() != 0 {
		t.Errorf("Expected intersection length 0, got %d", intersection.Len())
	}
	s.Add(1, 2, 3)
	if s.Len() != 3 {
		t.Errorf("Expected set length 3, got %d", s.Len())
	}
}

func TestAdd(t *testing.T) {
	s := Set[int]{}
	s.Add(1, 2, 3)
	if s.Len() != 3 {
		t.Errorf("Expected set length 3, got %d", s.Len())
	}
	if !s.Contains(1) || !s.Contains(2) || !s.Contains(3) {
		t.Errorf("Set does not contain expected elements")
	}
}

func TestRemove(t *testing.T) {
	s := Set[int]{}
	s.Add(1, 2, 3)
	s.Remove(2)
	if s.Len() != 2 {
		t.Errorf("Expected set length 2, got %d", s.Len())
	}
	if s.Contains(2) {
		t.Errorf("Set still contains removed element")
	}
}

func TestContains(t *testing.T) {
	s := Set[int]{}
	s.Add(1, 2, 3)
	if !s.Contains(1) || !s.Contains(2) || !s.Contains(3) {
		t.Errorf("Set does not contain expected elements")
	}
	if s.Contains(4) {
		t.Errorf("Set contains unexpected element")
	}
}

func TestMembers(t *testing.T) {
	s := Set[int]{}
	s.Add(1, 2, 3)
	members := s.Members()
	if len(members) != 3 {
		t.Errorf("Expected members length 3, got %d", len(members))
	}
	expected := map[int]bool{1: true, 2: true, 3: true}
	for _, v := range members {
		if !expected[v] {
			t.Errorf("Unexpected member %d", v)
		}
	}
}

func TestString(t *testing.T) {
	s := Set[int]{}
	s.Add(1, 2, 3)
	str := s.String()
	expected := []string{"[1 2 3]", "[1 3 2]", "[2 1 3]", "[2 3 1]", "[3 1 2]", "[3 2 1]"}
	if !slices.Contains(expected, str) {
		t.Errorf("String representation %s not in expected set %v", str, expected)
	}
}

func TestUnion(t *testing.T) {
	s1 := Set[int]{}
	s2 := Set[int]{}
	s1.Add(1, 2, 3)
	s2.Add(3, 4, 5)
	union := s1.Union(&s2)
	if union.Len() != 5 {
		t.Errorf("Expected union length 5, got %d", union.Len())
	}
	expected := map[int]bool{1: true, 2: true, 3: true, 4: true, 5: true}
	for _, v := range union.Members() {
		if !expected[v] {
			t.Errorf("Unexpected member %d in union", v)
		}
	}
}

func TestIntersection(t *testing.T) {
	s1 := Set[int]{}
	s2 := Set[int]{}
	s1.Add(1, 2, 3)
	s2.Add(3, 4, 5)
	intersection := s1.Intersection(&s2)
	if intersection.Len() != 1 {
		t.Errorf("Expected intersection length 1, got %d", intersection.Len())
	}
	if !intersection.Contains(3) {
		t.Errorf("Intersection does not contain expected element 3")
	}
}

// TestConcurrentMembers reads the Set with every method that walks its members while other goroutines add and remove
// values. Run it with -race. Without locking, a torn read can also return a value that was never added, or crash.
func TestConcurrentMembers(t *testing.T) {
	keys := make([]string, 512)
	valid := make(map[string]bool, len(keys))
	for i := range keys {
		keys[i] = strings.Repeat("k", 1+i%64) + strconv.Itoa(i)
		valid[keys[i]] = true
	}
	other := Set[string]{}
	other.Add(keys...)

	var s Set[string]
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20000; i++ {
				k := keys[(i*7+g)%len(keys)]
				if i%2 == 0 {
					s.Add(k)
				} else {
					s.Remove(k)
				}
			}
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	for {
		select {
		case <-done:
			return
		default:
		}
		for _, m := range s.Members() {
			if !valid[m] {
				t.Errorf("TestConcurrentMembers: got member %q, which was never added", m)
			}
		}
		_ = s.String()
		_ = s.Union(&other)
		_ = s.Intersection(&other)
	}
}
