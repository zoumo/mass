package subcommand

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/internal/promptwire"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

type transitionInputID string

func (id *transitionInputID) UnmarshalJSON(raw []byte) error {
	var value string
	if json.Unmarshal(raw, &value) != nil || !runtime.ValidInputID(value) {
		return invalid("Invalid SessionInput JSON")
	}
	*id = transitionInputID(value)
	return nil
}

func (o *options) sessionCommands() *cobra.Command {
	root := group("session", "Manage Sessions and observe future events")
	actions := []string{"create", "import", "set-config", "get", "list", "archive", "unarchive", "close", "resume", "handoff", "cancel", "inject", "prompt", "history", "watch", "answer"}
	for _, action := range actions {
		cmd := &cobra.Command{Use: action + " NAME_OR_ID", Short: action + " Session", Args: cobra.ExactArgs(1)}
		cmd.Long = "Use NAME -n NAMESPACE or the current native Session ID without namespace. No default namespace or lookup fallback."
		cmd.Example = "  massctl session " + action + " review -n demo\n  massctl session " + action + " SESSION_ID"
		var namespace, runtimeRef, cwd, systemPrompt, systemFile, text, after, inputFile string
		var nativeSessionID, configID, configValue, inputID string
		var interaction, answerFile string
		var state, archive string
		var force bool
		if action == "archive" {
			cmd.Flags().BoolVar(&force, "force", false, "Attempt to interrupt active work and close before archiving")
		}
		var dirs []string
		var limit int
		if action == "list" {
			cmd.Long = "List one page of Sessions. By default, include only unarchived Sessions. --after accepts the previous next cursor."
			cmd.Example = "  massctl session list --namespace demo --state offline\n  massctl session list --archive only"
			cmd.Use = "list"
			cmd.Args = cobra.NoArgs
			cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "Filter by Session namespace")
			cmd.Flags().StringVar(&runtimeRef, "runtime", "", "Filter by Runtime name")
			cmd.Flags().StringVar(&state, "state", "", "Filter by exact Session state")
			cmd.Flags().StringVar(&archive, "archive", "", "Archive filter (exclude, only, all). Defaults to exclude")
		} else {
			cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "Session namespace; omit to address by ID")
		}
		var optionsInput sessionOptionsInput
		var initialConfig runtime.InitialSessionConfig
		if action == "create" || action == "import" || action == "handoff" {
			cmd.Flags().StringVar(&initialConfig.Model, "model", "", "Initial native model (literal; empty omits)")
			cmd.Flags().StringVar(&initialConfig.Effort, "effort", "", "Initial native effort (literal; empty omits)")
		}
		if action == "create" {
			cmd.Use = "create NAME"
			cmd.Long = "NAME, --namespace, --runtime and --cwd are required. --system-prompt and --system-prompt-file are mutually exclusive. File '-' reads stdin; --additional-dir is repeatable. --model and --effort save literal initial configuration for create and resume. --tools-json overrides Runtime tool defaults by field. --mcp-servers-json overrides Runtime MCP defaults by name. After creation, optional --text or --input-file sends a separate prompt to the ready target. A prompt failure leaves the Session created. Paths refer to the Agent host."
			cmd.Example = "  massctl session create review -n demo --runtime agent --cwd /remote/workspace\n  massctl session create review -n demo --runtime agent --cwd /remote/workspace --tools-json '{\"elicitation\":false}'"
			cmd.Flags().StringVar(&runtimeRef, "runtime", "", "Runtime name (required)")
			cmd.Flags().StringVar(&cwd, "cwd", "", "Agent working directory (required)")
			cmd.Flags().StringVar(&systemPrompt, "system-prompt", "", "System prompt text")
			cmd.Flags().StringVar(&systemFile, "system-prompt-file", "", "UTF-8 system prompt file (- for stdin)")
			cmd.Flags().StringArrayVar(&dirs, "additional-dir", nil, "Additional Agent directory (repeatable)")
			optionsInput.flags(cmd)
			cmd.MarkFlagsMutuallyExclusive("system-prompt", "system-prompt-file")

			for _, flag := range []string{"namespace", "runtime", "cwd"} {
				_ = cmd.MarkFlagRequired(flag)
			}
		}
		if action == "create" || action == "resume" || action == "inject" {
			cmd.Flags().StringVar(&text, "text", "", "New explicit user text for this operation only")
			fileHelp := "UTF-8 SessionInput JSON file (- for stdin, never replayed)"
			if action == "inject" {
				fileHelp = "UTF-8 JSON object with only content (- for stdin)"
			}
			cmd.Flags().StringVar(&inputFile, "input-file", "", fileHelp)
			cmd.MarkFlagsMutuallyExclusive("text", "input-file")
		}
		if action == "create" || action == "resume" || action == "prompt" {
			cmd.Flags().StringVar(&inputID, "input-id", "", "Stable ID for the same input request")
		}
		if action == "inject" {
			cmd.Example = "  massctl session inject review -n demo --text 'Read-only review'\n  massctl session inject SESSION_ID --input-file context.json"
			cmd.Long += " Append context without requesting a model response. Supply exactly one of --text or --input-file. Receipt reports acceptance only; calls never retry or resume."
			cmd.MarkFlagsOneRequired("text", "input-file")
		}
		if action == "handoff" {
			cmd.Long += " Open a fresh Session attachment on a trusted Runtime, even on the same Runtime. This sends no prompt. The first eligible separate prompt carries eligible conversation context by default."
			cmd.Example = "  massctl session handoff review -n demo --to claude\n  massctl session handoff SESSION_ID --to codex --model MODEL_ID --effort high"
			cmd.Flags().StringVar(&runtimeRef, "to", "", "Target Runtime name (required)")
			_ = cmd.MarkFlagRequired("to")
		}
		if action == "resume" {
			cmd.Long += " Optional --text or --input-file submits once after resume. Input failure prints the restored Session and exits nonzero. Omit input to check the connection. --system-prompt applies only when opening a new attachment."
			cmd.Flags().StringVar(&systemPrompt, "system-prompt", "", "Additional instructions for this attachment (empty clears them)")
		}

		if action == "import" {
			cmd.Use = "import NAME"
			cmd.Long = "Synchronously import native history into a new offline Session. Namespace, runtime, cwd and native session ID are required. The Runtime must already be started. This opens no attachment and sends no input. Paths refer to the Agent host."
			cmd.Example = "  massctl session import review -n demo --runtime agent --cwd /remote/workspace --session-id NATIVE_ID"
			cmd.Flags().StringVar(&runtimeRef, "runtime", "", "Started Runtime name (required)")
			cmd.Flags().StringVar(&cwd, "cwd", "", "Agent working directory (required)")
			cmd.Flags().StringVar(&nativeSessionID, "session-id", "", "Raw native Session ID (required)")
			optionsInput.flags(cmd)
			for _, flag := range []string{"namespace", "runtime", "cwd", "session-id"} {
				_ = cmd.MarkFlagRequired(flag)
			}
		}
		if action == "set-config" {
			cmd.Example = "  massctl session set-config review -n demo --id model --value native-model\n  massctl session set-config SESSION_ID --id title --value '修复登录超时'"
			cmd.Long += " Set one model, effort or title on the current online main Session. Model and effort persist in spec.config; title persists in metadata.annotations[\"session.title\"] after native acceptance. A title unsupported by the runtime is skipped. Calls are not retried; serialize calls when order matters."
			cmd.Flags().StringVar(&configID, "id", "", "Configuration ID: model, effort or title (required)")
			cmd.Flags().StringVar(&configValue, "value", "", "Nonempty native literal value (required)")
			_ = cmd.MarkFlagRequired("id")
			_ = cmd.MarkFlagRequired("value")
		}
		if action == "answer" {
			cmd.Long += " Answer only the original pending interaction. The file contains one JSON answer; '-' reads stdin."
			cmd.Flags().StringVar(&interaction, "interaction", "", "Original interaction reference (required)")
			cmd.Flags().StringVar(&answerFile, "answer-file", "", "UTF-8 JSON answer file (- for stdin; required)")
			_ = cmd.MarkFlagRequired("interaction")
			_ = cmd.MarkFlagRequired("answer-file")
		}
		if action == "prompt" {
			cmd.Example = "  massctl session prompt review -n demo --text 'Describe the workspace'"
			cmd.Flags().StringVar(&text, "text", "", "Text input (required)")
			_ = cmd.MarkFlagRequired("text")
		}
		if action == "watch" {
			cmd.Long += " Observe only future events after subscription.ready on stderr; no history or reconnect. Ctrl-C closes this subscription without canceling Agent work."
		}
		if action == "list" || action == "history" {
			cmd.Flags().IntVar(&limit, "limit", 100, "Page size (positive)")
			cmd.Flags().StringVar(&after, "after", "", "Opaque next-page cursor")
		}
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("namespace") && namespace == "" {
				return invalid("Namespace must not be empty")
			}
			if (action == "list" || action == "history") && limit < 1 {
				return invalid("Limit must be positive")
			}
			ref := resource.SessionRef{}
			var call func(context.Context, any) error
			if len(args) > 0 {
				if !utf8.ValidString(args[0]) || args[0] == "" || args[0] == "." || args[0] == ".." {
					return invalid("Invalid Session target")
				}
				switch {
				case cmd.Flags().Changed("namespace"):
					ref = resource.SessionRef{Namespace: namespace, Name: args[0]}
				default:
					ref = resource.SessionRef{NativeID: args[0]}
				}
			}
			if systemFile == "-" && inputFile == "-" {
				return invalid("Only one file may read stdin")
			}
			v7Ref := rpcwire.SessionRefV7{Namespace: ref.Namespace, Name: ref.Name, SessionID: ref.NativeID}
			withPrompt := action == "create" || action == "resume" || action == "prompt"
			var initial *runtime.Input
			if cmd.Flags().Changed("text") {
				initial = &runtime.Input{Content: []events.ContentBlock{events.Text(text)}}
			}
			if cmd.Flags().Changed("input-file") {
				raw, err := readFile(cmd, inputFile)
				if err != nil {
					return err
				}
				var input struct {
					runtime.Input
					ExplicitID transitionInputID `json:"inputId"`
				}
				target := any(&input.Input)
				if withPrompt {
					target = &input
				}
				if action == "inject" {
					var inject struct {
						Content promptwire.Blocks `json:"content"`
					}
					if rpcwire.DecodeFixed(raw, &inject) != nil {
						return invalid("Expected a JSON object with only content")
					}
					input.Content = inject.Content
				} else {
					decoder := json.NewDecoder(bytes.NewReader(raw))
					decoder.DisallowUnknownFields()
					if err = decoder.Decode(target); err != nil {
						return invalid("Invalid SessionInput JSON")
					}
					if decoder.Decode(new(any)) != io.EOF {
						return invalid("Expected one SessionInput JSON value")
					}
				}
				if withPrompt {
					input.InputID = string(input.ExplicitID)
				}
				initial = &input.Input
			}
			if withPrompt {
				hasInputID := cmd.Flags().Changed("input-id")
				if initial == nil && hasInputID {
					return invalid("--input-id requires input")
				}
				if initial != nil {
					if hasInputID {
						if !runtime.ValidInputID(inputID) {
							return invalid("Invalid SessionInput")
						}
						initial.InputID = inputID
					}
					*initial = initial.WithID()
					if err := runtime.ValidateInput(*initial); err != nil {
						return invalid("Invalid SessionInput")
					}
					fmt.Fprintln(cmd.ErrOrStderr(), "promptId:", initial.InputID)
				}
			}
			if action == "inject" && initial != nil {
				if err := runtime.ValidateInput(*initial); err != nil {
					return invalid("Invalid SessionInput")
				}
			}
			var config *runtime.InitialSessionConfig
			if action == "create" || action == "import" {
				if err := initialConfig.Validate(); err != nil {
					return invalid("Invalid initial Session config")
				}
				if cmd.Flags().Changed("model") || cmd.Flags().Changed("effort") {
					config = &initialConfig
				}
			}
			switch action {
			case "import", "create":
				if namespace == "" || runtimeRef == "" || cwd == "" {
					return invalid("Namespace, runtime and cwd are required")
				}
				if action == "import" && resource.ValidateSessionID(nativeSessionID) != nil {
					return invalid("Invalid native Session ID")
				}
				if cmd.Flags().Changed("system-prompt-file") {
					b, err := readFile(cmd, systemFile)
					if err != nil {
						return err
					}
					systemPrompt = string(b)
				}
				options, err := optionsInput.read(cmd)
				if err != nil {
					return err
				}
				v := resource.Session{Metadata: resource.Metadata{Namespace: namespace, Name: args[0]}, Spec: resource.SessionSpec{RuntimeRef: runtimeRef, SessionSpec: runtime.SessionSpec{Config: config, Cwd: cwd, SystemPrompt: systemPrompt, AdditionalDirs: dirs, Tools: options.Tools, MCPServers: options.MCPServers}}}

				return o.runSessionLifecycleV7(cmd, "session."+action, initial, func(ctx context.Context) (rpcwire.SessionV7, error) {
					if action == "import" {
						return o.client.ImportSessionV7(ctx, v.Metadata, v.Spec, nativeSessionID)
					}
					return o.client.CreateSessionV7(ctx, v)
				})
			case "set-config":
				change := runtime.ConfigChange{ID: agent.ConfigID(configID), Value: configValue}
				if err := runtime.ValidateConfigChange(change); err != nil {
					return invalid("Invalid Session configuration change")
				}
				call = func(ctx context.Context, out any) error {
					return o.client.SetSessionConfigV7(ctx, v7Ref, change, out)
				}

			case "list":
				filter := resource.SessionArchiveFilter(archive)
				if cmd.Flags().Changed("archive") && (filter == "" || resource.ValidateSessionArchiveFilter(filter) != nil) {
					return invalid("Archive filter must be exclude, only, or all")
				}
				query := resource.SessionQuery{
					Namespace: namespace, RuntimeRef: runtimeRef, State: events.SessionState(state),
					Archive: filter, Limit: limit, After: after,
				}
				call = func(ctx context.Context, out any) error {
					return o.client.ListSessions(ctx, query, out)
				}
			case "history":
				call = func(ctx context.Context, out any) error {
					return o.client.History(ctx, ref, store.HistoryQuery{Limit: limit, After: after}, out)
				}
			case "inject":
				call = func(ctx context.Context, out any) error {
					return o.client.InjectV7(ctx, v7Ref, initial.Content, out)
				}
			case "answer":
				if interaction == "" || !utf8.ValidString(interaction) {
					return invalid("Invalid interaction reference")
				}
				raw, err := readFile(cmd, answerFile)
				if err != nil {
					return err
				}
				var answer any
				if rpcwire.DecodeStrict(raw, &answer) != nil || events.CheckDynamicJSON(answer) != nil {
					return invalid("Expected one JSON answer")
				}
				call = func(ctx context.Context, out any) error {
					return o.client.AnswerV7(ctx, v7Ref, interaction, answer, out)
				}
			case "prompt":
				return o.runSessionPromptV7(cmd, cmd.OutOrStdout(), func(ctx context.Context) (rpcwire.PromptReceipt, error) {
					return o.client.SendPromptV7(ctx, ref, *initial, nil)
				})
			case "get", "archive", "unarchive", "close":
				return o.runSessionLifecycleV7(cmd, "session."+action, nil, func(ctx context.Context) (rpcwire.SessionV7, error) {
					switch action {
					case "get":
						return o.client.GetSessionV7(ctx, ref)
					case "archive":
						return o.client.ArchiveSessionV7(ctx, ref, force)
					case "unarchive":
						return o.client.UnarchiveSessionV7(ctx, ref)
					default:
						return o.client.CloseSessionV7(ctx, ref, nil)
					}
				})
			case "handoff":
				var result rpcwire.SessionHandoffV7
				err := o.request(cmd, "session.handoff", func(ctx context.Context, _ any) error {
					var err error
					result, err = o.client.HandoffSessionV7(ctx, ref, resource.SessionHandoffTarget{
						RuntimeRef: runtimeRef, Model: initialConfig.Model, Effort: initialConfig.Effort,
					})
					return err
				}, nil)
				if err != nil {
					return err
				}
				var output any = result.Session
				if o.output == "json" {
					output = result
				}
				raw, err := json.Marshal(output)
				if err != nil {
					return err
				}
				for _, warning := range result.Warnings {
					fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s (%s)\n", warning.Message, warning.Code)
				}
				return o.print(cmd.OutOrStdout(), raw, false)
			case "resume":
				var options resource.SessionResumeV7
				if cmd.Flags().Changed("system-prompt") {
					options.SystemPrompt = &systemPrompt
				}
				return o.runSessionLifecycleV7(cmd, "session.resume", initial, func(ctx context.Context) (rpcwire.SessionV7, error) {
					return o.client.ResumeSessionV7(ctx, ref, options)
				})
			case "cancel":
				call = func(ctx context.Context, out any) error {
					return o.client.CancelV7(ctx, v7Ref, out)
				}
			case "watch":
				return o.watch(cmd, ref)
			}
			return o.result(cmd, "session."+action, "", call)
		}
		root.AddCommand(cmd)
	}
	return root
}

func (o *options) runSessionLifecycleV7(cmd *cobra.Command, operation string, input *runtime.Input, open func(context.Context) (rpcwire.SessionV7, error)) error {
	var snapshot rpcwire.SessionV7
	if err := o.request(cmd, operation, func(ctx context.Context, _ any) error {
		var err error
		snapshot, err = open(ctx)
		return err
	}, nil); err != nil {
		return err
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	if err := o.print(cmd.OutOrStdout(), raw, false); err != nil || input == nil {
		return err
	}
	err = o.runSessionPromptV7(cmd, cmd.ErrOrStderr(), func(ctx context.Context) (rpcwire.PromptReceipt, error) {
		return o.client.SendPromptFromSessionV7(ctx, snapshot, *input)
	})
	if err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "The Session is already open. Inspect the prompt result and target before retrying only the prompt.")
	}
	return err
}

func (o *options) runSessionPromptV7(cmd *cobra.Command, output io.Writer, send func(context.Context) (rpcwire.PromptReceipt, error)) error {
	var receipt rpcwire.PromptReceipt
	err := o.request(cmd, "session.prompt", func(ctx context.Context, _ any) error {
		var sendErr error
		receipt, sendErr = send(ctx)
		return sendErr
	}, nil)
	if err != nil {
		output = cmd.ErrOrStderr()
	}
	if receipt.PromptID != "" {
		if printErr := json.NewEncoder(output).Encode(receipt); printErr != nil && err == nil {
			return printErr
		}
	}
	return err
}

//nolint:contextcheck // Cobra's command carries the execution context.
func (o *options) watch(cmd *cobra.Command, ref resource.SessionRef) error {
	setupCtx, cancelSetup := context.WithCancel(cmd.Context())
	defer cancelSetup()
	var timer *time.Timer
	var mu sync.Mutex
	ready := false
	if o.timeout > 0 {
		timer = time.AfterFunc(o.timeout, func() {
			mu.Lock()
			defer mu.Unlock()
			if !ready {
				cancelSetup()
			}
		})
		defer timer.Stop()
	}
	observer, err := o.client.Subscribe(setupCtx, ref)
	if err != nil {
		return requestError(err, "watch")
	}
	defer observer.Close()
	mu.Lock()
	ready = true
	expired := setupCtx.Err() != nil
	mu.Unlock()
	if expired {
		return requestError(setupCtx.Err(), "watch")
	}
	if timer != nil {
		timer.Stop()
	}
	if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "subscription.ready"); err != nil {
		return err
	}
	for {
		event, err := observer.Next(cmd.Context())
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return requestError(err, "watch")
		}
		raw, err := (rpcwire.ObservedEvent{SessionEvent: event}).MarshalJSON()
		if err != nil {
			return requestError(err, "watch")
		}
		if err := o.printEvent(cmd.OutOrStdout(), raw); err != nil {
			return err
		}
	}
}
