//go:build race

package rsyncfs

// raceSlowdown scales the deadlines of the tests whose oracle is the wall clock.  The race detector makes the matcher's collision-flood transfers take 9-10s where they take 0.6s without it, so the 10s deadline which tells a bounded search from a quadratic one (minutes) would otherwise be a coin flip.
const raceSlowdown = 6
