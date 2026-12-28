//go:build windows

package dl

import (
	"errors"

	"golang.org/x/sys/windows"
)

// LockFile takes an exclusive lock for as long as the returned function has not
// been called (or the process exits): the file is opened with no sharing and is
// deleted when its last handle closes.
func LockFile(path string) (func(), error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_WRITE, 0, nil, windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_DELETE_ON_CLOSE, 0)
	if err != nil {
		if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return func() { _ = windows.CloseHandle(h) }, nil
}
