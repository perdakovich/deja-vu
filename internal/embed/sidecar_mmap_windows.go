//go:build windows

package embed

import "os"

func mmapReadFile(path string) (data []byte, cleanup func() error, err error) {
	data, _, cleanup, err = mmapReadFileWithCold(path)
	return data, cleanup, err
}

func mmapReadFileWithCold(path string) (data []byte, adviseCold func(), cleanup func() error, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, nil, err
	}
	return b, nil, func() error { return nil }, nil
}
