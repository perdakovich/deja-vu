//go:build !windows

package embed

import (
	"os"
	"syscall"
)

func mmapReadFile(path string) (data []byte, cleanup func() error, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	size := fi.Size()
	if size == 0 {
		_ = f.Close()
		return nil, func() error { return nil }, nil
	}
	if size < 0 || size > 1<<31-1 {
		// Fall back to regular read if above 32-bit int ceiling on 32-bit platforms.
		_ = f.Close()
		b, rerr := os.ReadFile(path)
		return b, func() error { return nil }, rerr
	}
	mapped, merr := syscall.Mmap(int(f.Fd()), 0, int(size), syscall.PROT_READ, syscall.MAP_SHARED)
	_ = f.Close()
	if merr != nil {
		b, rerr := os.ReadFile(path)
		return b, func() error { return nil }, rerr
	}
	madviseMmap(mapped)
	return mapped, func() error {
		return syscall.Munmap(mapped)
	}, nil
}
