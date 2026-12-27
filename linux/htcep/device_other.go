//go:build !unix

package htcep

func deviceOf(string) (uint64, bool) { return 0, false }
