//go:build !race

package rsyncfs

// raceSlowdown scales the deadlines of the tests whose oracle is the wall clock, which the race detector stretches many times over (see race-on_test.go).
const raceSlowdown = 1
