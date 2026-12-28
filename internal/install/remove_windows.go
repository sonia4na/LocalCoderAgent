package install

import (
	"errors"
	"io/fs"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// removeFile deletes p. A running program cannot be deleted the usual way, so it is unlinked with POSIX
// semantics (the process keeps running from the now nameless file) or, failing that, renamed to p.old.
func removeFile(p string) (leftover string, err error) {
	err = os.Remove(p)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if posixDelete(p) == nil {
		return "", nil
	}
	old := p + ".old"
	os.Remove(old)
	if rerr := os.Rename(p, old); rerr != nil {
		return p, err
	}
	return old, nil
}

func openForDelete(p string) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(name, windows.DELETE|windows.SYNCHRONIZE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
}

type fileRenameInfo struct {
	Flags          uint32
	RootDirectory  windows.Handle
	FileNameLength uint32
	FileName       [1]uint16
}

// posixDelete removes the name of a program that is running. Windows refuses to delete a file whose data
// stream is mapped as a program image, so the stream is first renamed away; the emptied file can then be
// unlinked while the process keeps running from the renamed stream.
func posixDelete(p string) error {
	h, err := openForDelete(p)
	if err != nil {
		return err
	}
	stream, _ := windows.UTF16FromString(":lca")
	stream = stream[:len(stream)-1]
	buf := make([]byte, unsafe.Sizeof(fileRenameInfo{})+uintptr(len(stream))*2)
	info := (*fileRenameInfo)(unsafe.Pointer(&buf[0]))
	info.FileNameLength = uint32(len(stream) * 2)
	copy(unsafe.Slice(&info.FileName[0], len(stream)), stream)
	err = windows.SetFileInformationByHandle(h, windows.FileRenameInfo, &buf[0], uint32(len(buf)))
	windows.CloseHandle(h)
	if err != nil {
		return err
	}

	h, err = openForDelete(p)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	flags := uint32(windows.FILE_DISPOSITION_DELETE | windows.FILE_DISPOSITION_POSIX_SEMANTICS | windows.FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE)
	return windows.SetFileInformationByHandle(h, windows.FileDispositionInfoEx, (*byte)(unsafe.Pointer(&flags)), uint32(unsafe.Sizeof(flags)))
}
