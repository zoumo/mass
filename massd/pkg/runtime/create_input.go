package runtime

import (
	"encoding/json"
	"regexp"

	"github.com/google/uuid"
	"github.com/zoumo/agent-sdk-go/agent"
)

var inputIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func ValidInputID(id string) bool { return inputIDPattern.MatchString(id) }

type PromptInput struct {
	Content []agent.ContentBlock `json:"content"`
	InputID string               `json:"inputId,omitempty"`
}

func (input PromptInput) Validate() error {
	return validateInputData(input.InputID, agent.Input{Content: input.Content})
}

func (input PromptInput) WithID() PromptInput {
	input.InputID = inputIDOrNew(input.InputID)
	return input
}

// ValidateInput checks the shared contract. The SDK adapter checks whether its
// provider can carry the requested blocks.
func ValidateInput(input Input) error {
	if err := validateInputData(input.InputID, input.SDK()); err != nil {
		return err
	}
	switch input.Purpose {
	case "", agent.UserInputPurposeUser, agent.UserInputPurposeInternal, agent.UserInputPurposeCommand, agent.UserInputPurposeContext:
	default:
		return InvalidArgument("invalid input purpose")
	}
	return nil
}

func validateInputData(id string, input agent.Input) error {
	if err := input.Validate(); err != nil {
		return InvalidArgument("invalid content block")
	}
	if id != "" && !ValidInputID(id) {
		return InvalidArgument("invalid inputId")
	}
	return nil
}

func (i Input) WithID() Input {
	i.InputID = inputIDOrNew(i.InputID)
	return i
}

func inputIDOrNew(id string) string {
	if id == "" {
		return uuid.NewString()
	}
	return id
}

// CopyInput validates and snapshots input with the SDK input codec before
// asynchronous ownership begins.
func CopyInput(input Input) (Input, error) {
	if err := ValidateInput(input); err != nil {
		return Input{}, err
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return Input{}, InvalidArgument("invalid content block")
	}
	var copied Input
	if err := json.Unmarshal(raw, &copied); err != nil {
		return Input{}, InvalidArgument("invalid content block")
	}
	return copied, nil
}
