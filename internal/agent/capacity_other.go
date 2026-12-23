//go:build !linux

package agent

// Capacity is only known on Linux.
func Capacity() (int64, float64) { return 0, 0 }
