package childproc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestChildProcLiveLogsConcurrentWritersNoDuplicates(t *testing.T) {
	reader, pipe, err := OpenLogPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer pipe.Close()
	var output bytes.Buffer
	copied := make(chan error, 1)
	go func() {
		_, err := io.Copy(&output, reader)
		copied <- err
	}()
	const lines = 32
	var handles []*Handle
	for stream := 0; stream < 2; stream++ {
		tag := fmt.Sprintf("stream-%d-", stream)
		script := fmt.Sprintf("i=0; while [ $i -lt %d ]; do printf '%s%%03d-payload-012345678901234567890\n' $i >&%d; i=$((i+1)); done", lines, tag, stream+1)
		handles = append(handles, startTestChild(t, Spec{Program: "/bin/sh", Args: []string{"-c", script}, LiveLogs: pipe}))
	}
	for _, handle := range handles {
		result, err := handle.Wait(t.Context())
		if err != nil || result.WaitErr != nil || result.LogErr != nil || result.DroppedLogBytes != 0 {
			t.Fatalf("terminal: %+v, %v", result, err)
		}
	}
	if err := pipe.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-copied; err != nil {
		t.Fatal(err)
	}
	outputText := output.String()
	for stream := 0; stream < 2; stream++ {
		for line := 0; line < lines; line++ {
			marker := fmt.Sprintf("stream-%d-%03d-payload", stream, line)
			if count := strings.Count(outputText, marker); count != 1 {
				t.Fatalf("%s appears %d times", marker, count)
			}
		}
	}
}

func TestChildProcBlockedLiveLogsAreBounded(t *testing.T) {
	reader, pipe, err := OpenLogPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer pipe.Close()
	var blocked int
	padding := bytes.Repeat([]byte("x"), 512)
	for {
		count, err := pipe.Write(padding)
		blocked += count
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	const written = 4096 * 256
	handle := startTestChild(t, Spec{
		Program:  "/bin/sh",
		Args:     []string{"-c", "/bin/dd if=/dev/zero bs=4096 count=256 >&2 2>/dev/null"},
		LiveLogs: pipe,
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := handle.Wait(ctx)
	if err != nil || result.WaitErr != nil || result.LogErr != nil || result.LogWriteFailed || !result.CanReplace() {
		t.Fatalf("blocked forwarding delayed terminal: %+v, %v", result, err)
	}
	if result.DroppedLogBytes == 0 || result.TruncatedTailBytes != written-tailLimit {
		t.Fatalf("bounded log accounting: %+v", result)
	}
	if err := pipe.Close(); err != nil {
		t.Fatal(err)
	}
	delivered, err := io.Copy(io.Discard, reader)
	if err != nil || delivered+int64(result.DroppedLogBytes) != int64(blocked+written) {
		t.Fatalf("delivered=%d dropped=%d blocked=%d write=%v", delivered, result.DroppedLogBytes, blocked, err)
	}
}
