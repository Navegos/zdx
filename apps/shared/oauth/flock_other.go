//go:build !unix

package oauth

import "os"

func tryFlock(f *os.File) (bool, error) {
	return true, nil
}

func unlockFlock(f *os.File) {}
