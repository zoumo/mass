package runtime

// ToolOptions are the persisted Session tool requests. An omitted field
// inherits its Runtime default before the request is converted to SDK options.
type ToolOptions struct {
	Elicitation      *bool `json:"elicitation,omitempty"`
	RestrictLocal    *bool `json:"restrictLocal,omitempty"`
	DisableSubagents *bool `json:"disableSubagents,omitempty"`
}

func cloneBool(value *bool) *bool {
	if value == nil {
		return nil
	}
	return Bool(*value)
}

// CloneToolOptions returns independent copies of the explicit requests.
func CloneToolOptions(tools *ToolOptions) *ToolOptions {
	if tools == nil {
		return nil
	}
	cloned := *tools
	cloned.Elicitation = cloneBool(tools.Elicitation)
	cloned.RestrictLocal = cloneBool(tools.RestrictLocal)
	cloned.DisableSubagents = cloneBool(tools.DisableSubagents)
	return &cloned
}

// MergeToolOptions keeps omitted tool requests inherited from defaults.
// Explicit override values replace their corresponding default fields.
func MergeToolOptions(defaults, overrides *ToolOptions) *ToolOptions {
	if defaults == nil {
		return CloneToolOptions(overrides)
	}
	merged := CloneToolOptions(defaults)
	if overrides == nil {
		return merged
	}
	if overrides.Elicitation != nil {
		merged.Elicitation = cloneBool(overrides.Elicitation)
	}
	if overrides.RestrictLocal != nil {
		merged.RestrictLocal = cloneBool(overrides.RestrictLocal)
	}
	if overrides.DisableSubagents != nil {
		merged.DisableSubagents = cloneBool(overrides.DisableSubagents)
	}
	return merged
}
