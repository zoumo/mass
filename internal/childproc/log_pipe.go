package childproc

import (
	"io"
	"os"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// LogPipe is a caller-owned, bounded log destination shared by child processes.
type LogPipe struct {
	writer *os.File
	raw    syscall.RawConn
	mu     sync.Mutex
}

func OpenLogPipe() (*os.File, *LogPipe, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	if err := checkLogSink(writer); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return nil, nil, err
	}
	raw, err := writer.SyscallConn()
	if err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return nil, nil, err
	}
	return reader, &LogPipe{writer: writer, raw: raw}, nil
}

func (pipe *LogPipe) Write(data []byte) (int, error) {
	pipe.mu.Lock()
	defer pipe.mu.Unlock()
	var count int
	var writeErr error
	if err := pipe.raw.Control(func(fd uintptr) {
		count, writeErr = unix.Write(int(fd), data)
	}); err != nil {
		return 0, err
	}
	if writeErr == nil && count != len(data) {
		writeErr = io.ErrShortWrite
	}
	return max(count, 0), writeErr
}

func (pipe *LogPipe) Close() error { return pipe.writer.Close() }
