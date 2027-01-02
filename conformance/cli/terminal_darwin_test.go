package cli

import (
	"bytes"
	"errors"
	"os"
	"syscall"
	"unsafe"
)

// openTerminal opens a new terminal. It returns the side of the user, and the path of the
// side of the programs.
func openTerminal() (screen *os.File, name string, err error) {
	screen, err = os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		return nil, "", err
	}
	path := make([]byte, 128)
	for request, argument := range map[uintptr]uintptr{
		syscall.TIOCPTYGRANT: 0,
		syscall.TIOCPTYUNLK:  0,
		syscall.TIOCPTYGNAME: uintptr(unsafe.Pointer(&path[0])),
	} {
		if _, _, failed := syscall.Syscall(syscall.SYS_IOCTL, screen.Fd(), request, argument); failed != 0 {
			return nil, "", errors.Join(failed, screen.Close())
		}
	}
	return screen, string(path[:bytes.IndexByte(path, 0)]), nil
}
