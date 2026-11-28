//go:build linux

package embed

import "syscall"

// madviseMmap hints transparent huge pages on Linux for multi-MiB mappings,
// eliminating 4 KiB L2-DTLB page-walk stalls on random Stage-2 rescoring.
func madviseMmap(b []byte) {
	if len(b) >= 2<<20 {
		_ = syscall.Madvise(b, syscall.MADV_HUGEPAGE)
	}
}
