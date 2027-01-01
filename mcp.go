package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Every tool is one request to the API with the token of the agent, so the
// permissions are checked in a single place.

type apiResponse struct {
	bytes.Buffer
	header http.Header
	status int
}

func (r *apiResponse) Header() http.Header    { return r.header }
func (r *apiResponse) WriteHeader(status int) { r.status = status }

func (s *Server) handleMCP() http.HandlerFunc {
	h := mcp.NewStreamableHTTPHandler(s.mcpServer, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true,
		DisableLocalhostProtection: true, // Handler has checked Host for both modes
	})
	return func(w http.ResponseWriter, r *http.Request) {
		if s.agent(r) == nil {
			writeJSONError(w, http.StatusUnauthorized, "agent token required")
			return
		}
		// A plan can take longer than the server's usual limit.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Minute))
		h.ServeHTTP(w, r)
	}
}

type planInput struct {
	Base string `json:"base" jsonschema:"revision from get_configuration that the values are based on"`
	machineParams
}

type proposeInput struct {
	planInput
	Preview string `json:"preview" jsonschema:"revision returned by plan_change"`
}

func addTool[In any](server *mcp.Server, readOnly bool, name, description string, call func(context.Context, In) *apiResponse) {
	tool := &mcp.Tool{Name: name, Description: description, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly}}
	mcp.AddTool(server, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		resp := call(ctx, in)
		return &mcp.CallToolResult{IsError: resp.status >= 400, Content: []mcp.Content{&mcp.TextContent{Text: resp.String()}}}, nil, nil
	})
}

// mcpServer offers only what the agent may do. It is made for each request.
func (s *Server) mcpServer(r *http.Request) *mcp.Server {
	agent := s.agent(r)
	if agent == nil { // revoked a moment ago
		return nil
	}
	call := func(ctx context.Context, method, path string, body any) *apiResponse {
		resp := &apiResponse{header: http.Header{}, status: http.StatusOK}
		data, err := json.Marshal(body)
		if err == nil {
			var req *http.Request
			if req, err = http.NewRequestWithContext(ctx, method, path, bytes.NewReader(data)); err == nil {
				req.Header.Set("Authorization", r.Header.Get("Authorization"))
				s.mux.ServeHTTP(resp, req)
				return resp
			}
		}
		writeJSONError(resp, http.StatusBadRequest, err.Error())
		return resp
	}
	get := func(ctx context.Context, path string, query url.Values) *apiResponse {
		if len(query) > 0 {
			path += "?" + query.Encode()
		}
		return call(ctx, http.MethodGet, path, nil)
	}

	server := mcp.NewServer(&mcp.Implementation{Name: "khnum", Version: versionString()}, nil)
	addTool(server, true, "get_overview", "Health of machines and services, open problems and gaps.",
		func(ctx context.Context, in struct {
			Scope string `json:"scope,omitempty" jsonschema:"check scope, the default one when left out"`
		}) *apiResponse {
			query := url.Values{}
			if in.Scope != "" {
				query.Set("scope", in.Scope)
			}
			return get(ctx, "/api/overview", query)
		})
	if agent.Recheck {
		addTool(server, false, "run_check", "Measure one declared check now. Returns an operation, read its result with get_check_run.",
			func(ctx context.Context, in struct {
				CheckID string `json:"check_id"`
			}) *apiResponse {
				return call(ctx, http.MethodPost, "/api/rechecks", in)
			})
	}
	addTool(server, true, "get_check_run", "Result of run_check.",
		func(ctx context.Context, in struct {
			ID string `json:"id" jsonschema:"operation id"`
		}) *apiResponse {
			return get(ctx, "/api/rechecks/"+url.PathEscape(in.ID), nil)
		})
	if s.config().Declaration == nil {
		return server
	}
	addTool(server, true, "get_configuration", "Declared configuration of the machines, its revision, the latest proposals and what the machine did with the accepted branch.",
		func(ctx context.Context, _ struct{}) *apiResponse { return get(ctx, "/api/declaration", nil) })
	addTool(server, true, "get_change", "Result of one proposal: its review, whether it is in the accepted branch, whether the machine has read it and the state and health of every role.",
		func(ctx context.Context, in struct {
			Revision string `json:"revision" jsonschema:"revision returned by propose_change"`
		}) *apiResponse {
			return get(ctx, changePath+url.PathEscape(in.Revision), nil)
		})
	addTool(server, true, "list_events", "New states of proposals and of the machine, oldest first. Skip an id you have already handled.",
		func(ctx context.Context, in struct {
			After int64 `json:"after,omitempty" jsonschema:"next from the previous answer"`
		}) *apiResponse {
			return get(ctx, "/api/events", url.Values{"after": {strconv.FormatInt(in.After, 10)}})
		})
	if len(agent.Propose) > 0 {
		addTool(server, true, "plan_change", "Show the difference and effects of an edit without saving it. Send the whole entry of one machine from get_configuration with the new values. Lists are replaced, so keep the items that stay.",
			func(ctx context.Context, in planInput) *apiResponse {
				return call(ctx, http.MethodPost, "/api/declaration", declarationEdit{Base: in.Base, machineParams: in.machineParams})
			})
		addTool(server, false, "propose_change", "Send an edit shown by plan_change for review. Changes no machine. Repeating the same proposal returns the same revision.",
			func(ctx context.Context, in proposeInput) *apiResponse {
				if in.Preview == "" { // would be another plan
					resp := &apiResponse{header: http.Header{}}
					writeJSONError(resp, http.StatusBadRequest, "preview is required")
					return resp
				}
				return call(ctx, http.MethodPost, "/api/declaration", declarationEdit{Base: in.Base, machineParams: in.machineParams, SaveOn: in.Preview, Review: true})
			})
	}
	return server
}
