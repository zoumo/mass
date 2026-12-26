package server

import (
	"context"
	"net/url"
	"reflect"
	"slices"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

const (
	boardRevisionPath = APIPrefix + "/board/revision"
	boardLanePath     = APIPrefix + "/board/lane"
)

type boardLaneInput struct {
	Status    string `query:"status" hidden:"true"`
	Filter    string `query:"filter" hidden:"true"`
	Completed string `query:"completed" hidden:"true"`
	Kind      string `query:"kind" hidden:"true"`
	Search    string `query:"search" doc:"Case-insensitive literal substring of a title, ID, or Ticket parent title or ID"`
	Cursor    string `query:"cursor" doc:"Opaque cursor returned by the preceding page"`
}

func (s *Server) registerBoardReads(api *httpAPI) {
	registerJSONRead(s, api, huma.Operation{
		Path: boardRevisionPath, OperationID: "getBoardRevision", Summary: "Read the shared Board revision",
		Tags: []string{"Core"}, Responses: api.readResponses(api.schema(reflect.TypeFor[boardRevision]()), false),
	}, func(ctx context.Context, _ *struct{}, _ bool) (boardRevision, error) {
		revision, err := s.store.boardRevision(ctx)
		return boardRevision{Revision: revision}, err
	})

	status := boardEnumParam("status", "Board lane status", "", "pending", "active", "blocked", "completed", "canceled")
	status.Required = true
	responses := api.readResponses(api.schema(reflect.TypeFor[boardPage]()), false)
	responses["409"] = api.coreError("Board changed since the cursor was issued")
	registerJSONRead(s, api, huma.Operation{
		Path: boardLanePath, OperationID: "getBoardLane", Summary: "Read up to 50 cards from one Board lane",
		Tags: []string{"Core"}, Responses: responses, Middlewares: huma.Middlewares{s.validateBoardQuery},
		Parameters: []*huma.Param{
			status,
			boardEnumParam("filter", "Board display mode", "current", "current", "all", "attention"),
			boardEnumParam("completed", "Show completed and canceled cards in current mode", "1", "1", "0"),
			boardEnumParam("kind", "Card type", "all", "all", "issue", "ticket"),
		},
	}, func(ctx context.Context, in *boardLaneInput, _ bool) (boardPage, error) {
		scope, err := in.scope()
		if err != nil {
			return boardPage{}, err
		}
		return s.store.boardLane(ctx, scope, in.Cursor)
	})
}

func (s *Server) validateBoardQuery(ctx huma.Context, next func(huma.Context)) {
	query, err := url.ParseQuery(ctx.URL().RawQuery)
	if err == nil {
		params := ctx.Operation().Parameters
		for name, values := range query {
			known := slices.ContainsFunc(params, func(param *huma.Param) bool { return param.Name == name })
			if !known || len(values) != 1 || !utf8.ValidString(values[0]) ||
				(values[0] == "" && name != "search" && name != "cursor") {
				err = model.Problem("invalid_argument", "invalid board query")
				break
			}
		}
	}
	if err != nil {
		_, writer := humachi.Unwrap(ctx)
		s.fail(writer, model.Problem("invalid_argument", "invalid board query"))
		return
	}
	next(ctx)
}

func boardEnumParam(name, description, fallback string, values ...any) *huma.Param {
	param := queryString(name, description)
	param.Schema.Enum = values
	if fallback != "" {
		param.Schema.Default = fallback
	}
	return param
}

func (in *boardLaneInput) scope() (boardScope, error) {
	switch in.Status {
	case "pending", "active", "blocked", "completed", "canceled":
	default:
		return boardScope{}, model.Problem("invalid_argument", "invalid or missing board status")
	}
	filter := in.Filter
	switch filter {
	case "":
		filter = "current"
	case "current", "all", "attention":
	default:
		return boardScope{}, model.Problem("invalid_argument", "invalid board filter")
	}
	kind := in.Kind
	switch kind {
	case "":
		kind = "all"
	case "all", "issue", "ticket":
	default:
		return boardScope{}, model.Problem("invalid_argument", "invalid board kind")
	}
	if in.Completed != "" && in.Completed != "1" && in.Completed != "0" {
		return boardScope{}, model.Problem("invalid_argument", "completed must be 1 or 0")
	}
	return boardScope{
		Status: in.Status, Filter: filter, Kind: kind, Completed: in.Completed != "0",
		Search: storage.NormalizeBoardSearch(in.Search),
	}, nil
}
