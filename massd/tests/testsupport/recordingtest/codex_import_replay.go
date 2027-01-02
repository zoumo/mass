package recordingtest

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

type codexImportReplayFrame struct {
	ID     json.RawMessage
	Method string
	Params map[string]any
	Result json.RawMessage
}

func codexReadOnlyReplay(t *testing.T, material, workspace, nativeID string) (runtime.Config, func(string)) {
	t.Helper()
	readParams := map[string]any{"threadId": nativeID, "includeTurns": false}
	listParams := map[string]any{"threadId": nativeID, "limit": float64(100), "sortDirection": "asc"}
	wanted := make(map[string]string)
	recorded := make(map[string]json.RawMessage)
	readNativeProtocol(t, material, func(direction string, raw json.RawMessage) {
		var frame codexImportReplayFrame
		require.NoError(t, json.Unmarshal(raw, &frame))
		if direction == "c2s" && recorded[frame.Method] == nil {
			switch {
			case frame.Method == "initialize":
				wanted[string(frame.ID)] = frame.Method
			case frame.Method == "thread/read" && reflect.DeepEqual(frame.Params, readParams):
				wanted[string(frame.ID)] = frame.Method
			case frame.Method == "thread/items/list" && reflect.DeepEqual(frame.Params, listParams):
				wanted[string(frame.ID)] = frame.Method
			}
		}
		if direction == "s2c" && wanted[string(frame.ID)] != "" {
			require.NotEmpty(t, frame.Result)
			recorded[wanted[string(frame.ID)]] = frame.Result
			delete(wanted, string(frame.ID))
		}
	})
	require.Len(t, recorded, 3)
	var capturedPage struct {
		Data       []json.RawMessage
		NextCursor json.RawMessage
	}
	require.NoError(t, json.Unmarshal(recorded["thread/items/list"], &capturedPage))
	require.NotEmpty(t, capturedPage.Data)
	require.JSONEq(t, "null", string(capturedPage.NextCursor))
	var initialize, read map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(recorded["initialize"], &initialize))
	require.NoError(t, json.Unmarshal(recorded["thread/read"], &read))
	var thread map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(read["thread"], &thread))
	require.JSONEq(t, `{"type":"notLoaded"}`, string(thread["status"]))
	scratchJSON := func(value string) json.RawMessage {
		data, err := json.Marshal(value)
		require.NoError(t, err)
		return data
	}
	home := filepath.Join(filepath.Dir(workspace), "codex-import-home")
	initialize["codexHome"] = scratchJSON(home)
	thread["cwd"] = scratchJSON(workspace)
	thread["path"] = scratchJSON(filepath.Join(home, "sessions", nativeID+".jsonl"))
	var err error
	read["thread"], err = json.Marshal(thread)
	require.NoError(t, err)
	recorded["thread/read"], err = json.Marshal(read)
	require.NoError(t, err)
	recorded["initialize"], err = json.Marshal(initialize)
	require.NoError(t, err)

	methods := []string{"initialize", "initialized", "thread/read", "thread/items/list", "thread/items/list", "thread/read"}
	params := map[string]map[string]any{"thread/read": readParams, "thread/items/list": listParams}
	outcome := make(chan error, 1)
	var connections atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if connections.Add(1) != 1 {
			http.Error(response, "unexpected second import connection", http.StatusConflict)
			return
		}
		outcome <- serveCodexImportReplay(response, request, methods, params, recorded)
	}))
	t.Cleanup(server.Close)
	return runtime.Config{"connect": map[string]any{"url": "ws" + strings.TrimPrefix(server.URL, "http")}}, func(receipt string) {
		select {
		case err := <-outcome:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("the read-only import connection did not reach EOF")
		}
		require.EqualValues(t, 1, connections.Load())
		writeJSON(t, receipt, map[string]any{"methods": methods, "nativeLaunched": false, "connectionClosed": true})
	}
}

func serveCodexImportReplay(response http.ResponseWriter, request *http.Request, methods []string, params map[string]map[string]any, recorded map[string]json.RawMessage) error {
	socket, err := (&websocket.Upgrader{}).Upgrade(response, request, nil)
	if err != nil {
		return err
	}
	defer socket.Close()
	if err := socket.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return err
	}
	for _, method := range methods {
		var frame codexImportReplayFrame
		if err := socket.ReadJSON(&frame); err != nil {
			return fmt.Errorf("waiting for %s: %w", method, err)
		}
		if frame.Method != method || params[method] != nil && !reflect.DeepEqual(frame.Params, params[method]) {
			return fmt.Errorf("wanted read-only %s, got %s with different parameters or method", method, frame.Method)
		}
		if method == "initialized" {
			if len(frame.ID) != 0 {
				return errors.New("initialized must be a notification")
			}
			continue
		}
		if len(frame.ID) == 0 || string(frame.ID) == "null" {
			return fmt.Errorf("missing request ID for %s", method)
		}
		if err := socket.WriteJSON(map[string]any{"id": frame.ID, "result": recorded[method]}); err != nil {
			return err
		}
	}
	var frame codexImportReplayFrame
	if err := socket.ReadJSON(&frame); err == nil {
		return fmt.Errorf("unexpected extra import request: %q", frame.Method)
	} else if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
		return fmt.Errorf("expected EOF after read-only import methods: %w", err)
	}
	return nil
}
