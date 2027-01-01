package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

const sessionBindingPath = coreResourcePrefix + "session-bindings/{bindingId}"

func publicRecovery(recovery sessionpkg.Recovery) sessionpkg.Recovery {
	if !strings.Contains(recovery.SessionUID, "/") {
		recovery.SessionID = ""
	}
	recovery.SessionUID = ""
	recovery.RelatedReleases = slices.Clone(recovery.RelatedReleases)
	for index := range recovery.RelatedReleases {
		if !strings.Contains(recovery.RelatedReleases[index].SessionUID, "/") {
			recovery.RelatedReleases[index].SessionID = ""
		}
		recovery.RelatedReleases[index].SessionUID = ""
	}
	return recovery
}

func publicSessionBinding(binding sessionpkg.SessionBinding) sessionpkg.SessionBinding {
	if binding.SessionUID != binding.Namespace+"/"+binding.Name {
		binding.SessionID = ""
	}
	binding.SessionUID = ""
	if binding.Recovery != nil {
		recovery := publicRecovery(*binding.Recovery)
		binding.Recovery = &recovery
	}
	if binding.ConfigChange != nil {
		change := *binding.ConfigChange
		change.SessionUID = ""
		binding.ConfigChange = &change
	}
	return binding
}

func publicBindingJSON(raw json.RawMessage) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	var binding sessionpkg.SessionBinding
	if err := json.Unmarshal(raw, &binding); err != nil {
		return nil, err
	}
	if binding.SessionUID != binding.Namespace+"/"+binding.Name {
		delete(fields, "sessionId")
	}
	delete(fields, "sessionUid")
	if value := fields["recovery"]; value != nil {
		var recovery sessionpkg.Recovery
		if err := json.Unmarshal(value, &recovery); err != nil {
			return nil, err
		}
		projected, err := json.Marshal(publicRecovery(recovery))
		if err != nil {
			return nil, err
		}
		fields["recovery"] = projected
	}
	if value := fields["configChange"]; value != nil {
		var change sessionpkg.BindingConfigChange
		if err := json.Unmarshal(value, &change); err != nil {
			return nil, err
		}
		change.SessionUID = ""
		projected, err := json.Marshal(change)
		if err != nil {
			return nil, err
		}
		fields["configChange"] = projected
	}
	return json.Marshal(fields)
}

func (sessionContextUsage) TransformSchema(_ huma.Registry, schema *huma.Schema) *huma.Schema {
	schema.Nullable = true
	return schema
}

func (bindingConfigInput) TransformSchema(_ huma.Registry, schema *huma.Schema) *huma.Schema {
	schema.OneOf = []*huma.Schema{{Required: []string{"model"}}, {Required: []string{"effort"}}}
	return schema
}

func (s *Server) registerSessionBindingOperations(api *httpAPI) {
	statuses := huma.Operation{
		Method: http.MethodGet, Path: coreResourcePrefix + "session-avatar-statuses", OperationID: "listSessionAvatarStatuses",
		Summary: "Read work status for visible Session avatars, without waking Sessions",
		Tags:    []string{"Core"},
		Parameters: []*huma.Param{{
			Name: "ref", In: "query", Required: true, Explode: new(true),
			Description: "Repeat for each reference: router, issue/<owner ID>, ticket/<owner ID>, or binding/<exact ID>",
			Schema:      &huma.Schema{Type: huma.TypeArray, Items: &huma.Schema{Type: huma.TypeString}, MinItems: new(1), MaxItems: new(100)},
		}},
		Responses: api.readResponses(&huma.Schema{Type: huma.TypeArray, Items: api.schema(reflect.TypeFor[sessionAvatarStatus]())}, false),
	}
	handler := s.observeResourceHTTP(http.HandlerFunc(s.readSessionAvatarStatuses))
	api.registerRaw(statuses, handler.ServeHTTP)
	api.registerRaw(headOperation(statuses), handler.ServeHTTP)

	bindingParam := pathParam("bindingId")
	workspaceIdentity := []*huma.Param{
		queryString("sessionId", "Expected current native Session ID"),
		queryString("namespace", "Expected permanent Session namespace"),
		queryString("name", "Expected permanent Session name"),
		queryString("bindingGeneration", "Expected Core binding generation"),
	}
	history := huma.Operation{
		Method: http.MethodGet, Path: sessionBindingPath + "/history", OperationID: "getSessionBindingHistory",
		Summary: "Read verified Session history", Tags: []string{"Core"},
		Parameters: append([]*huma.Param{
			bindingParam, queryString("cursor", "Opaque cursor returned by the preceding history page"),
			queryString("view", "Use workspace to require history attributable to this binding and Session name"),
			sessionHistoryOrder("Persistent append order for view=workspace"),
		}, workspaceIdentity...),
		Responses: api.readResponses(api.schema(reflect.TypeFor[sessionPreviewHistory]()), true),
	}
	live := huma.Operation{
		Method: http.MethodGet, Path: sessionBindingPath + "/live", OperationID: "streamSessionBinding",
		Summary:     "Stream verified Session events",
		Description: "Returns newline-delimited JSON. Each line is a frame. The first frame confirms the connection.",
		Tags:        []string{"Core"}, Parameters: append([]*huma.Param{
			bindingParam,
			queryString("view", "Use workspace to observe only the current Router binding"),
		}, workspaceIdentity...),
		Responses: api.readResponses(nil, true),
	}
	live.Responses["200"] = &huma.Response{Description: "Session event stream", Content: map[string]*huma.MediaType{
		"application/x-ndjson": {Schema: &huma.Schema{
			Type: huma.TypeString, Description: "UTF-8 JSON frames separated by newlines",
			Extensions: map[string]any{"x-frame-schema": api.schema(reflect.TypeFor[sessionPreviewFrame]())},
		}},
	}}
	preview := func(view string) http.HandlerFunc {
		return s.observeResourceHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.previewSessionBinding(w, r, resourcePathValue(r, "bindingId"), view)
		})).ServeHTTP
	}
	usage := huma.Operation{
		Method: http.MethodGet, Path: sessionBindingPath + "/usage", OperationID: "getSessionBindingUsage",
		Summary: "Read saved usage for a verified workspace Session", Tags: []string{"Core"},
		Parameters: []*huma.Param{bindingParam},
		Responses:  api.readResponses(api.schema(reflect.TypeFor[sessionBindingUsage]()), true),
	}
	for _, param := range workspaceIdentity {
		required := *param
		required.Required = true
		usage.Parameters = append(usage.Parameters, &required)
	}
	readUsage := preview("usage")
	api.registerRaw(usage, readUsage)
	api.registerRaw(headOperation(usage), readUsage)
	readHistory, streamLive := preview("history"), preview("live")
	api.registerRaw(history, readHistory)
	api.registerRaw(headOperation(history), readHistory)
	api.registerIndependent(live, streamLive)
	api.registerRaw(headOperation(live), streamLive)
	s.registerSessionChatOperations(api, bindingParam)

	access := "Requires a Core operator Bearer credential and a direct Core connection from a non-browser client."
	api.registerRaw(huma.Operation{
		Method: http.MethodGet, Path: sessionBindingPath + "/runtime-evidence", OperationID: "getSessionBindingRuntimeEvidence",
		Summary: "Read Session Binding runtime evidence", Description: access, Tags: []string{"Operator"},
		Parameters: []*huma.Param{bindingParam}, Security: bearerSecurity(operatorBearer),
		Responses: map[string]*huma.Response{
			"200": jsonResponse("Current binding and observed runtime evidence", api.schema(reflect.TypeFor[SessionBindingInspection]())),
			"401": api.coreError("Operator credential required"),
			"403": api.coreError("Operator request forbidden"),
			"404": api.coreError("Operator access is disabled or the Session Binding does not exist"),
			"503": api.coreError("Evidence unavailable"),
		},
	}, s.observeResourceHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.authorizeOperator(w, r) {
			s.bindingEvidence(w, r, resourcePathValue(r, "bindingId"))
		}
	})).ServeHTTP)
	api.registerRaw(huma.Operation{
		Method: http.MethodPost, Path: sessionBindingPath + "/recoveries", OperationID: "recoverSessionBinding",
		Summary: "Create or replay a Session Binding recovery", Description: access, Tags: []string{"Operator"},
		Parameters: []*huma.Param{bindingParam}, Security: bearerSecurity(operatorBearer),
		RequestBody: &huma.RequestBody{Required: true, Content: jsonContent(api.schema(reflect.TypeFor[bindingRecoveryInput]()))},
		Responses: map[string]*huma.Response{
			"200": jsonResponse("Completed recovery receipt, including an idempotent replay", api.schema(reflect.TypeFor[sessionpkg.Recovery]())),
			"400": api.coreError("Invalid recovery request"),
			"401": api.coreError("Operator credential required"),
			"403": api.coreError("Operator request forbidden"),
			"404": api.coreError("Operator access is disabled or the Session Binding does not exist"),
			"409": api.coreError("sessionpkg.Recovery conflicts with existing state or cannot be confirmed"),
			"503": api.coreError("sessionpkg.Recovery unavailable"),
		},
	}, s.observeResourceHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.recoverBindingInput(w, r, resourcePathValue(r, "bindingId"))
	})).ServeHTTP)
	api.registerRaw(huma.Operation{
		Method: http.MethodPatch, Path: sessionBindingPath + "/config", OperationID: "patchSessionBindingConfig",
		Summary: "Change one setting on the current Issue or Ticket binding", Description: access,
		Tags: []string{"Operator"}, Parameters: []*huma.Param{bindingParam}, Security: bearerSecurity(operatorBearer),
		RequestBody: &huma.RequestBody{Required: true, Content: jsonContent(api.schema(reflect.TypeFor[bindingConfigInput]()))},
		Responses: map[string]*huma.Response{
			"200": jsonResponse("Confirmed binding configuration", api.schema(reflect.TypeFor[bindingConfigResult]())),
			"202": jsonResponse("Configuration outcome unknown. Read the binding for confirmation.", api.schema(reflect.TypeFor[bindingConfigResult]())),
			"400": api.coreError("Invalid configuration change"),
			"401": api.coreError("Operator credential required"),
			"403": api.coreError("Operator request forbidden"),
			"404": api.coreError("Operator access is disabled or the Session Binding does not exist"),
			"409": api.coreError("Configuration conflicts with the current binding or requires replacement"),
			"413": api.coreError("Request body too large"),
			"503": api.coreError("Configuration change unavailable"),
		},
	}, s.observeResourceHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.patchBindingConfig(w, r, resourcePathValue(r, "bindingId"))
	})).ServeHTTP)
	api.registerRaw(huma.Operation{
		Method: http.MethodPost, Path: sessionBindingPath + "/replacements", OperationID: "replaceSessionBinding",
		Summary: "Replace the current Issue or Ticket binding", Description: access,
		Tags: []string{"Operator"}, Parameters: []*huma.Param{bindingParam}, Security: bearerSecurity(operatorBearer),
		RequestBody: &huma.RequestBody{Required: true, Content: jsonContent(api.schema(reflect.TypeFor[bindingReplacementInput]()))},
		Responses: map[string]*huma.Response{
			"200": jsonResponse("Completed replacement, including an idempotent replay", api.schema(reflect.TypeFor[bindingReplacementResult]())),
			"400": api.coreError("Invalid replacement request"),
			"401": api.coreError("Operator credential required"),
			"403": api.coreError("Operator request forbidden"),
			"404": api.coreError("Operator access is disabled or the Session Binding does not exist"),
			"409": api.coreError("Replacement conflicts with the current binding or isolation cannot be confirmed"),
			"413": api.coreError("Request body too large"),
			"503": api.coreError("Replacement unavailable"),
		},
	}, s.observeResourceHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.replaceBindingInput(w, r, resourcePathValue(r, "bindingId"))
	})).ServeHTTP)
}

func pathParam(name string) *huma.Param {
	return &huma.Param{Name: name, In: "path", Required: true, Schema: &huma.Schema{Type: huma.TypeString}}
}

func resourcePathValue(r *http.Request, name string) string {
	value := r.PathValue(name)
	// Chi matches RawPath when present and otherwise matches the decoded Path.
	if r.URL.RawPath != "" {
		if decoded, err := url.PathUnescape(value); err == nil {
			return decoded
		}
	}
	return value
}
