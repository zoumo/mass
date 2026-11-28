package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/sys/unix"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

const smallReceiveBuffer = 1024

type slowWatch struct {
	conn *websocket.Conn
	id   string
}

type slowResult struct {
	Outcome                       string `json:"outcome"`
	FramesReadAfterPause          int    `json:"buffered_events_read_after_pause,omitempty"`
	CloseCode                     int    `json:"websocket_close_code,omitempty"`
	Code                          string `json:"code,omitempty"`
	Reason                        string `json:"reason,omitempty"`
	IndependentSessionsDuringPeak int    `json:"independent_sessions_completed_during_pause"`
	RecoveryWorkCompleted         int    `json:"fresh_work_completed_after_downshift"`
}

type rpcFrame struct {
	ID     int             `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Params json.RawMessage `json:"params"`
	Error  json.RawMessage `json:"error"`
}

func openSlowWatch(ctx context.Context, url string, ref resource.SessionRef) (_ *slowWatch, resultErr error) {
	// Set the receive buffer before connecting so this independent observer
	// creates backpressure at the daemon's actual WebSocket write boundary.
	netDialer := net.Dialer{Control: func(_, _ string, conn syscall.RawConn) error {
		var optionErr error
		if err := conn.Control(func(fd uintptr) {
			optionErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, smallReceiveBuffer)
		}); err != nil {
			return err
		}
		return optionErr
	}}
	dialer := websocket.Dialer{NetDialContext: netDialer.DialContext}
	conn, response, err := dialer.DialContext(ctx, url, nil)
	if response != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			_ = conn.Close()
		}
	}()
	deadline, _ := ctx.Deadline()
	if err := conn.SetReadDeadline(deadline); err != nil {
		return nil, err
	}
	if err := conn.SetWriteDeadline(deadline); err != nil {
		return nil, err
	}
	if _, err := askObserver(conn, 1, "initialize", rpcwire.InitializeParams{ProtocolVersion: rpcwire.Version}); err != nil {
		return nil, err
	}
	result, err := askObserver(conn, 2, "session.subscribe", map[string]any{"session": ref})
	if err != nil {
		return nil, err
	}
	var ready struct {
		SubscriptionID string `json:"subscriptionId"`
	}
	if err := json.Unmarshal(result, &ready); err != nil {
		return nil, err
	}
	if ready.SubscriptionID == "" {
		return nil, errors.New("slow subscriber did not receive a subscription identity")
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		return nil, err
	}
	return &slowWatch{conn: conn, id: ready.SubscriptionID}, nil
}

func askObserver(conn *websocket.Conn, id int, method string, params any) (json.RawMessage, error) {
	err := conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	var frame rpcFrame
	if err := conn.ReadJSON(&frame); err != nil {
		return nil, err
	}
	if frame.ID != id || frame.Error != nil || frame.Result == nil {
		return nil, fmt.Errorf("unexpected %s response for slow subscriber", method)
	}
	return frame.Result, nil
}

func (w *slowWatch) readTermination(ctx context.Context) (slowResult, error) {
	result := slowResult{Outcome: "not_observed"}
	deadline, _ := ctx.Deadline()
	if err := w.conn.SetReadDeadline(deadline); err != nil {
		return result, err
	}
	for {
		var frame rpcFrame
		if err := w.conn.ReadJSON(&frame); err != nil {
			var closeErr *websocket.CloseError
			if errors.As(err, &closeErr) && (closeErr.Code == websocket.CloseInternalServerErr ||
				closeErr.Code == websocket.CloseAbnormalClosure) {
				result.Outcome = "abnormal_transport_closure"
				result.CloseCode = closeErr.Code
				return result, nil
			}
			return result, fmt.Errorf("slow subscriber did not expose the expected abnormal termination: %w", err)
		}
		var notice struct {
			SubscriptionID string                  `json:"subscriptionId"`
			Error          *runtime.OperationError `json:"error,omitempty"`
		}
		if err := json.Unmarshal(frame.Params, &notice); err != nil {
			return result, err
		}
		if notice.SubscriptionID != w.id {
			return result, errors.New("unexpected slow subscription identity")
		}
		switch frame.Method {
		case "session.event":
			result.FramesReadAfterPause++
		case "subscription.closed":
			if notice.Error != nil {
				result.Code, result.Reason = notice.Error.Code, notice.Error.Reason
			}
			if result.Code != "resource_exhausted" || result.Reason != "slow_subscriber" {
				return result, errors.New("unexpected slow subscription terminal result")
			}
			result.Outcome = "subscription_overflow"
			return result, nil
		default:
			return result, fmt.Errorf("unexpected slow subscriber notification %q", frame.Method)
		}
	}
}
