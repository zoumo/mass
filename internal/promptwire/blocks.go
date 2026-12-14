package promptwire

import (
	"encoding/json"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
)

// Blocks decodes the closed content-block shape used by MASS request boundaries.
// The SDK validates the selected branch and its values.
type Blocks []events.ContentBlock

func (b *Blocks) UnmarshalJSON(data []byte) error {
	var fields []blockFields
	if err := rpcwire.DecodeStrict(data, &fields); err != nil {
		return err
	}
	var blocks []events.ContentBlock
	if err := json.Unmarshal(data, &blocks); err != nil {
		return err
	}
	*b = blocks
	return nil
}

type blockFields struct {
	Type        json.RawMessage          `json:"type"`
	Text        json.RawMessage          `json:"text"`
	Data        json.RawMessage          `json:"data"`
	MIMEType    json.RawMessage          `json:"mimeType"`
	URI         json.RawMessage          `json:"uri"`
	Name        json.RawMessage          `json:"name"`
	Title       json.RawMessage          `json:"title"`
	Description json.RawMessage          `json:"description"`
	Size        json.RawMessage          `json:"size"`
	Icons       []events.ResourceIcon    `json:"icons"`
	Resource    *events.EmbeddedResource `json:"resource"`
	Annotations *events.Annotations      `json:"annotations"`
}
