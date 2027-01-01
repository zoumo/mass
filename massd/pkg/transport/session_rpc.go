package transport

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type objectCreateMetadataRPC struct {
	Namespace   json.RawMessage `json:"namespace"`
	Name        json.RawMessage `json:"name"`
	Annotations json.RawMessage `json:"annotations"`
	Labels      json.RawMessage `json:"labels"`
}
type pageRPC struct {
	After json.RawMessage `json:"after"`
	Limit json.RawMessage `json:"limit"`
}
type sessionConfigChangeRPC struct {
	ID    json.RawMessage `json:"id"`
	Value json.RawMessage `json:"value"`
}

func decodeConfigString(raw json.RawMessage) (string, error) {
	value, err := decodeJSONString(raw)
	if err != nil || !runtime.ValidConfigStringJSON(bytes.TrimSpace(raw)) {
		return "", errInvalidRPCParams
	}
	return value, nil
}

func decodeOpenJSON(raw json.RawMessage) (any, error) {
	var value any
	if rpcwire.DecodeStrict(bytes.TrimSpace(raw), &value) != nil || events.CheckDynamicJSON(value) != nil {
		return nil, errInvalidRPCParams
	}
	return value, nil
}

func validateDisableNativeEvents(fields map[string]json.RawMessage) error {
	const name = "disableNativeEvents"
	if bytes.Equal(fields[name], []byte("null")) {
		return errInvalidRPCParams
	}
	// encoding/json accepts case-insensitive aliases for struct fields.
	for field := range fields {
		if field != name && strings.EqualFold(field, name) {
			return errInvalidRPCParams
		}
	}
	return nil
}

func decodeObjectMetadata(raw json.RawMessage) (resource.Metadata, error) {
	if rpcwire.ValidateLossless(raw) != nil {
		return resource.Metadata{}, errInvalidRPCParams
	}
	var wire objectCreateMetadataRPC
	if decodeObject(raw, &wire) != nil {
		return resource.Metadata{}, errInvalidRPCParams
	}
	return objectMetadataFromRPC(wire)
}

func objectMetadataFromRPC(wire objectCreateMetadataRPC) (resource.Metadata, error) {
	name, err := decodeJSONString(wire.Name)
	if err != nil {
		return resource.Metadata{}, err
	}
	namespace := ""
	if len(wire.Namespace) != 0 {
		namespace, err = decodeJSONString(wire.Namespace)
		if err != nil {
			return resource.Metadata{}, err
		}
	}
	metadata := resource.Metadata{Namespace: namespace, Name: name}
	if len(wire.Annotations) != 0 {
		annotations, err := decodeStringMap(wire.Annotations)
		if err != nil {
			return resource.Metadata{}, err
		}
		metadata.Annotations = annotations
	}
	if len(wire.Labels) != 0 {
		labels, err := decodeStringMap(wire.Labels)
		if err != nil || resource.ValidateLabels(labels) != nil {
			return resource.Metadata{}, errInvalidRPCParams
		}
		metadata.Labels = labels
	}
	return metadata, nil
}

func decodeStringMap(raw json.RawMessage) (map[string]string, error) {
	var values map[string]json.RawMessage
	if decodeObject(raw, &values) != nil {
		return nil, errInvalidRPCParams
	}
	result := make(map[string]string, len(values))
	for key, rawValue := range values {
		value, err := decodeJSONString(rawValue)
		if err != nil {
			return nil, errInvalidRPCParams
		}
		result[key] = value
	}
	return result, nil
}

func decodeSessionSystemPrompt(raw json.RawMessage) (string, error) {
	prompt, err := decodeJSONString(raw)
	if err != nil || !utf8.Valid(raw) || !runtime.ValidConfigStringJSON(bytes.TrimSpace(raw)) {
		return "", errInvalidRPCParams
	}
	return prompt, nil
}

func decodeFixedObject(raw *json.RawMessage, out any) error {
	if raw == nil {
		return errInvalidRPCParams
	}
	data := bytes.TrimSpace(*raw)
	if len(data) == 0 || data[0] != '{' || rpcwire.DecodeFixed(data, out) != nil {
		return errInvalidRPCParams
	}
	return nil
}

func decodeObject(raw json.RawMessage, out any) error {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return errInvalidRPCParams
	}
	data := bytes.TrimSpace(raw)
	if len(data) == 0 || data[0] != '{' || rpcwire.DecodeStrict(data, out) != nil {
		return errInvalidRPCParams
	}
	return nil
}

func decodeOptionalValue[T any](raw json.RawMessage) (*T, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, errInvalidRPCParams
	}
	var value T
	if rpcwire.DecodeStrict(bytes.TrimSpace(raw), &value) != nil {
		return nil, errInvalidRPCParams
	}
	return &value, nil
}

func decodeOptionalString(raw json.RawMessage, allowEmpty bool) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	return decodeStringValue(raw, allowEmpty)
}

func decodeNonemptyString(raw json.RawMessage) (string, error) {
	return decodeStringValue(raw, false)
}

func decodeJSONString(raw json.RawMessage) (string, error) {
	return decodeStringValue(raw, true)
}

func decodeStringValue(raw json.RawMessage, allowEmpty bool) (string, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", errInvalidRPCParams
	}
	var value string
	if rpcwire.DecodeStrict(bytes.TrimSpace(raw), &value) != nil || !allowEmpty && value == "" || !utf8.ValidString(value) {
		return "", errInvalidRPCParams
	}
	return value, nil
}
