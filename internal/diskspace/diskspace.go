// Package diskspace reports available filesystem space for storage directories.
package diskspace

import (
	"errors"
	"path"
	"syscall"
)

// Free returns the available bytes on the filesystem holding dir, walking up
// via path.Dir to the nearest existing parent when dir does not yet exist.
func Free(dir string) (int64, error) {
	for {
		var st syscall.Statfs_t
		err := syscall.Statfs(dir, &st)
		if err == nil {
			return int64(st.Bavail) * int64(st.Bsize), nil //nolint:gosec,unconvert // block counts fit in int64
		}
		parent := path.Dir(dir)
		if !errors.Is(err, syscall.ENOENT) || parent == dir {
			return 0, err
		}
		dir = parent
	}
}
