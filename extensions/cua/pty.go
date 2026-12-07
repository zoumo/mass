package cua

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	pb "github.com/zoumo/mass/extensions/cua/internal/processpb"
)

const (
	ptyRPCTimeout     = 10 * time.Second
	ptyCleanupTimeout = 5 * time.Second
)

var errPTYLost = errors.New("PTY process has been lost or its retained output has expired")

var ErrPTYHandleUnavailable = errors.New("unknown PTY handle for this binding")

type PTYState struct {
	relay   *StaticRelay
	mu      sync.Mutex
	starts  map[string]*ptyProcess
	handles map[string]*ptyProcess
}

type ptyProcess struct {
	client *processClient
	handle string
	tag    string
	argv   []string
	cwd    string

	startMu        sync.Mutex
	startAttempted bool
	startConfirmed bool
	startFailure   error

	inputMu sync.Mutex
	input   ptyInputState
}

func (relay *StaticRelay) NewPTYState() *PTYState {
	return &PTYState{
		relay:   relay,
		starts:  make(map[string]*ptyProcess),
		handles: make(map[string]*ptyProcess),
	}
}

func (s *PTYState) prepareStart(ctx context.Context, args ptyStartInput, target *computer) (*ptyProcess, error) {
	// A retry must keep the original target even if the directory changed.
	s.mu.Lock()
	existing := s.starts[args.OperationID]
	s.mu.Unlock()
	if existing != nil {
		return existing, nil
	}
	if target == nil {
		var err error
		target, err = s.relay.resolveComputer(ctx, args.ComputerID)
		if err != nil {
			return nil, err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if process := s.starts[args.OperationID]; process != nil {
		return process, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	handle := uuid.NewString()
	process := &ptyProcess{
		client: newProcessClient(s.relay.client, target),
		handle: handle,
		tag:    "mass-pty-" + handle,
		argv:   args.Argv,
		cwd:    args.CWD,
	}
	s.starts[args.OperationID] = process
	return process, nil
}

func (s *PTYState) start(ctx context.Context, args ptyStartInput, target *computer, release func(bool)) (ptyStartResult, error) {
	valid := false
	defer func() { release(valid) }()
	process, err := s.prepareStart(ctx, args, target)
	if err != nil {
		return ptyStartResult{}, err
	}
	if args.ComputerID != nil && *args.ComputerID != process.client.id {
		return ptyStartResult{}, errors.New("operation_id already identifies a start on a different computer")
	}
	if !slices.Equal(process.argv, args.Argv) || process.cwd != args.CWD {
		return ptyStartResult{}, errors.New("operation_id already identifies a start with different argv or cwd")
	}
	valid = true
	process.startMu.Lock()
	defer process.startMu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, ptyRPCTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return ptyStartResult{}, err
	}
	if process.startFailure != nil {
		return ptyStartResult{}, process.startFailure
	}
	if !process.startConfirmed {
		if err := process.start(ctx); err != nil {
			return ptyStartResult{}, err
		}
	}
	info, err := process.lookup(ctx)
	if err != nil {
		return ptyStartResult{}, err
	}
	status, err := process.status(info)
	if err != nil {
		return ptyStartResult{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.handles[process.handle] = process
	return ptyStartResult{Handle: process.handle, Cursor: 0, ptyStatus: status}, nil
}

func (p *ptyProcess) start(ctx context.Context) error {
	// Each attempt uses the same tag and durable exec-ledger request ID.
	req := processRequest(p.client, &pb.StartProcessRequest{
		Config:    &pb.ProcessConfig{Command: p.argv[0], Args: p.argv[1:], Cwd: p.cwd},
		Pty:       &pb.PtyConfig{Size: &pb.PtySize{Cols: 100, Rows: 24}},
		Tag:       p.tag,
		Stdin:     true,
		RequestId: p.tag,
	})
	p.startAttempted = true
	if err := p.receiveStart(ctx, req); err != nil {
		if p.startFailure != nil {
			return p.startFailure
		}
		return fmt.Errorf("PTY start outcome unknown; retry pty_start with the same operation_id, argv and cwd: %w", err)
	}
	return nil
}

func (p *ptyProcess) receiveStart(ctx context.Context, req *connect.Request[pb.StartProcessRequest]) error {
	stream, err := p.client.start.CallServerStream(ctx, req)
	if err != nil {
		return processRPCError(ctx, "StartProcess", err)
	}
	defer stream.Close()
	if !stream.Receive() {
		return missingProcessEvent(ctx, "StartProcess", stream.Err())
	}
	start := stream.Msg().GetEvent().GetStart()
	if start.GetRequestId() != p.tag {
		return errors.New("unexpected PTY start identity from Cua")
	}
	if start.GetDeduplicated() && start.GetTag() == "" && start.GetPid() != 0 {
		// A ledger-only replay has no attachable process tag.
		p.startFailure = errPTYLost
		return p.startFailure
	}
	if start.GetPid() == 0 {
		if start.GetTag() != p.tag && !start.GetDeduplicated() {
			return errors.New("unexpected PTY tag from Cua")
		}
		if !stream.Receive() {
			return missingProcessEvent(ctx, "StartProcess", stream.Err())
		}
		if end := stream.Msg().GetEvent().GetEnd(); end != nil {
			p.startFailure = p.processEndError(end)
			if p.startFailure == nil {
				p.startFailure = errors.New("PTY process did not start")
			}
			return p.startFailure
		}
		return errors.New("missing PTY start failure details from Cua")
	}
	if start.GetTag() != p.tag {
		return errors.New("unexpected PTY tag from Cua")
	}
	p.startConfirmed = true
	return nil
}

func (s *PTYState) HasHandle(handle string) bool {
	return s.process(handle) != nil
}

func (s *PTYState) process(handle string) *ptyProcess {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handles[handle]
}

func (p *ptyProcess) selector() *pb.ProcessSelector {
	return &pb.ProcessSelector{Selector: &pb.ProcessSelector_Tag{Tag: p.tag}}
}

func (p *ptyProcess) lookup(ctx context.Context) (*pb.ProcessInfo, error) {
	req := processRequest(p.client, &pb.ListProcessesRequest{TagPrefix: p.tag, IncludeExited: true})
	res, err := p.client.list.CallUnary(ctx, req)
	if err != nil {
		return nil, processRPCError(ctx, "ListProcesses", err)
	}
	for _, info := range res.Msg.GetProcesses() {
		if info.GetTag() == p.tag && info.GetPty() {
			return info, nil
		}
	}
	return nil, errPTYLost
}

func (p *ptyProcess) signal(ctx context.Context, signal pb.Signal) error {
	req := processRequest(p.client, &pb.SignalProcessRequest{
		Process: p.selector(), Signal: signal, ProcessGroup: true,
	})
	_, err := p.client.signal.CallUnary(ctx, req)
	if err != nil {
		if connect.IsWireError(err) && connect.CodeOf(err) == connect.CodeNotFound {
			return errPTYLost
		}
		return processRPCError(ctx, "SignalProcess", err)
	}
	return nil
}

func (p *ptyProcess) stop(ctx context.Context) (ptyStopResult, error) {
	ctx, cancel := context.WithTimeout(ctx, ptyRPCTimeout)
	defer cancel()
	info, err := p.lookup(ctx)
	if err != nil {
		return ptyStopResult{}, err
	}
	status, err := p.status(info)
	if err != nil || status.State == "exited" {
		return ptyStopResult{ptyStatus: status}, err
	}
	if err := p.signal(ctx, pb.Signal_SIGNAL_TERM); err != nil {
		// The process may have exited between the lookup and the signal.
		if info, lookupErr := p.lookup(ctx); lookupErr == nil && info.GetEnd() != nil {
			status, lookupErr = p.status(info)
			return ptyStopResult{ptyStatus: status}, lookupErr
		}
		return ptyStopResult{}, err
	}
	return ptyStopResult{SignalSent: true}, nil
}

// Close attempts to confirm exit of every dispatched start. The owner must
// stop admission and drain tool calls before closing this state.
func (s *PTYState) Close(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, ptyCleanupTimeout)
	defer cancel()
	results := make(chan error, len(s.starts))
	for _, process := range s.starts {
		go func() {
			err := process.cleanup(ctx)
			if err != nil {
				err = fmt.Errorf("PTY cleanup on %s for handle %s: %w", process.client.id, process.handle, err)
			}
			results <- err
		}()
	}
	var err error
	for range s.starts {
		err = errors.Join(err, <-results)
	}
	return err
}

func (p *ptyProcess) cleanup(ctx context.Context) error {
	if !p.startAttempted {
		return nil
	}
	info, err := p.lookup(ctx)
	if errors.Is(err, errPTYLost) {
		return p.cleanupRecord(ctx)
	}
	if err != nil {
		return err
	}
	if info.GetState() == pb.ProcessState_PROCESS_STATE_EXITED {
		return p.confirmExit(ctx, info)
	}
	signalErr := p.signal(ctx, pb.Signal_SIGNAL_KILL)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		info, err := p.lookup(ctx)
		switch {
		case errors.Is(err, errPTYLost):
			return p.cleanupRecord(ctx)
		case err != nil:
			return errors.Join(signalErr, err)
		case info.GetState() == pb.ProcessState_PROCESS_STATE_EXITED:
			return p.confirmExit(ctx, info)
		case signalErr != nil:
			return signalErr
		}
		select {
		case <-ctx.Done():
			return errors.New("PTY exit could not be confirmed")
		case <-ticker.C:
		}
	}
}

func (p *ptyProcess) confirmExit(ctx context.Context, info *pb.ProcessInfo) error {
	if info.GetEnd() == nil || info.GetEnd().GetLost() {
		return p.cleanupRecord(ctx)
	}
	return nil
}

func (p *ptyProcess) cleanupRecord(ctx context.Context) error {
	req := processRequest(p.client, &pb.GetExecRecordRequest{RequestId: p.tag})
	reply, err := p.client.record.CallUnary(ctx, req)
	if err != nil {
		return processRPCError(ctx, "GetExecRecord", err)
	}
	record := reply.Msg.GetRecord()
	if record.GetState() == pb.ExecState_EXEC_STATE_EXITED && !record.GetEnd().GetLost() {
		return nil
	}
	return errors.New("PTY process is missing and its exit could not be confirmed")
}

func missingProcessEvent(ctx context.Context, method string, err error) error {
	if err != nil {
		return processRPCError(ctx, method, err)
	}
	return fmt.Errorf("ProcessService %s stream ended before the expected event", method)
}
