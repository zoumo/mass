package cua

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	pb "github.com/zoumo/mass/extensions/cua/internal/processpb"
)

const processServiceName = "cua.env.v1.ProcessService"

type processClient struct {
	*computer
	http   *http.Client
	start  *connect.Client[pb.StartProcessRequest, pb.StartProcessResponse]
	attach *connect.Client[pb.ConnectProcessRequest, pb.ConnectProcessResponse]
	list   *connect.Client[pb.ListProcessesRequest, pb.ListProcessesResponse]
	input  *connect.Client[pb.SendInputRequest, pb.SendInputResponse]
	signal *connect.Client[pb.SignalProcessRequest, pb.SignalProcessResponse]
	record *connect.Client[pb.GetExecRecordRequest, pb.GetExecRecordResponse]
}

func newProcessHTTPClient(caFile string) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if caFile != "" {
		certs, err := os.ReadFile(caFile)
		if err != nil {
			return nil, errors.New("cannot read the Cua CA file")
		}
		roots, err := x509.SystemCertPool()
		if err != nil {
			return nil, errors.New("cannot load the system CA certificates")
		}
		if !roots.AppendCertsFromPEM(certs) {
			return nil, errors.New("no PEM certificate found in the Cua CA file")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

func newProcessClient(client *http.Client, target *computer) *processClient {
	endpoint := func(method string) string {
		return target.url.JoinPath(processServiceName, method).String()
	}
	option := connect.WithGRPCWeb()
	return &processClient{
		computer: target,
		http:     client,
		start:    connect.NewClient[pb.StartProcessRequest, pb.StartProcessResponse](client, endpoint("StartProcess"), option, connect.WithReadMaxBytes(shortCommandMaxMessage)),
		attach:   connect.NewClient[pb.ConnectProcessRequest, pb.ConnectProcessResponse](client, endpoint("ConnectProcess"), option),
		list:     connect.NewClient[pb.ListProcessesRequest, pb.ListProcessesResponse](client, endpoint("ListProcesses"), option),
		input:    connect.NewClient[pb.SendInputRequest, pb.SendInputResponse](client, endpoint("SendInput"), option),
		signal:   connect.NewClient[pb.SignalProcessRequest, pb.SignalProcessResponse](client, endpoint("SignalProcess"), option),
		record:   connect.NewClient[pb.GetExecRecordRequest, pb.GetExecRecordResponse](client, endpoint("GetExecRecord"), option),
	}
}

func (c *processClient) shell(ctx context.Context) (command, flag string, err error) {
	endpoint := c.url.JoinPath("cua.env.v1.SystemService", "GetCapabilities").String()
	client := connect.NewClient[pb.GetCapabilitiesRequest, pb.GetCapabilitiesResponse](
		c.http, endpoint, connect.WithGRPCWeb(), connect.WithReadMaxBytes(shortCommandMaxMessage),
	)
	reply, err := client.CallUnary(ctx, processRequest(c, &pb.GetCapabilitiesRequest{}))
	if err != nil {
		return "", "", cuaRPCError(ctx, "SystemService GetCapabilities", err)
	}
	if reply.Msg.GetOs().GetFamily() == pb.OsFamily_OS_FAMILY_WINDOWS {
		return "cmd.exe", "/C", nil
	}
	return "/bin/sh", "-c", nil
}

func processSignalName(end *pb.ProcessEnd) string {
	switch {
	case end.GetSignalName() != "":
		return end.GetSignalName()
	case end.GetSignal() != pb.Signal_SIGNAL_UNSPECIFIED:
		return strings.TrimPrefix(end.GetSignal().String(), "SIGNAL_")
	case end.GetSignalNumber() != 0:
		return strconv.Itoa(int(end.GetSignalNumber()))
	default:
		return ""
	}
}

func processRequest[T any](client *processClient, message *T) *connect.Request[T] {
	req := connect.NewRequest(message)
	req.Header().Set("Authorization", "Bearer "+client.token)
	return req
}

func processRPCError(ctx context.Context, method string, err error) error {
	return cuaRPCError(ctx, "ProcessService "+method, err)
}

func cuaRPCError(ctx context.Context, operation string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if connect.IsWireError(err) {
		// Upstream status text can contain arguments, local paths or credentials.
		return fmt.Errorf("%s failed (%s)", operation, connect.CodeOf(err))
	}
	return fmt.Errorf("%s failed at the relay or transport (%s)", operation, connect.CodeOf(err))
}
