package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-log/tflog"
)

const (
	internalToolsPath = appIntegrationsPrefix + "/resources/internal-tools/v1"
	toolsPageSize     = 50
)

// InternalTool is a single tool exposed through the MCP gateway.
type InternalTool struct {
	ID                 string                 `json:"id,omitempty"`
	VendorID           string                 `json:"vendorId,omitempty"`
	AppID              string                 `json:"appId,omitempty"`
	Name               string                 `json:"name"`
	Description        string                 `json:"description"`
	OriginalMethod     string                 `json:"originalMethod,omitempty"`
	OriginalPath       string                 `json:"originalPath,omitempty"`
	IsActive           bool                   `json:"isActive"`
	Schema             map[string]interface{} `json:"schema,omitempty"`
	AuthenticationType string                 `json:"authenticationType,omitempty"`
	SourceID           string                 `json:"sourceId,omitempty"`
	ToolType           string                 `json:"toolType,omitempty"`
}

// UpsertToolsRequest replaces the tool set for an application and tool type.
type UpsertToolsRequest struct {
	AppID    string         `json:"appId"`
	ToolType string         `json:"toolType,omitempty"`
	Tools    []InternalTool `json:"tools"`
}

// UpdateToolRequest patches the mutable fields of an already-imported tool.
type UpdateToolRequest struct {
	AppID              string                 `json:"appId"`
	Name               *string                `json:"name,omitempty"`
	Description        *string                `json:"description,omitempty"`
	IsActive           *bool                  `json:"isActive,omitempty"`
	OriginalMethod     *string                `json:"originalMethod,omitempty"`
	OriginalPath       *string                `json:"originalPath,omitempty"`
	AuthenticationType *string                `json:"authenticationType,omitempty"`
	SourceID           *string                `json:"sourceId,omitempty"`
	OutputSchema       map[string]interface{} `json:"outputSchema,omitempty"`
}

// ImportOpenAPISchema turns an OpenAPI document into tool definitions without persisting them.
func (c *Client) ImportOpenAPISchema(ctx context.Context, appID string, schema []byte, filename string) ([]InternalTool, error) {
	return c.importSchema(ctx, appID, schema, filename, "openapi", internalToolsPath+"/openapi/import")
}

// ImportGraphQLSchema turns a GraphQL schema into tool definitions without persisting them.
func (c *Client) ImportGraphQLSchema(ctx context.Context, appID string, schema []byte, filename string) ([]InternalTool, error) {
	return c.importSchema(ctx, appID, schema, filename, "graphql", internalToolsPath+"/graphql/import")
}

func (c *Client) importSchema(ctx context.Context, appID string, schema []byte, filename, fieldName, path string) ([]InternalTool, error) {
	token, err := c.accessTokenValue(ctx)
	if err != nil {
		return nil, err
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("appId", appID); err != nil {
		return nil, fmt.Errorf("write appId field: %w", err)
	}
	part, err := writer.CreateFormFile(fieldName, filename)
	if err != nil {
		return nil, fmt.Errorf("create form file: %w", err)
	}
	if _, err := part.Write(schema); err != nil {
		return nil, fmt.Errorf("write schema content: %w", err)
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("close multipart writer: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, &body)
	if err != nil {
		return nil, fmt.Errorf("build import request: %w", err)
	}
	c.setRequestHeaders(req, token, writer.FormDataContentType())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("execute import request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	payload, _ := io.ReadAll(resp.Body)
	if !isSuccess(resp.StatusCode) {
		return nil, &APIError{
			StatusCode: resp.StatusCode,
			Method:     http.MethodPost,
			Path:       path,
			Body:       string(payload),
			TraceID:    resp.Header.Get("frontegg-trace-id"),
		}
	}

	var tools []InternalTool
	if err := json.Unmarshal(payload, &tools); err != nil {
		return nil, fmt.Errorf("decode import response: %w", err)
	}

	tflog.Info(ctx, "imported schema", map[string]interface{}{"tools": len(tools), "path": path})
	return tools, nil
}

func (c *Client) UpsertTools(ctx context.Context, req UpsertToolsRequest) ([]InternalTool, error) {
	var tools []InternalTool
	if err := c.post(ctx, internalToolsPath+"/upsert", req, &tools); err != nil {
		return nil, err
	}
	return tools, nil
}

// ImportAndUpsertTools imports a schema and persists the resulting tools against a source. With
// prune set it then deletes the source's tools that the document does not contain. It returns the
// number of tools written and the number pruned.
func (c *Client) ImportAndUpsertTools(ctx context.Context, appID, sourceID, schemaType string, schema []byte, filename string, prune bool) (int, int, error) {
	var tools []InternalTool
	var err error

	switch schemaType {
	case "openapi":
		tools, err = c.ImportOpenAPISchema(ctx, appID, schema, filename)
	case "graphql":
		tools, err = c.ImportGraphQLSchema(ctx, appID, schema, filename)
	default:
		return 0, 0, fmt.Errorf("unsupported schema type %q", schemaType)
	}
	if err != nil {
		return 0, 0, err
	}
	if len(tools) == 0 {
		if prune {
			return 0, 0, errors.New("the document produced no tools, so nothing was pruned; " +
				"to remove a source's tools, destroy the resource")
		}
		return 0, 0, nil
	}

	// The whole application is listed, not just the source: a tool name is unique per application,
	// so upserting a name held by a tool outside this source would move that tool here and
	// overwrite it, and a later prune or destroy would delete it.
	applicationTools, err := c.ListTools(ctx, appID, "")
	if err != nil {
		return 0, 0, err
	}
	// The API matches tool names without regard to case, so names differing only in case are one
	// tool: upserting GetUsers rewrites getUsers.
	key := strings.ToLower
	var existing []InternalTool
	owners := make(map[string]string, len(applicationTools))
	active := make(map[string]bool, len(applicationTools))
	for _, tool := range applicationTools {
		owners[key(tool.Name)] = tool.SourceID
		if tool.SourceID == sourceID {
			existing = append(existing, tool)
			active[key(tool.Name)] = tool.IsActive
		}
	}
	var taken []string
	for _, tool := range tools {
		switch owner, exists := owners[key(tool.Name)]; {
		case !exists || owner == sourceID:
		case owner == "":
			taken = append(taken, tool.Name+" (no source)")
		default:
			taken = append(taken, fmt.Sprintf("%s (source %s)", tool.Name, owner))
		}
	}
	if len(taken) > 0 {
		return 0, 0, fmt.Errorf("%d tool names in the document already belong to tools outside this source, "+
			"and importing would take those tools over: %s", len(taken), strings.Join(taken, ", "))
	}

	toolType := "REST"
	if schemaType == "graphql" {
		toolType = "GRAPHQL"
	}
	for i := range tools {
		tools[i].SourceID = sourceID
		// Upsert writes isActive from the payload, so always sending true would re-enable tools
		// that were switched off. Only tools new to the source start active.
		isActive, found := active[key(tools[i].Name)]
		tools[i].IsActive = isActive || !found
		// The import response stamps each tool with its type, but upsert takes the type once at
		// the top level and overwrites the per-tool value. Clear it so the payload matches what
		// the dashboard sends.
		tools[i].ToolType = ""
	}

	upserted, err := c.UpsertTools(ctx, UpsertToolsRequest{AppID: appID, ToolType: toolType, Tools: tools})
	if err != nil {
		return 0, 0, err
	}
	if !prune {
		return len(upserted), 0, nil
	}

	// Matched on the names sent, which are the upsert key, rather than on the response: a tool the
	// response left out would otherwise be deleted right after it was written.
	imported := make(map[string]bool, len(tools))
	for _, tool := range tools {
		imported[key(tool.Name)] = true
	}
	stale := slices.DeleteFunc(existing, func(tool InternalTool) bool { return imported[key(tool.Name)] })
	pruned, err := c.deleteTools(ctx, appID, stale)
	if err != nil {
		return 0, 0, err
	}
	return len(upserted), pruned, nil
}

// ListTools walks every page of an application's tools, optionally narrowed to one source.
func (c *Client) ListTools(ctx context.Context, appID, sourceID string) ([]InternalTool, error) {
	var all []InternalTool

	for offset := 0; ; offset++ {
		path := withQuery(internalToolsPath, map[string]string{
			"appId":    appID,
			"sourceId": sourceID,
			"_limit":   strconv.Itoa(toolsPageSize),
			"_offset":  strconv.Itoa(offset),
		})

		var page struct {
			Items    []InternalTool `json:"items"`
			Metadata struct {
				TotalPages int `json:"totalPages"`
			} `json:"_metadata"`
		}
		if err := c.get(ctx, path, &page); err != nil {
			return nil, err
		}

		all = append(all, page.Items...)
		if len(page.Items) == 0 || offset+1 >= page.Metadata.TotalPages {
			return all, nil
		}
	}
}

// GetTool returns one tool by ID, or nil when it is gone.
func (c *Client) GetTool(ctx context.Context, appID, toolID string) (*InternalTool, error) {
	var tools []InternalTool
	path := withQuery(internalToolsPath+"/with-schema", map[string]string{"appId": appID, "toolIds": toolID})

	err := c.get(ctx, path, &tools)
	if IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for i := range tools {
		if tools[i].ID == toolID {
			return &tools[i], nil
		}
	}
	return nil, nil
}

func (c *Client) UpdateTool(ctx context.Context, toolID string, req UpdateToolRequest) error {
	return c.patch(ctx, fmt.Sprintf("%s/%s", internalToolsPath, toolID), req, nil)
}

func (c *Client) DeleteTool(ctx context.Context, appID, toolID string) error {
	path := withQuery(fmt.Sprintf("%s/%s", internalToolsPath, toolID), map[string]string{"appId": appID})
	return c.delete(ctx, path)
}

// DeleteSourceTools removes every tool of one source. Tools go one by one because the API's bulk
// route selects by tool type, which spans every source of the application.
func (c *Client) DeleteSourceTools(ctx context.Context, appID, sourceID string) error {
	if sourceID == "" {
		// An empty source lists, and would delete, every tool of the application.
		return errors.New("a source ID is required to delete a source's tools")
	}
	tools, err := c.ListTools(ctx, appID, sourceID)
	if err != nil {
		return err
	}
	_, err = c.deleteTools(ctx, appID, tools)
	return err
}

// deleteTools deletes each tool and returns how many this call removed. A tool that is already
// gone is not an error: deleting a source cascades to its tools.
func (c *Client) deleteTools(ctx context.Context, appID string, tools []InternalTool) (int, error) {
	deleted := 0
	for _, tool := range tools {
		err := c.DeleteTool(ctx, appID, tool.ID)
		if IsNotFound(err) {
			continue
		}
		if err != nil {
			return deleted, fmt.Errorf("delete tool %q: %w", tool.Name, err)
		}
		deleted++
	}
	return deleted, nil
}
