package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const (
	resourceMetaLimit    = 64 << 10
	metaNamespacePattern = `^[a-z][a-z0-9_-]{0,63}$`
)

var metaNamespace = regexp.MustCompile(metaNamespacePattern)

func (s *Server) registerResourceMeta(api *httpAPI) {
	for _, resource := range []struct{ table, name string }{{"issues", "Issue"}, {"tickets", "Ticket"}} {
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			op := huma.Operation{
				Method: method, Path: coreResourcePrefix + resource.table + "/{id}/meta/{namespace}",
				OperationID: strings.ToLower(method) + resource.name + "Meta",
				Tags:        []string{"Operator"}, Summary: "Read or replace one " + resource.name + " meta namespace",
				Security: bearerSecurity(operatorBearer),
				Parameters: []*huma.Param{
					{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: huma.TypeString}},
					{Name: "namespace", In: "path", Required: true, Schema: &huma.Schema{Type: huma.TypeString, Pattern: metaNamespacePattern}},
				},
				Responses: map[string]*huma.Response{
					"400": api.coreError("Invalid ID, namespace or JSON value"),
					"401": api.coreError("Operator credential required"),
					"403": api.coreError("Operator request forbidden"),
					"404": api.coreError("Resource not found"),
					"503": api.coreError("Resource meta unavailable"),
				},
			}
			schema := &huma.Schema{Type: huma.TypeObject, AdditionalProperties: true}
			if method == http.MethodPut {
				op.RequestBody = &huma.RequestBody{Required: true, Description: "JSON object, up to 64 KiB", Content: jsonContent(schema)}
				op.Responses["204"] = &huma.Response{Description: "Namespace saved"}
				op.Responses["413"] = api.coreError("JSON object exceeds 64 KiB")
			} else {
				op.Responses["200"] = jsonResponse("Namespace value or an empty object", schema)
			}
			api.registerRaw(op, s.observeResourceHTTP(s.resourceMetaHandler(resource.table)).ServeHTTP)
		}
	}
}

func (s *Server) resourceMetaHandler(table string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authorizeOperator(w, r) {
			return
		}
		id, namespace := chi.URLParam(r, "id"), chi.URLParam(r, "namespace")
		if id == "" || !metaNamespace.MatchString(namespace) {
			s.fail(w, model.Problem("invalid_argument", "invalid meta resource or namespace"))
			return
		}
		// table is selected when registering the two resource routes. The JSON
		// path cannot contain quotes or separators after namespace validation.
		path := "$." + namespace
		ctx := r.Context()
		if r.Method == http.MethodGet {
			var raw string
			err := s.store.database().QueryRowContext(ctx, "SELECT COALESCE(json_extract(meta,?), '{}') FROM "+table+" WHERE id=?", path, id).Scan(&raw)
			if errors.Is(err, sql.ErrNoRows) {
				s.fail(w, model.Problem("not_found", "resource not found"))
			} else if err != nil {
				s.fail(w, storageError())
			} else {
				s.write(w, http.StatusOK, json.RawMessage(raw))
			}
			return
		}
		raw, err := io.ReadAll(httpMaxBytesReader(w, r.Body, resourceMetaLimit))
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			s.write(w, http.StatusRequestEntityTooLarge, coreHTTPError{Error: model.Problem("invalid_argument", "meta value exceeds 64 KiB")})
			return
		}
		var object map[string]json.RawMessage
		if err != nil || json.Unmarshal(raw, &object) != nil || object == nil {
			s.fail(w, model.Problem("invalid_argument", "meta value must be a JSON object"))
			return
		}
		result, err := s.store.database().ExecContext(ctx, "UPDATE "+table+" SET meta=json_set(meta,?,json(?)) WHERE id=?", path, string(raw), id)
		if err != nil {
			s.fail(w, storageError())
			return
		}
		n, err := result.RowsAffected()
		if err != nil {
			s.fail(w, storageError())
		} else if n == 0 {
			s.fail(w, model.Problem("not_found", "resource not found"))
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
	}
}
