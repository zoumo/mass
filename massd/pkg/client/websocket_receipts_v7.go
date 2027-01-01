package client

import (
	"context"
	"encoding/json"
	"errors"
	"unicode/utf8"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type ReceiptError struct {
	Operation *runtime.OperationError
	Receipt   any
}

func (err *ReceiptError) Error() string { return err.Operation.Error() }

func (err *ReceiptError) Unwrap() error { return err.Operation }

type sessionRefV7Params struct {
	SessionRef rpcwire.SessionRefV7 `json:"sessionRef"`
}

func validateSessionRefV7(ref rpcwire.SessionRefV7) error {
	if ref.SessionID != "" && resource.ValidateSessionID(ref.SessionID) != nil {
		return invalid()
	}
	_, err := encodeSessionRefV7(resource.SessionRef{Namespace: ref.Namespace, Name: ref.Name, NativeID: ref.SessionID})
	return err
}

func (c *Client) InjectV7(ctx context.Context, ref rpcwire.SessionRefV7, content []events.ContentBlock, out any) error {
	if err := validateSessionRefV7(ref); err != nil {
		return err
	}
	input, err := runtime.CopyInput(runtime.Input{Content: content})
	if err != nil {
		return invalid()
	}
	params := struct {
		sessionRefV7Params
		Content []events.ContentBlock `json:"content"`
	}{sessionRefV7Params{SessionRef: ref}, input.Content}
	return c.callReceiptV7(ctx, "session/inject", params, out, new(rpcwire.InjectReceipt))
}

func (c *Client) AnswerV7(ctx context.Context, ref rpcwire.SessionRefV7, interaction string, answer, out any) error {
	if err := validateSessionRefV7(ref); err != nil {
		return err
	}
	if interaction == "" || !utf8.ValidString(interaction) || events.CheckDynamicJSON(answer) != nil {
		return invalid()
	}
	encoded, err := json.Marshal(answer)
	if err != nil {
		return err
	}
	params := struct {
		sessionRefV7Params
		Interaction string          `json:"interaction"`
		Answer      json.RawMessage `json:"answer"`
	}{sessionRefV7Params{SessionRef: ref}, interaction, encoded}
	return c.callReceiptV7(ctx, "session/answer", params, out, new(rpcwire.AnswerReceipt))
}

func (c *Client) CancelV7(ctx context.Context, ref rpcwire.SessionRefV7, out any) error {
	if err := validateSessionRefV7(ref); err != nil {
		return err
	}
	return c.callReceiptV7(ctx, "session/cancel", sessionRefV7Params{SessionRef: ref}, out, new(rpcwire.CancelReceipt))
}

func (c *Client) SetSessionConfigV7(ctx context.Context, ref rpcwire.SessionRefV7, change runtime.ConfigChange, out any) error {
	if err := validateSessionRefV7(ref); err != nil {
		return err
	}
	if runtime.ValidateConfigChange(change) != nil {
		return invalid()
	}
	params := struct {
		sessionRefV7Params
		Change runtime.ConfigChange `json:"change"`
	}{sessionRefV7Params{SessionRef: ref}, change}
	return c.callReceiptV7(ctx, "session/setConfig", params, out, new(rpcwire.ConfigReceipt))
}

func (c *Client) callReceiptV7(ctx context.Context, method string, params, out, receipt any) error {
	var rawResult, rawReceipt json.RawMessage
	err := c.callWith(ctx, method, params, &rawResult, true, &rawReceipt)
	if decodeErr := decodeWorkReceipt(rawResult, out); decodeErr != nil {
		return errors.Join(err, decodeErr)
	}
	operation, ok := errors.AsType[*runtime.OperationError](err)
	if !ok || len(rawReceipt) == 0 {
		return err
	}
	if decodeErr := rpcwire.DecodeFixed(rawReceipt, receipt); decodeErr != nil {
		return errors.Join(err, decodeErr)
	}
	return &ReceiptError{Operation: operation, Receipt: receipt}
}
