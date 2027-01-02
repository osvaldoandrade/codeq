package cli

import (
	"errors"
	"fmt"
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
	var number, locked uint32
	for request, argument := range map[uintptr]*uint32{syscall.TIOCGPTN: &number, syscall.TIOCSPTLCK: &locked} {
		if _, _, failed := syscall.Syscall(syscall.SYS_IOCTL, screen.Fd(), request, uintptr(unsafe.Pointer(argument))); failed != 0 {
			return nil, "", errors.Join(failed, screen.Close())
		}
	}
	return screen, fmt.Sprintf("/dev/pts/%d", number), nil
}
