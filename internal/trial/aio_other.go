//go:build !linux

package trial

import "errors"

func startAIO() (func(fd uintptr, dataOnly bool) error, error) {
	return nil, errors.New("asynchronous syncs need Linux")
}
