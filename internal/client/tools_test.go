package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// fakeToolsAPI serves the tool routes over an in-memory tool set. Lists come back two per page so
// that any caller ignoring pagination misses tools.
type fakeToolsAPI struct {
	tools    []InternalTool  // what the application holds
	document []InternalTool  // what importing the document yields
	gone     map[string]bool // tool IDs whose delete answers 404
	// upsert answers with an empty list instead of the tools it wrote
	emptyUpsertReply bool

	upsert  UpsertToolsRequest
	deleted []string
}

func (f *fakeToolsAPI) client(t *testing.T) *Client {
	t.Helper()
	const pageSize = 2

	reply := func(w http.ResponseWriter, body any) {
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("encode response: %v", err)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /auth/vendor", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, authResponse{Token: "test-token", ExpiresIn: 3600})
	})
	mux.HandleFunc("GET "+internalToolsPath, func(w http.ResponseWriter, r *http.Request) {
		var matching []InternalTool
		for _, tool := range f.tools {
			if source := r.URL.Query().Get("sourceId"); source == "" || source == tool.SourceID {
				matching = append(matching, tool)
			}
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("_offset"))
		start := min(page*pageSize, len(matching))
		reply(w, map[string]any{
			"items":     matching[start:min(start+pageSize, len(matching))],
			"_metadata": map[string]int{"totalPages": (len(matching) + pageSize - 1) / pageSize},
		})
	})
	mux.HandleFunc("POST "+internalToolsPath+"/openapi/import", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, f.document)
	})
	mux.HandleFunc("POST "+internalToolsPath+"/upsert", func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&f.upsert); err != nil {
			t.Errorf("decode upsert request: %v", err)
		}
		if f.emptyUpsertReply {
			reply(w, []InternalTool{})
			return
		}
		upserted := slices.Clone(f.upsert.Tools)
		for i := range upserted {
			upserted[i].ID = "id-" + upserted[i].Name
		}
		reply(w, upserted)
	})
	mux.HandleFunc("DELETE "+internalToolsPath+"/type", func(http.ResponseWriter, *http.Request) {
		t.Error("the delete-by-type route spans every source and must not be called")
	})
	mux.HandleFunc("DELETE "+internalToolsPath+"/{toolId}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("toolId")
		f.deleted = append(f.deleted, id)
		if f.gone[id] {
			w.WriteHeader(http.StatusNotFound)
		}
	})

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return NewClient(server.URL, "client-id", "secret", "")
}

func tool(name, sourceID string, isActive bool) InternalTool {
	return InternalTool{ID: "id-" + name, Name: name, SourceID: sourceID, IsActive: isActive}
}

func document(names ...string) []InternalTool {
	tools := make([]InternalTool, 0, len(names))
	for _, name := range names {
		tools = append(tools, InternalTool{Name: name})
	}
	return tools
}

func TestDeleteSourceToolsLeavesOtherSourcesAlone(t *testing.T) {
	api := &fakeToolsAPI{
		tools: []InternalTool{
			tool("a", "orders", true),
			tool("x", "billing", true),
			tool("b", "orders", true),
			tool("c", "orders", false),
		},
		gone: map[string]bool{"id-b": true},
	}

	if err := api.client(t).DeleteSourceTools(context.Background(), "app", "orders"); err != nil {
		t.Fatalf("DeleteSourceTools: %v", err)
	}

	if want := []string{"id-a", "id-b", "id-c"}; !slices.Equal(api.deleted, want) {
		t.Errorf("deleted = %v, want %v", api.deleted, want)
	}
}

func TestDeleteSourceToolsRefusesAnEmptySource(t *testing.T) {
	api := &fakeToolsAPI{tools: []InternalTool{tool("a", "orders", true), tool("b", "", true)}}

	if err := api.client(t).DeleteSourceTools(context.Background(), "app", ""); err == nil {
		t.Error("err = nil, want a refusal")
	}
	if len(api.deleted) != 0 {
		t.Errorf("deleted = %v, want nothing", api.deleted)
	}
}

// Prune decides from the document, not from what upsert answers: a tool that was just written
// must survive a response that fails to list it.
func TestImportPruneIgnoresUpsertResponse(t *testing.T) {
	api := &fakeToolsAPI{
		tools:            []InternalTool{tool("a", "orders", true), tool("c", "orders", true)},
		document:         document("a"),
		emptyUpsertReply: true,
	}

	_, pruned, err := api.client(t).ImportAndUpsertTools(
		context.Background(), "app", "orders", "openapi", []byte("{}"), "api.json", true)
	if err != nil {
		t.Fatalf("ImportAndUpsertTools: %v", err)
	}

	if want := []string{"id-c"}; pruned != 1 || !slices.Equal(api.deleted, want) {
		t.Errorf("pruned = %d, deleted = %v, want 1, %v", pruned, api.deleted, want)
	}
}

func TestImportPrunesToolsMissingFromDocument(t *testing.T) {
	cases := []struct {
		name        string
		prune       bool
		wantDeleted []string
	}{
		{"prune", true, []string{"id-c"}},
		{"keep", false, nil},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			api := &fakeToolsAPI{
				tools: []InternalTool{
					tool("a", "orders", true),
					tool("b", "orders", true),
					tool("c", "orders", true), // on the second page
					tool("x", "billing", true),
				},
				document: document("a", "b", "d"),
			}

			count, pruned, err := api.client(t).ImportAndUpsertTools(
				context.Background(), "app", "orders", "openapi", []byte("{}"), "api.json", testCase.prune)
			if err != nil {
				t.Fatalf("ImportAndUpsertTools: %v", err)
			}

			if count != 3 || pruned != len(testCase.wantDeleted) {
				t.Errorf("count, pruned = %d, %d, want 3, %d", count, pruned, len(testCase.wantDeleted))
			}
			if !slices.Equal(api.deleted, testCase.wantDeleted) {
				t.Errorf("deleted = %v, want %v", api.deleted, testCase.wantDeleted)
			}
		})
	}
}

func TestImportRefusesToTakeOverToolsOutsideTheSource(t *testing.T) {
	api := &fakeToolsAPI{
		tools: []InternalTool{
			tool("a", "orders", true),
			tool("b", "billing", true),
			tool("unattached", "", true),
		},
		document: document("a", "b", "unattached"),
	}

	_, _, err := api.client(t).ImportAndUpsertTools(
		context.Background(), "app", "orders", "openapi", []byte("{}"), "api.json", true)

	if err == nil || !strings.Contains(err.Error(), "b (source billing)") ||
		!strings.Contains(err.Error(), "unattached (no source)") || strings.Contains(err.Error(), "a (") {
		t.Errorf("err = %v, want one naming b with its source and unattached, but not a", err)
	}
	if len(api.upsert.Tools) != 0 || len(api.deleted) != 0 {
		t.Errorf("upserted %d tools and deleted %v, want nothing written", len(api.upsert.Tools), api.deleted)
	}
}

func TestImportMatchesNamesWithoutRegardToCase(t *testing.T) {
	api := &fakeToolsAPI{
		tools:    []InternalTool{tool("getusers", "orders", false), tool("GetInvoices", "billing", true)},
		document: document("GetUsers"),
	}
	_, pruned, err := api.client(t).ImportAndUpsertTools(
		context.Background(), "app", "orders", "openapi", []byte("{}"), "api.json", true)
	if err != nil {
		t.Fatalf("ImportAndUpsertTools: %v", err)
	}
	if pruned != 0 || len(api.deleted) != 0 {
		t.Errorf("pruned %d, deleted %v, want the renamed tool kept", pruned, api.deleted)
	}
	if len(api.upsert.Tools) != 1 || api.upsert.Tools[0].IsActive {
		t.Errorf("upserted %+v, want the one tool still switched off", api.upsert.Tools)
	}

	api.document = document("getinvoices")
	_, _, err = api.client(t).ImportAndUpsertTools(
		context.Background(), "app", "orders", "openapi", []byte("{}"), "api.json", true)
	if err == nil || !strings.Contains(err.Error(), "getinvoices (source billing)") {
		t.Errorf("err = %v, want a refusal to take over billing's tool", err)
	}
}

func TestImportRefusesToPruneFromEmptyDocument(t *testing.T) {
	api := &fakeToolsAPI{
		tools:    []InternalTool{tool("a", "orders", true)},
		document: document(),
	}

	_, _, err := api.client(t).ImportAndUpsertTools(
		context.Background(), "app", "orders", "openapi", []byte("{}"), "api.json", true)

	if err == nil || !strings.Contains(err.Error(), "produced no tools") {
		t.Errorf("err = %v, want one saying the document produced no tools", err)
	}
	if len(api.deleted) != 0 {
		t.Errorf("deleted = %v, want nothing", api.deleted)
	}
}

func TestImportKeepsActiveStatus(t *testing.T) {
	api := &fakeToolsAPI{
		tools: []InternalTool{
			tool("b", "orders", true),
			tool("c", "orders", true),
			tool("a", "orders", false), // on the second page
		},
		document: document("a", "b", "d"),
	}

	_, _, err := api.client(t).ImportAndUpsertTools(
		context.Background(), "app", "orders", "openapi", []byte("{}"), "api.json", false)
	if err != nil {
		t.Fatalf("ImportAndUpsertTools: %v", err)
	}

	got := map[string]bool{}
	for _, sent := range api.upsert.Tools {
		got[sent.Name] = sent.IsActive
	}
	for name, want := range map[string]bool{"a": false, "b": true, "d": true} {
		if isActive, sent := got[name]; !sent || isActive != want {
			t.Errorf("tool %q: sent = %t, isActive = %t, want isActive = %t", name, sent, isActive, want)
		}
	}
}
