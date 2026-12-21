package reset

import (
	"testing"
	"time"
)

type Works struct {
	A int
	b string // private field
	C bool
	M map[string]string
	m map[string]string
	S []int
	s []int

	Ignore    int
	Default10 int
	default10 int
	Ptr       *int
	ptr       *int
}

func (e *Works) Reset() {
	e.A = 0
	e.b = ""
	e.C = false
	e.M = nil
	e.m = nil
	e.S = nil
	e.s = nil
	e.Default10 = 10
	e.default10 = 10
	e.Ptr = nil
	e.ptr = nil
}

func TestReset(t *testing.T) {
	fields := Fields{
		Ignore:   []string{"Ignore", "ignore"},
		HasValue: map[string]any{"Default10": 10, "default10": 10},
	}

	err := Validate[*Works](fields)
	if err != nil {
		t.Errorf("TestReset: %s", err)
	}
}

type state string
type receiver <-chan int

// kinds holds named types and kinds that Validate could not set, or left at their zero value, before.
type kinds struct {
	S   state
	D   time.Duration
	U   uint8
	F   float64
	Ch  chan int
	In  receiver
	Out chan<- int
	Fn  func() error
	A   [2]int
}

func (k *kinds) Reset() {
	*k = kinds{}
}

// forgetsDuration has a Reset() that does not reset D.
type forgetsDuration struct {
	D time.Duration
}

func (f *forgetsDuration) Reset() {}

// keepsRefs has a Reset() that keeps its reference fields.
type keepsRefs struct {
	P  *int
	S  []int
	M  map[string]int
	Fn func()
}

func (k *keepsRefs) Reset() {}

// replacesPtr has a Reset() that replaces P with a new pointer to an equal value.
type replacesPtr struct {
	P *int
}

func (r *replacesPtr) Reset() {
	r.P = new(int)
}

func TestValidateKinds(t *testing.T) {
	tests := []struct {
		name     string
		validate func() error
		wantErr  bool
	}{
		{
			name:     "Error: Reset() misses a time.Duration field",
			validate: func() error { return Validate[*forgetsDuration](Fields{}) },
			wantErr:  true,
		},
		{
			name:     "Error: Reset() replaces an ignored pointer",
			validate: func() error { return Validate[*replacesPtr](Fields{Ignore: []string{"P"}}) },
			wantErr:  true,
		},
		{
			name:     "Success: Reset() keeps ignored reference fields",
			validate: func() error { return Validate[*keepsRefs](Fields{Ignore: []string{"P", "S", "M", "Fn"}}) },
		},
		// Last, because Validate used to panic on a named type such as state.
		{
			name:     "Success: named types and other kinds are reset",
			validate: func() error { return Validate[*kinds](Fields{}) },
		},
	}

	for _, test := range tests {
		err := test.validate()
		switch {
		case err == nil && test.wantErr:
			t.Errorf("TestValidateKinds(%s): got err == nil, want err != nil", test.name)
		case err != nil && !test.wantErr:
			t.Errorf("TestValidateKinds(%s): got err == %s, want err == nil", test.name, err)
		}
	}
}
