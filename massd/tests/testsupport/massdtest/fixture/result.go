package fixture

import (
	"context"

	"github.com/zoumo/mass/massd/pkg/client"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func RefV7(ref resource.SessionRef) rpcwire.SessionRefV7 {
	return rpcwire.SessionRefV7{Namespace: ref.Namespace, Name: ref.Name, SessionID: ref.NativeID}
}

func CreateThenPrompt(ctx context.Context, api *client.Client, request resource.Session, input runtime.PromptInput) (rpcwire.SessionV7, rpcwire.PromptReceipt, error) {
	session, err := api.CreateSessionV7(ctx, request)
	if err != nil {
		return session, rpcwire.PromptReceipt{}, err
	}
	receipt, err := api.SendPromptV7(ctx, resource.SessionRef{Namespace: session.Metadata.Namespace, Name: session.Metadata.Name}, input.WithID(), nil)
	return session, receipt, err
}

func SaveResult[T any](target *T) func(T, error) error {
	return func(value T, err error) error {
		if err == nil {
			*target = value
		}
		return err
	}
}

func DiscardResult[T any](_ T, err error) error {
	return err
}
