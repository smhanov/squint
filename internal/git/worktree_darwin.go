//go:build darwin

package git

import (
	"os"
	"syscall"
)

// openNoFollow opens a file without following symlinks: O_NOFOLLOW
// makes a symlink fail the open (ELOOP), so a replacement race degrades
// to the "unreadable" placeholder instead of a read of the target.
// O_NONBLOCK keeps a race onto a FIFO from blocking the open.
func openNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// fileCtime returns the inode change time (Ctimespec on darwin); it
// moves with content edits even when the mtime is restored.
func fileCtime(st os.FileInfo) int64 {
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		return s.Ctimespec.Nano()
	}
	return 0
}
