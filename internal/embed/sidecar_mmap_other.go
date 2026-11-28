//go:build !windows && !linux

package embed

func madviseMmap([]byte) {}
