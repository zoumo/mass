package server

import (
	"encoding/json"
	"net/http"
	"reflect"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	rpc2 "github.com/sourcegraph/jsonrpc2"

	httppkg "github.com/zoumo/mass/superagent/core/pkg/http"
	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

// APIPrefix is the URL path prefix for the Core v1 HTTP API.
const APIPrefix = "/apis/core/v1"

const (
	triggerBearer  = "triggerBearer"
	operatorBearer = "operatorBearer"
	roleBearer     = "roleBearer"
	codeModeBearer = "codeModeBearer"
	massdBearer    = "massdBearer"
)

type httpAPI struct {
	router   *chi.Mux
	inFlight chan struct{}
	huma     huma.API
}

// OpenAPI returns the contract registered by the serving router without
// starting Core or constructing its runtime dependencies.
func OpenAPI() *huma.OpenAPI {
	return new(Server).newHTTPAPI().huma.OpenAPI()
}

func (s *Server) newHTTPAPI() *httpAPI {
	router := chi.NewRouter()
	router.Use(s.captureHTTPRoute)
	router.NotFound(func(w http.ResponseWriter, r *http.Request) {
		s.fail(w, model.Problem("not_found", "route not found"))
	})
	config := huma.DefaultConfig("Superagent HTTP API", "1.0.0")
	config.OpenAPIPath, config.DocsPath, config.SchemasPath = "", "", ""
	config.CreateHooks = nil
	config.Components.Schemas = huma.NewMapRegistry("#/components/schemas/", func(t reflect.Type, hint string) string {
		if t == reflect.TypeFor[rpc2.Error]() || t == reflect.TypeFor[*rpc2.Error]() {
			return "JSONRPCError"
		}
		return huma.DefaultSchemaNamer(t, hint)
	})
	config.Components.Schemas.RegisterTypeAlias(reflect.TypeFor[json.RawMessage](), reflect.TypeFor[any]())
	config.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		triggerBearer:  {Type: "http", Scheme: "bearer", Description: "Core triggers.token credential"},
		operatorBearer: {Type: "http", Scheme: "bearer", Description: "Core admin.token credential for Operators"},
		roleBearer:     {Type: "http", Scheme: "bearer", Description: "MCP role capability"},
		codeModeBearer: {Type: "http", Scheme: "bearer", Description: "Core mcp-bridge.token credential for Code Mode MCP"},
		massdBearer:    {Type: "http", Scheme: "bearer", Description: "Core admin.token credential for embedded MASS"},
	}
	api := &httpAPI{router: router, inFlight: make(chan struct{}, httppkg.MaxConcurrentRequests), huma: humachi.New(router.With(s.observeResourceHTTP), config)}
	s.registerMCP(api)
	s.registerCodeModeMCP(api)
	s.registerCUA(api)
	s.registerMessageResources(api)
	s.registerScheduledTaskResources(api)
	s.registerCoreReadResources(api)
	s.registerBoardReads(api)
	s.registerResourceMeta(api)
	s.registerWatchdog(api)
	s.registerTelemetryResources(api)
	s.registerStatus(api)
	s.registerMassd(api)
	if s.config.ComponentConfig != nil {
		router.Get(httppkg.WatchdogMASSPath, s.componentConfigHTTP)
		router.Get(httppkg.ExecutionConfigPath, s.componentConfigHTTP)
		router.Get(httppkg.ComponentConfigPath, s.componentConfigHTTP)
		router.Put(httppkg.ComponentConfigPath, s.componentConfigHTTP)
		router.Post(httppkg.ComponentConfigPath, s.componentConfigHTTP)
	}
	httppkg.RegisterWeb(router)
	return api
}

// registerRaw pairs an operation with a handler that owns wire decoding,
// credential checks or streaming. Its metadata also appears in offline export.
func (api *httpAPI) registerRaw(operation huma.Operation, handler http.HandlerFunc) {
	api.describeLimits(&operation)
	api.registerIndependent(operation, func(w http.ResponseWriter, r *http.Request) {
		if !api.admit(w, r) {
			return
		}
		defer func() { <-api.inFlight }()
		handler(w, r)
	})
}

// Independent routes have their own admission or connection lifecycle.
func (api *httpAPI) registerIndependent(operation huma.Operation, handler http.HandlerFunc) {
	api.huma.OpenAPI().AddOperation(&operation)
	api.router.MethodFunc(operation.Method, operation.Path, handler)
}

func (api *httpAPI) schema(t reflect.Type) *huma.Schema {
	return api.huma.OpenAPI().Components.Schemas.Schema(t, true, "")
}

func jsonContent(schema *huma.Schema) map[string]*huma.MediaType {
	return map[string]*huma.MediaType{"application/json": {Schema: schema}}
}

func jsonResponse(description string, schema *huma.Schema) *huma.Response {
	return &huma.Response{Description: description, Content: jsonContent(schema)}
}

func bearerSecurity(scheme string) []map[string][]string {
	return []map[string][]string{{scheme: {}}}
}

type coreHTTPError struct {
	Error *model.Error `json:"error"`
}

func (api *httpAPI) coreError(description string) *huma.Response {
	return jsonResponse(description, api.schema(reflect.TypeFor[coreHTTPError]()))
}

func (s *Server) registerMCP(api *httpAPI) {
	wireResponse := api.schema(reflect.TypeFor[mcpHTTPResponse]())
	operation := huma.Operation{
		Method: http.MethodPost, Tags: []string{"MCP"},
		Security: bearerSecurity(roleBearer),
		Parameters: []*huma.Param{
			{Name: mcppkg.ProtocolVersionHeader, In: "header", Required: true, Schema: &huma.Schema{Type: huma.TypeString, Enum: []any{mcppkg.ModernProtocolVersion}}},
			{Name: mcppkg.MethodHeader, In: "header", Required: true, Schema: &huma.Schema{Type: huma.TypeString}},
			{Name: mcppkg.NameHeader, In: "header", Description: "Required for tools/call. Mirrors params.name.", Schema: &huma.Schema{Type: huma.TypeString}},
		},
		RequestBody: &huma.RequestBody{Required: true, Content: jsonContent(api.schema(reflect.TypeFor[mcppkg.Request]()))},
		Responses: map[string]*huma.Response{
			"200": jsonResponse("JSON-RPC reply", wireResponse),
			"400": jsonResponse("Invalid request or protocol version", &huma.Schema{OneOf: []*huma.Schema{wireResponse, api.schema(reflect.TypeFor[coreHTTPError]())}}),
			"401": api.coreError("Role credential required"),
			"403": api.coreError("Role request forbidden"),
			"404": jsonResponse("MCP method not found", wireResponse),
			"405": {Description: "Only POST is supported"},
			"409": api.coreError("Role binding is stale"),
			"413": {Description: "Request exceeds 32 MiB"},
			"415": {Description: "Content-Type must be application/json"},
			"503": api.coreError("Core unavailable"),
		},
	}
	for _, endpoint := range roleMCPs {
		operation.Path, operation.OperationID = endpoint.path, endpoint.operationID
		operation.Summary = "Exchange stateless MCP 2026-07-28 JSON-RPC messages with " + endpoint.name
		api.registerRaw(operation, func(w http.ResponseWriter, r *http.Request) {
			s.serveMCP(w, r, endpoint)
		})
	}
}

func (s *Server) registerCodeModeMCP(api *httpAPI) {
	wireResponse := api.schema(reflect.TypeFor[mcpHTTPResponse]())
	api.registerRaw(huma.Operation{
		Method: http.MethodPost, Path: mcppkg.CodeModePath, OperationID: "callCodeModeMcp", Tags: []string{"MCP"},
		Summary:  "Exchange stateless MCP 2026-07-28 JSON-RPC messages with " + mcppkg.BridgeServerName,
		Security: bearerSecurity(codeModeBearer),
		Parameters: []*huma.Param{
			{Name: mcppkg.ProtocolVersionHeader, In: "header", Required: true, Schema: &huma.Schema{Type: huma.TypeString, Enum: []any{mcppkg.ModernProtocolVersion}}},
			{Name: mcppkg.MethodHeader, In: "header", Required: true, Schema: &huma.Schema{Type: huma.TypeString}},
			{Name: mcppkg.NameHeader, In: "header", Description: "Required for tools/call. Mirrors params.name.", Schema: &huma.Schema{Type: huma.TypeString}},
		},
		RequestBody: &huma.RequestBody{Required: true, Content: jsonContent(api.schema(reflect.TypeFor[mcppkg.Request]()))},
		Responses: map[string]*huma.Response{
			"200": jsonResponse("JSON-RPC reply", wireResponse),
			"400": jsonResponse("Invalid request or protocol version", &huma.Schema{OneOf: []*huma.Schema{wireResponse, api.schema(reflect.TypeFor[coreHTTPError]())}}),
			"401": api.coreError("MCP bridge credential required"),
			"404": jsonResponse("MCP method not found", wireResponse),
			"405": {Description: "Only POST is supported"},
			"413": {Description: "Request exceeds 32 MiB"},
			"415": {Description: "Content-Type must be application/json"},
			"503": api.coreError("Core unavailable"),
		},
	}, s.serveCodeModeMCP)
}

func (s *Server) registerCUA(api *httpAPI) {
	wireResponse := api.schema(reflect.TypeFor[mcpHTTPResponse]())
	coreError := api.schema(reflect.TypeFor[coreHTTPError]())
	api.registerRaw(huma.Operation{
		Method: http.MethodPost, Path: mcppkg.CUAPath, OperationID: "callCuaMcp", Tags: []string{"MCP"},
		Summary:  "Exchange stateless CUA MCP 2026-07-28 JSON-RPC messages",
		Security: bearerSecurity(roleBearer),
		Parameters: []*huma.Param{
			{Name: mcppkg.ProtocolVersionHeader, In: "header", Required: true, Schema: &huma.Schema{Type: huma.TypeString, Enum: []any{mcppkg.ModernProtocolVersion}}},
			{Name: mcppkg.MethodHeader, In: "header", Required: true, Schema: &huma.Schema{Type: huma.TypeString}},
			{Name: mcppkg.NameHeader, In: "header", Description: "Required for tools/call. Mirrors params.name.", Schema: &huma.Schema{Type: huma.TypeString}},
		},
		RequestBody: &huma.RequestBody{Required: true, Content: jsonContent(api.schema(reflect.TypeFor[mcppkg.Request]()))},
		Responses: map[string]*huma.Response{
			"200": jsonResponse("JSON-RPC reply", wireResponse),
			"400": jsonResponse("Invalid request or protocol version", &huma.Schema{OneOf: []*huma.Schema{wireResponse, coreError}}),
			"401": api.coreError("Role credential required"),
			"403": api.coreError("CUA requires an Issue or Ticket binding"),
			"404": jsonResponse("CUA disabled or MCP method not found", &huma.Schema{OneOf: []*huma.Schema{wireResponse, coreError}}),
			"405": {Description: "Only POST is supported"},
			"409": api.coreError("Role binding is revoked"),
			"413": {Description: "Request exceeds 32 MiB"},
			"415": {Description: "Content-Type must be application/json"},
			"503": api.coreError("Core unavailable"),
		},
	}, s.serveCUA)
}
