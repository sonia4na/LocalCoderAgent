package install

import (
	"errors"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// envKey is the per-user environment. Tests point it at a scratch key.
var envKey = `Environment`

// notify tells running programs (Explorer, new terminals) that the environment changed.
var notify = broadcastEnvChange

func readUserPath() (value string, typ uint32, err error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, envKey, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return "", registry.EXPAND_SZ, nil
	}
	if err != nil {
		return "", 0, err
	}
	defer k.Close()
	value, typ, err = k.GetStringValue("Path")
	if errors.Is(err, registry.ErrNotExist) {
		return "", registry.EXPAND_SZ, nil
	}
	return value, typ, err
}

func writeUserPath(value string, typ uint32) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, envKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if typ == registry.SZ {
		err = k.SetStringValue("Path", value)
	} else {
		err = k.SetExpandStringValue("Path", value)
	}
	if err != nil {
		return err
	}
	notify()
	return nil
}

func addToUserPath(dir string) (bool, error) {
	cur, typ, err := readUserPath()
	if err != nil {
		return false, err
	}
	next, changed := AddEntry(cur, dir)
	if !changed {
		return false, nil
	}
	return true, writeUserPath(next, typ)
}

func removeFromUserPath(dir string) (bool, error) {
	cur, typ, err := readUserPath()
	if err != nil {
		return false, err
	}
	next, changed := RemoveEntry(cur, dir)
	if !changed {
		return false, nil
	}
	return true, writeUserPath(next, typ)
}

// onPath reports whether new terminals will find dir.
func onPath(dir string) bool {
	cur, _, err := readUserPath()
	return err == nil && HasEntry(cur, dir)
}

func broadcastEnvChange() {
	const (
		hwndBroadcast   = 0xFFFF
		wmSettingChange = 0x001A
		smtoAbortIfHung = 0x0002
	)
	env, err := syscall.UTF16PtrFromString("Environment")
	if err != nil {
		return
	}
	proc := windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageTimeoutW")
	var result uintptr
	proc.Call(hwndBroadcast, wmSettingChange, 0, uintptr(unsafe.Pointer(env)), smtoAbortIfHung, 3000, uintptr(unsafe.Pointer(&result)))
}
