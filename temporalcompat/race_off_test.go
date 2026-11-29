//go:build !race

package temporalcompat_test

// raceDetector reports whether the tests run under the race detector, which
// slows them down several times.
const raceDetector = false
