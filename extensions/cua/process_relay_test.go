package cua_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/zoumo/mass/extensions/cua/internal/processpb"
)

const (
	rpcProcess    = "/cua.env.v1.ProcessService/"
	rpcCapability = "/cua.env.v1.SystemService/GetCapabilities"
	relayAdmin    = "fixture-admin-secret"
	relayAccess   = "fixture-access-secret"
)

type relayProcess struct {
	changed       chan struct{}
	target        string
	info          *pb.ProcessInfo
	output        []byte
	base          int
	writers       map[string]uint64
	exitReadbacks int
}

type attachRecord struct {
	tag    string
	cursor uint64
}

type processRelayFixture struct {
	server    *httptest.Server
	offline   atomic.Bool
	failStart atomic.Bool
	failWrite atomic.Bool
	redirect  atomic.Bool

	mu          sync.Mutex
	processes   map[string]*relayProcess
	ledger      map[string]*pb.ExecRecord
	starts      []*pb.StartProcessRequest
	writes      []*pb.SendInputRequest
	signals     []*pb.SignalProcessRequest
	online      []string
	attachments chan attachRecord
	detached    chan struct{}
}

func (f *processRelayFixture) startRequests() []*pb.StartProcessRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.starts)
}

func (f *processRelayFixture) writeRequests() []*pb.SendInputRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.writes)
}

func newProcessRelay(t *testing.T, static bool) *processRelayFixture {
	f := &processRelayFixture{
		processes:   make(map[string]*relayProcess),
		ledger:      make(map[string]*pb.ExecRecord),
		attachments: make(chan attachRecord, 32),
		detached:    make(chan struct{}, 32),
	}
	root := http.NewServeMux()
	if static {
		root.HandleFunc("/relay/v1/machines", func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "Bearer "+relayAdmin, r.Header.Get("Authorization"))
			f.mu.Lock()
			defer f.mu.Unlock()
			machines := make([]map[string]string, 0, len(f.online))
			for _, id := range f.online {
				machines = append(machines, map[string]string{"id": id})
			}
			assert.NoError(t, json.NewEncoder(w).Encode(machines))
		})
	}
	for _, id := range []string{"first-mac", "second-mac"} {
		prefix := "/m/" + id
		mux := http.NewServeMux()
		mux.Handle(rpcProcess+"StartProcess", connect.NewServerStreamHandler(rpcProcess+"StartProcess",
			func(_ context.Context, req *connect.Request[pb.StartProcessRequest], stream *connect.ServerStream[pb.StartProcessResponse]) error {
				if req.Msg.GetPty() == nil {
					return f.shortCommand(t, id, req.Msg, stream)
				}
				return f.start(t, id, req.Msg, stream)
			}))
		mux.Handle(rpcCapability, connect.NewUnaryHandler(rpcCapability,
			func(_ context.Context, _ *connect.Request[pb.GetCapabilitiesRequest]) (*connect.Response[pb.GetCapabilitiesResponse], error) {
				family := pb.OsFamily_OS_FAMILY_MACOS
				if id == "second-mac" {
					family = pb.OsFamily_OS_FAMILY_WINDOWS
				}
				return connect.NewResponse(&pb.GetCapabilitiesResponse{Os: &pb.OperatingSystem{Family: family}}), nil
			}))
		mux.Handle(rpcProcess+"ConnectProcess", connect.NewServerStreamHandler(rpcProcess+"ConnectProcess",
			func(ctx context.Context, req *connect.Request[pb.ConnectProcessRequest], stream *connect.ServerStream[pb.ConnectProcessResponse]) error {
				return f.attach(ctx, t, id, req.Msg, stream)
			}))
		mux.Handle(rpcProcess+"ListProcesses", connect.NewUnaryHandler(rpcProcess+"ListProcesses",
			func(_ context.Context, req *connect.Request[pb.ListProcessesRequest]) (*connect.Response[pb.ListProcessesResponse], error) {
				return f.list(t, id, req.Msg)
			}))
		mux.Handle(rpcProcess+"SendInput", connect.NewUnaryHandler(rpcProcess+"SendInput",
			func(_ context.Context, req *connect.Request[pb.SendInputRequest]) (*connect.Response[pb.SendInputResponse], error) {
				return f.write(id, req.Msg)
			}))
		mux.Handle(rpcProcess+"SignalProcess", connect.NewUnaryHandler(rpcProcess+"SignalProcess",
			func(_ context.Context, req *connect.Request[pb.SignalProcessRequest]) (*connect.Response[pb.SignalProcessResponse], error) {
				return f.signal(t, id, req.Msg)
			}))
		mux.Handle(rpcProcess+"GetExecRecord", connect.NewUnaryHandler(rpcProcess+"GetExecRecord",
			func(_ context.Context, req *connect.Request[pb.GetExecRecordRequest]) (*connect.Response[pb.GetExecRecordResponse], error) {
				f.mu.Lock()
				defer f.mu.Unlock()
				return connect.NewResponse(&pb.GetExecRecordResponse{Record: f.ledger[req.Msg.GetRequestId()]}), nil
			}))
		root.Handle(prefix+"/", http.StripPrefix(prefix, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "application/grpc-web+proto", r.Header.Get("Content-Type"))
			token := fixtureTokenPrefix + id
			if static {
				token = relayAccess
			}
			assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
			if f.redirect.Load() {
				http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
				return
			}
			if f.offline.Load() {
				// Simulate losing the relay path without changing process state.
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_ = conn.Close()
				return
			}
			mux.ServeHTTP(w, r)
		})))
	}
	gateway := http.NewServeMux()
	gateway.HandleFunc("/unexpected", func(w http.ResponseWriter, _ *http.Request) {
		t.Error("Relay RPC followed a redirect")
		w.WriteHeader(http.StatusInternalServerError)
	})
	gateway.Handle("/cua-relay/", http.StripPrefix("/cua-relay", root))
	f.server = httptest.NewTLSServer(gateway)
	t.Cleanup(f.server.Close)
	return f
}

func (f *processRelayFixture) setOnline(ids ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.online = ids
}

func (f *processRelayFixture) shortCommand(t *testing.T, id string, req *pb.StartProcessRequest, stream *connect.ServerStream[pb.StartProcessResponse]) error {
	f.mu.Lock()
	f.starts = append(f.starts, req)
	f.mu.Unlock()
	assert.True(t, req.GetKillOnDisconnect())
	assert.False(t, req.GetStdin())
	assert.Empty(t, req.GetRequestId())
	config := req.GetConfig()
	if !assert.Len(t, config.GetArgs(), 2) {
		return connect.NewError(connect.CodeInvalidArgument, nil)
	}
	if id == "second-mac" {
		assert.Equal(t, "cmd.exe", config.GetCommand())
		assert.Equal(t, "/C", config.GetArgs()[0])
	} else {
		assert.Equal(t, "/bin/sh", config.GetCommand())
		assert.Equal(t, "-c", config.GetArgs()[0])
	}
	send := func(event *pb.ProcessEvent) error {
		return stream.Send(&pb.StartProcessResponse{Event: event})
	}
	command := config.GetArgs()[1]
	if command == "reject" {
		return connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("bad token %s", relayAccess))
	}
	if err := send(&pb.ProcessEvent{Event: &pb.ProcessEvent_Start{Start: &pb.ProcessStart{Pid: 99}}}); err != nil {
		return err
	}
	out, stderr := id+" output\n", id+" warning\n"
	code := int32(7)
	end := &pb.ProcessEnd{ExitCode: &code}
	var offset uint64
	switch command {
	case "disconnect":
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("lost stream %s", relayAccess))
	case "timeout":
		end = &pb.ProcessEnd{TimedOut: true, Signal: pb.Signal_SIGNAL_KILL}
	case "large":
		out = strings.Repeat("😀", 20_000) + "tail\n"
		stderr = "error " + relayAccess + "\n"
	case "gap":
		offset = 3
	}
	if err := send(&pb.ProcessEvent{Event: &pb.ProcessEvent_Data{Data: &pb.ProcessData{
		Offset: offset, Output: &pb.ProcessData_Stdout{Stdout: []byte(out)},
	}}}); err != nil {
		return err
	}
	if err := send(&pb.ProcessEvent{Event: &pb.ProcessEvent_Data{Data: &pb.ProcessData{
		Offset: offset + uint64(len(out)), Output: &pb.ProcessData_Stderr{Stderr: []byte(stderr)},
	}}}); err != nil {
		return err
	}
	return send(&pb.ProcessEvent{Event: &pb.ProcessEvent_End{End: end}})
}

func (f *processRelayFixture) start(t *testing.T, id string, req *pb.StartProcessRequest, stream *connect.ServerStream[pb.StartProcessResponse]) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.NotEmpty(t, req.GetRequestId())
	assert.True(t, req.GetStdin())
	assert.NotNil(t, req.GetPty())
	assert.False(t, req.GetKillOnDisconnect())
	f.starts = append(f.starts, req)
	tag := req.GetTag()
	process := f.processes[tag]
	deduplicated := process != nil
	if process == nil {
		process = &relayProcess{
			changed: make(chan struct{}),
			target:  id,
			info: &pb.ProcessInfo{
				Tag: tag, Pid: uint32(len(f.processes) + 10),
				Pty: true, State: pb.ProcessState_PROCESS_STATE_RUNNING,
			},
			output:  append([]byte(req.GetConfig().GetArgs()[0]), 0xff, 0),
			writers: make(map[string]uint64),
		}
		f.processes[tag] = process
	}
	if f.failStart.Swap(false) {
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("relay dropped start reply containing %s%s", fixtureTokenPrefix, id))
	}
	event := process.startEvent()
	start := event.GetStart()
	start.RequestId = req.GetRequestId()
	start.Deduplicated = deduplicated
	return stream.Send(&pb.StartProcessResponse{Event: event})
}

func (p *relayProcess) startEvent() *pb.ProcessEvent {
	return &pb.ProcessEvent{Event: &pb.ProcessEvent_Start{Start: &pb.ProcessStart{
		Tag: p.info.GetTag(), Pid: p.info.GetPid(), ScrollbackStartOffset: uint64(p.base), OutputEndOffset: uint64(len(p.output)),
	}}}
}

func (f *processRelayFixture) list(t *testing.T, id string, req *pb.ListProcessesRequest) (*connect.Response[pb.ListProcessesResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.True(t, req.GetIncludeExited())
	process := f.processes[req.GetTagPrefix()]
	if process == nil {
		return connect.NewResponse(&pb.ListProcessesResponse{}), nil
	}
	if process.target != id {
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	if process.info.GetEnd() != nil {
		process.exitReadbacks++
	}
	return connect.NewResponse(&pb.ListProcessesResponse{Processes: []*pb.ProcessInfo{{
		Pid: process.info.GetPid(), Tag: process.info.GetTag(), Pty: true, State: process.info.GetState(), End: process.info.GetEnd(),
		ScrollbackStartOffset: uint64(process.base), OutputEndOffset: uint64(len(process.output)),
	}}}), nil
}

func (f *processRelayFixture) attach(ctx context.Context, t *testing.T, id string, req *pb.ConnectProcessRequest, stream *connect.ServerStream[pb.ConnectProcessResponse]) error {
	f.mu.Lock()
	process := f.processes[req.GetProcess().GetTag()]
	if process == nil || process.target != id {
		f.mu.Unlock()
		return connect.NewError(connect.CodeNotFound, nil)
	}
	cursor := req.GetReplayFromOffset()
	assert.NotNil(t, req.ReplayFromOffset, "explicit offset is required even for zero")
	startEvent := process.startEvent()
	f.attachments <- attachRecord{process.info.GetTag(), cursor}
	f.mu.Unlock()
	if err := stream.Send(&pb.ConnectProcessResponse{Event: startEvent}); err != nil {
		return err
	}

	for {
		f.mu.Lock()
		offset := max(int(cursor), process.base)
		data := bytes.Clone(process.output[offset:])
		end, changed := process.info.GetEnd(), process.changed
		f.mu.Unlock()
		if len(data) > 0 {
			event := &pb.ProcessEvent{Event: &pb.ProcessEvent_Data{Data: &pb.ProcessData{
				Offset: uint64(offset), Output: &pb.ProcessData_Pty{Pty: data},
			}}}
			if err := stream.Send(&pb.ConnectProcessResponse{Event: event}); err != nil {
				return err
			}
			cursor = uint64(offset + len(data))
		}
		if end != nil {
			event := &pb.ProcessEvent{Event: &pb.ProcessEvent_End{End: end}}
			return stream.Send(&pb.ConnectProcessResponse{Event: event})
		}
		select {
		case <-ctx.Done():
			if startEvent.GetStart().GetOutputEndOffset() == req.GetReplayFromOffset() {
				f.detached <- struct{}{}
			}
			return ctx.Err()
		case <-changed:
		}
	}
}

func (f *processRelayFixture) write(id string, req *pb.SendInputRequest) (*connect.Response[pb.SendInputResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	process := f.processes[req.GetProcess().GetTag()]
	if process == nil || process.target != id {
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	f.writes = append(f.writes, req)
	if string(req.GetInput().GetPty()) == "delivery-error" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, nil)
	}
	last, sequence := process.writers[req.GetWriterId()], req.GetSequence()
	reply := &pb.SendInputResponse{AppliedSequence: sequence}
	switch {
	case last == sequence:
		reply.Duplicate = true
	case last+1 != sequence:
		return nil, connect.NewError(connect.CodeFailedPrecondition, nil)
	default:
		process.writers[req.GetWriterId()] = sequence
		if sequence == 1 {
			process.output = append(process.output, "one\r\n"...)
			process.notifyOutput()
		} else {
			process.output = append(process.output, "done\r\n"...)
			code := int32(37)
			f.exit(process, &pb.ProcessEnd{ExitCode: &code})
		}
	}
	if f.failWrite.Swap(false) {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("relay dropped write reply containing %s%s", fixtureTokenPrefix, id))
	}
	return connect.NewResponse(reply), nil
}

func (f *processRelayFixture) signal(t *testing.T, id string, req *pb.SignalProcessRequest) (*connect.Response[pb.SignalProcessResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	process := f.processes[req.GetProcess().GetTag()]
	if process == nil || process.target != id {
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	assert.True(t, req.GetProcessGroup())
	f.signals = append(f.signals, req)
	f.exit(process, &pb.ProcessEnd{Signal: req.GetSignal()})
	return connect.NewResponse(&pb.SignalProcessResponse{}), nil
}

func (f *processRelayFixture) exit(process *relayProcess, end *pb.ProcessEnd) {
	process.info.State = pb.ProcessState_PROCESS_STATE_EXITED
	process.info.End = end
	process.notifyOutput()
	tag := process.info.GetTag()
	f.ledger[tag] = &pb.ExecRecord{RequestId: tag, State: pb.ExecState_EXEC_STATE_EXITED, End: end}
}

func (p *relayProcess) notifyOutput() {
	close(p.changed)
	p.changed = make(chan struct{})
}

func ptyCall(t *testing.T, ctx context.Context, session *mcp.ClientSession, tool string, args map[string]any) map[string]any {
	t.Helper()
	reply, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	require.NoError(t, err)
	require.False(t, reply.IsError, "%s: %v", tool, reply.Content[0].(*mcp.TextContent).Text)
	data, ok := reply.StructuredContent.(map[string]any)
	require.True(t, ok, "%s: %v", tool, reply)
	return data
}

func ptyCallError(t *testing.T, ctx context.Context, session *mcp.ClientSession, tool string, args map[string]any, want string) {
	t.Helper()
	reply, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	require.NoError(t, err)
	require.True(t, reply.IsError, "%s: %v", tool, reply)
	content := reply.Content[0].(*mcp.TextContent).Text
	assert.Contains(t, content, want)
	assert.NotContains(t, content, fixtureTokenPrefix)
	assert.NotContains(t, content, relayAccess)
}
