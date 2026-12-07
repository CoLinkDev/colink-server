//go:build !windows

package interop

import "os"

func replaceFile(source, destination string) error {
	return os.Rename(source, destination)
}
