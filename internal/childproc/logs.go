package childproc

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

const (
	startupLimit = 4096
	logChunk     = 4096
	logQueue     = 16
	tailLimit    = 32 << 10
)

var (
	ErrStartupFrameTooLong    = errors.New("startup frame exceeds 4096 bytes")
	ErrStartupFrameIncomplete = errors.New("did not write a complete startup record")
)

type startupFrame struct {
	line string
	err  error
}

type processLogs struct {
	readers  [2]*os.File
	writers  [2]*os.File
	streams  [2]logStream
	frame    chan startupFrame
	live     *LogPipe
	sink     *os.File
	queue    chan []byte
	sinkDone chan struct{}
	sinkErr  error
	dropped  atomic.Uint64
}

type logStream struct {
	done     chan struct{}
	tail     logTail
	err      error
	writeErr error
}

func openLogs(startup bool, sink *os.File, live *LogPipe) (*processLogs, error) {
	logs := &processLogs{sink: sink, live: live}
	if sink != nil && live != nil {
		logs.close()
		return nil, &StartError{Stage: "log sink", Err: errors.New("choose either an owned sink or a shared log pipe")}
	}
	if sink != nil {
		if err := checkLogSink(sink); err != nil {
			logs.close()
			return nil, &StartError{Stage: "log sink deadline", Err: err}
		}
		logs.queue = make(chan []byte, logQueue)
		logs.sinkDone = make(chan struct{})
	}
	if startup {
		logs.frame = make(chan startupFrame, 1)
	}
	for index := range logs.readers {
		reader, writer, err := os.Pipe()
		if err != nil {
			logs.close()
			return nil, &StartError{Stage: "log pipe", Err: err}
		}
		logs.readers[index], logs.writers[index] = reader, writer
		logs.streams[index].done = make(chan struct{})
	}
	return logs, nil
}

func checkLogSink(sink *os.File) error {
	if err := sink.SetWriteDeadline(time.Time{}); err != nil {
		return err
	}
	raw, err := sink.SyscallConn()
	if err != nil {
		return err
	}
	var flags int
	var flagErr error
	if err := raw.Control(func(fd uintptr) { flags, flagErr = unix.FcntlInt(fd, unix.F_GETFL, 0) }); err != nil {
		return err
	}
	if flagErr != nil {
		return flagErr
	}
	if flags&unix.O_NONBLOCK == 0 {
		return errors.New("log sink must be nonblocking")
	}
	return nil
}

func (logs *processLogs) closeWriters() {
	for _, writer := range logs.writers {
		if writer != nil {
			_ = writer.Close()
		}
	}
}

func (logs *processLogs) close() {
	logs.closeWriters()
	for _, reader := range logs.readers {
		if reader != nil {
			_ = reader.Close()
		}
	}
	if logs.sink != nil {
		_ = logs.sink.Close()
	}
}

func (logs *processLogs) start() {
	if logs.sink != nil {
		go logs.write()
	}
	for index := range logs.readers {
		go logs.read(index)
	}
}

func (logs *processLogs) read(index int) {
	stream := &logs.streams[index]
	defer close(stream.done)
	var source io.Reader = logs.readers[index]
	if index == 0 && logs.frame != nil {
		reader := bufio.NewReaderSize(source, startupLimit)
		line, err := reader.ReadSlice('\n')
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			logs.frame <- startupFrame{err: ErrStartupFrameTooLong}
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = reader.ReadSlice('\n')
			}
		case err != nil:
			logs.frame <- startupFrame{err: ErrStartupFrameIncomplete}
		default:
			logs.frame <- startupFrame{line: string(line)}
		}
		close(logs.frame)
		source = reader
	}
	var chunk [logChunk]byte
	for {
		count, err := source.Read(chunk[:])
		if count > 0 {
			logs.record(stream, chunk[:count])
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				stream.err = err
			}
			return
		}
	}
}

func (logs *processLogs) record(stream *logStream, chunk []byte) {
	stream.tail.append(chunk)
	if logs.live != nil {
		count, err := logs.live.Write(chunk)
		logs.dropped.Add(uint64(len(chunk) - count))
		if stream.writeErr == nil && err != nil && !errors.Is(err, unix.EAGAIN) && !errors.Is(err, io.ErrShortWrite) {
			stream.writeErr = err
		}
	}
	if logs.queue == nil {
		return
	}
	if len(logs.queue) < cap(logs.queue) {
		select {
		case logs.queue <- append(make([]byte, 0, len(chunk)), chunk...):
			return
		default:
		}
	}
	logs.dropped.Add(uint64(len(chunk)))
}

func (logs *processLogs) write() {
	defer close(logs.sinkDone)
	for chunk := range logs.queue {
		count := 0
		if logs.sinkErr == nil {
			count, logs.sinkErr = logs.sink.Write(chunk)
		}
		logs.dropped.Add(uint64(len(chunk) - count))
	}
}

func (logs *processLogs) finish(grace time.Duration, result *Result) {
	defer logs.close()
	deadline := time.Now().Add(grace)
	for _, reader := range logs.readers {
		if err := reader.SetReadDeadline(deadline); err != nil {
			result.LogErr = errors.Join(result.LogErr, err)
			_ = reader.Close()
		}
	}
	if logs.sink != nil {
		if err := logs.sink.SetWriteDeadline(deadline); err != nil {
			result.LogErr = errors.Join(result.LogErr, err)
			_ = logs.sink.Close()
		}
	}
	for index := range logs.streams {
		stream := &logs.streams[index]
		<-stream.done
		if stream.err != nil {
			result.LogErr = errors.Join(result.LogErr, fmt.Errorf("drain stream %d: %w", index, stream.err))
		}
		if stream.writeErr != nil {
			result.LogErr = errors.Join(result.LogErr, fmt.Errorf("forward stream %d: %w", index, stream.writeErr))
			result.LogWriteFailed = true
		}
		result.TruncatedTailBytes += stream.tail.total - min(stream.tail.total, tailLimit)
	}
	if logs.sink != nil {
		close(logs.queue)
		<-logs.sinkDone
		result.LogErr = errors.Join(result.LogErr, logs.sinkErr)
		result.LogWriteFailed = result.LogWriteFailed || logs.sinkErr != nil
	}
	result.DroppedLogBytes = logs.dropped.Load()
	result.StdoutTail, result.StderrTail = logs.streams[0].tail.text(), logs.streams[1].tail.text()
}

type logTail struct {
	data  [tailLimit]byte
	total uint64
}

func (tail *logTail) append(chunk []byte) {
	offset := int(tail.total % tailLimit)
	prefix := copy(tail.data[offset:], chunk)
	copy(tail.data[:], chunk[prefix:])
	tail.total += uint64(len(chunk))
}

func (tail *logTail) text() string {
	if tail.total <= tailLimit {
		return string(tail.data[:tail.total])
	}
	offset := int(tail.total % tailLimit)
	return string(tail.data[offset:]) + string(tail.data[:offset])
}
