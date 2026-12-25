package trial

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"unsafe"
)

// The kernel's struct iocb and struct io_event (linux/aio_abi.h), little endian.
type iocb struct {
	data     uint64
	key      uint32
	rwFlags  uint32
	opcode   uint16
	priority int16
	fd       uint32
	buf      uint64
	bytes    uint64
	offset   int64
	_        uint64
	flags    uint32
	signal   uint32
}

type event struct {
	data, object   uint64
	result, second int64
}

const (
	opSync     = 2 // IOCB_CMD_FSYNC
	opDataSync = 3 // IOCB_CMD_FDSYNC
	flagSignal = 1 // IOCB_FLAG_RESFD
	inFlight   = 256
)

// queue hands syncs to the kernel, which works on them in threads of its own. An
// eventfd in the poller of the runtime says when one has ended, so a goroutine
// that waits for its sync is parked and holds neither a thread nor a processor.
type queue struct {
	context uintptr
	signal  *os.File
	fd      uint32

	mu      sync.Mutex
	last    uint64
	waiting map[uint64]chan int64
}

func startAIO() (func(fd uintptr, dataOnly bool) error, error) {
	q := &queue{waiting: map[uint64]chan int64{}}
	if _, _, errno := syscall.Syscall(syscall.SYS_IO_SETUP, inFlight, uintptr(unsafe.Pointer(&q.context)), 0); errno != 0 {
		return nil, fmt.Errorf("io_setup: %w", errno)
	}
	fd, _, errno := syscall.Syscall(syscall.SYS_EVENTFD2, 0, syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if errno != 0 {
		return nil, fmt.Errorf("eventfd2: %w", errno)
	}
	q.fd = uint32(fd)
	q.signal = os.NewFile(fd, "syncs")
	go q.collect()
	return q.sync, nil
}

func (q *queue) sync(fd uintptr, dataOnly bool) error {
	done := make(chan int64, 1)
	q.mu.Lock()
	q.last++
	id := q.last
	q.waiting[id] = done
	q.mu.Unlock()

	request := &iocb{data: id, opcode: opSync, fd: uint32(fd), flags: flagSignal, signal: q.fd}
	if dataOnly {
		request.opcode = opDataSync
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_IO_SUBMIT, q.context, 1, uintptr(unsafe.Pointer(&request))); errno != 0 {
		return fmt.Errorf("io_submit: %w", errno)
	}
	if result := <-done; result < 0 {
		return syscall.Errno(-result)
	}
	return nil
}

func (q *queue) collect() {
	var counter [8]byte
	var noWait syscall.Timespec
	events := make([]event, inFlight)
	for {
		if _, err := q.signal.Read(counter[:]); err != nil {
			panic(err)
		}
		for {
			n, _, errno := syscall.Syscall6(syscall.SYS_IO_GETEVENTS, q.context, 0, inFlight,
				uintptr(unsafe.Pointer(&events[0])), uintptr(unsafe.Pointer(&noWait)), 0)
			if errors.Is(errno, syscall.EINTR) {
				continue
			}
			if errno != 0 {
				panic(errno)
			}
			for _, e := range events[:n] {
				q.mu.Lock()
				done := q.waiting[e.data]
				delete(q.waiting, e.data)
				q.mu.Unlock()
				done <- e.result
			}
			if n == 0 {
				break
			}
		}
	}
}
