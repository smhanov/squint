//go:build !unix

package git

import "os"

// openNoFollow opens a file. Where O_NOFOLLOW is unavailable (notably
// Windows), the caller's Lstat-first discipline is the guard: a type
// change between Lstat and open is caught by the descriptor re-check.
func openNoFollow(path string) (*os.File, error) {
	return os.Open(path)
}

// fileCtime falls back to the mtime where the platform exposes no ctime.
func fileCtime(st os.FileInfo) int64 {
	return st.ModTime().UnixNano()
}
