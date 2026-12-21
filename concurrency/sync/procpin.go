package sync

import (
	_ "unsafe" // For go:linkname.
)

// procPin and procUnpin are how the standard library's sync.Pool finds the P it is running on. They are not part of the
// runtime's public API, so we reach them with go:linkname. Since Go 1.23 the linker only allows that for runtime symbols
// that are marked for it, and both of these are (see runtime/proc.go), because widely used packages already depend on
// them and the Go team has said that it will not remove them or change their signatures.
//
// If a future Go release does break this, it is a build failure and not a silent change in behavior, and what replaces
// it is anything that returns a number that is stable for a P: buffer.shard() is the only caller and only uses the id to
// pick a shard.

// procPin stops the calling goroutine from being preempted, which keeps it on its P, and returns that P's id. The id is
// in [0, GOMAXPROCS). Every call must be followed by procUnpin(), with nothing that can block or run for long between.
//
//go:linkname procPin runtime.procPin
func procPin() int

// procUnpin undoes procPin().
//
//go:linkname procUnpin runtime.procUnpin
func procUnpin()
