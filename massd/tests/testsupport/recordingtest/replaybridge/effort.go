package replaybridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer/rawjson"
)

// NewEffortObservation reads the same native connection that massd updates.
// It holds the original success until the observation returns so that the
// read is captured before massd can submit the next input.
func NewEffortObservation() *EffortObservation {
	return &EffortObservation{nativeInput: make(chan *effortWriter, 1)}
}

type EffortObservation struct {
	nativeInput chan *effortWriter
	updateID    atomic.Pointer[string]
}

type effortWriter struct {
	mu          sync.Mutex
	destination io.Writer
}

func (w *effortWriter) Write(line []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.destination.Write(line)
}

func (o *EffortObservation) ForwardInput(source io.Reader, destination io.Writer) error {
	native := &effortWriter{destination: destination}
	o.nativeInput <- native
	input := ProtocolLines(source)
	for input.Scan() {
		frame, err := rawjson.Parse(input.Bytes())
		if err != nil {
			return err
		}
		request, _ := frame.Member("request")
		settings, _ := request.Member("settings")
		if _, effort := settings.Member("effortLevel"); effort && effortField(request, "subtype") == "apply_flag_settings" {
			id := effortField(frame, "request_id")
			if id == "" || !o.updateID.CompareAndSwap(nil, &id) {
				return errors.New("expected a single native effort update with a request ID")
			}
		}
		if _, err := fmt.Fprintln(native, string(input.Bytes())); err != nil {
			return err
		}
	}
	return input.Err()
}

func (o *EffortObservation) ForwardOutput(source io.Reader, destination io.Writer) error {
	var ack []byte
	var readID string
	var readIssued bool
	output := ProtocolLines(source)
	for output.Scan() {
		frame, err := rawjson.Parse(output.Bytes())
		if err != nil {
			return err
		}
		response, _ := frame.Member("response")
		id := effortField(response, "request_id")
		line := output.Bytes()
		switch updateID := o.updateID.Load(); {
		case updateID != nil && id == *updateID && effortField(response, "subtype") == "success":
			if readIssued {
				return errors.New("duplicate native effort acknowledgement")
			}
			readIssued = true
			readID = "mass-effort-readback-" + id
			native := <-o.nativeInput
			request := map[string]any{
				"type": "control_request", "request_id": readID,
				"request": map[string]string{"subtype": "get_settings"},
			}
			if err := json.NewEncoder(native).Encode(request); err != nil {
				return err
			}
			ack = append([]byte(nil), line...)
			continue
		case readID != "" && id == readID:
			// The native transcript retains the response, including errors.
			// Only the original setter acknowledgement belongs to massd.
			line, ack, readID = ack, nil, ""
		}
		if _, err := fmt.Fprintln(destination, string(line)); err != nil {
			return err
		}
	}
	if ack != nil {
		return errors.Join(output.Err(), errors.New("native effort settings response missing at EOF"))
	}
	return output.Err()
}

func effortField(value rawjson.Value, key string) string {
	member, _ := value.Member(key)
	result, _ := member.String()
	return result
}
