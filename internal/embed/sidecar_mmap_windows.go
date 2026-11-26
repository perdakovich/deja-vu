//go:build windows

package embed

import "os"

func mmapReadFile(path string) (data []byte, cleanup func() error, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	return b, func() error { return nil }, nil
}
