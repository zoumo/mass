package runtime

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/zoumo/agent-sdk-go/processenv"

	"github.com/zoumo/mass/massd/pkg/events"
)

func decodeProcessEnvList[T any](field string, value any) ([]T, error) {
	entries, ok := value.([]any)
	if !ok || entries == nil {
		return nil, fmt.Errorf("%s must be an array of objects", field)
	}
	if err := events.CheckDynamicJSON(entries); err != nil {
		return nil, fmt.Errorf("invalid %s entries", field)
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return nil, fmt.Errorf("invalid %s entries", field)
	}
	var decoded []T
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return nil, fmt.Errorf("invalid %s entries", field)
	}
	return decoded, nil
}

// ResolveEnvironment asks the SDK to freeze the environment for a new Driver.
// The Runtime resource configuration retains its references.
func (o ProcessConfig) ResolveEnvironment() (processenv.Snapshot, error) {
	snapshot, err := o.environment.Resolve(nil)
	if err != nil {
		return processenv.Snapshot{}, errors.Join(ErrResourcesReleased, &OperationError{
			Code:    "invalid_argument",
			Reason:  "runtime_environment_invalid",
			Message: "Runtime " + err.Error(),
		})
	}
	return snapshot, nil
}
