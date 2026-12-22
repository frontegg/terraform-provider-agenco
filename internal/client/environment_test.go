package client

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	developmentID = "11111111-1111-4111-8111-111111111111"
	productionID  = "22222222-2222-4222-8222-222222222222"
	unknownID     = "33333333-3333-4333-8333-333333333333"
)

func encodeToken(t *testing.T, header, claims map[string]interface{}) string {
	t.Helper()
	encodedHeader, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	encodedClaims, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	encoding := base64.RawURLEncoding
	return encoding.EncodeToString(encodedHeader) + "." + encoding.EncodeToString(encodedClaims) + ".signature"
}

func environmentCredentialToken(t *testing.T, vendorID string) string {
	return encodeToken(t,
		map[string]interface{}{"alg": "RS256", "tokenIssuer": "frontegg"},
		map[string]interface{}{"type": "vendor", "vendorId": vendorID},
	)
}

func portalToken(t *testing.T, environments ...AccountEnvironment) string {
	return encodeToken(t,
		map[string]interface{}{"alg": "RS256"},
		map[string]interface{}{
			"type":         "tenantApiToken",
			"customClaims": map[string]interface{}{"accountEnvironments": environments},
		},
	)
}

func developmentEnvironment() AccountEnvironment {
	return AccountEnvironment{ID: developmentID, Name: "development", CreatedAt: "2026-08-03T12:59:32.000Z"}
}

func productionEnvironment() AccountEnvironment {
	return AccountEnvironment{ID: productionID, Name: "production", CreatedAt: "2026-08-11T07:09:31.000Z"}
}

type recordedRequest struct {
	path   string
	header http.Header
}

type fakeAPI struct {
	server   *httptest.Server
	token    string
	requests []recordedRequest
}

func newFakeAPI(t *testing.T, token string) *fakeAPI {
	t.Helper()
	api := &fakeAPI{token: token}
	api.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/auth/vendor" {
			_ = json.NewEncoder(writer).Encode(map[string]interface{}{"token": api.token, "expiresIn": 3600})
			return
		}
		api.requests = append(api.requests, recordedRequest{path: request.URL.Path, header: request.Header.Clone()})
		_, _ = writer.Write([]byte("[]"))
	}))
	t.Cleanup(api.server.Close)
	return api
}

func (api *fakeAPI) client(environmentID string) *Client {
	return NewClient(api.server.URL, "client-id", "client-secret", environmentID)
}

func callEveryRequestPath(t *testing.T, apiClient *Client) {
	t.Helper()
	if _, err := apiClient.ListSources(context.Background(), "app-id"); err != nil {
		t.Fatalf("ListSources: %v", err)
	}
	if _, err := apiClient.ImportOpenAPISchema(context.Background(), "app-id", []byte("{}"), "openapi.json"); err != nil {
		t.Fatalf("ImportOpenAPISchema: %v", err)
	}
}

func TestEnvironmentHeaderIsSentOnEveryRequest(t *testing.T) {
	api := newFakeAPI(t, portalToken(t, developmentEnvironment(), productionEnvironment()))

	callEveryRequestPath(t, api.client(productionID))

	if len(api.requests) != 2 {
		t.Fatalf("recorded %d requests, want 2", len(api.requests))
	}
	for _, request := range api.requests {
		if got := request.header.Get("frontegg-environment-id"); got != productionID {
			t.Errorf("%s: frontegg-environment-id = %q, want %q", request.path, got, productionID)
		}
	}
	if got := api.requests[1].header.Get("Content-Type"); !strings.HasPrefix(got, "multipart/form-data; boundary=") {
		t.Errorf("import Content-Type = %q, want multipart/form-data", got)
	}
}

func TestEnvironmentHeaderIsAbsentWhenUnset(t *testing.T) {
	api := newFakeAPI(t, environmentCredentialToken(t, developmentID))

	callEveryRequestPath(t, api.client(""))

	if len(api.requests) != 2 {
		t.Fatalf("recorded %d requests, want 2", len(api.requests))
	}
	for _, request := range api.requests {
		if values, present := request.header["Frontegg-Environment-Id"]; present {
			t.Errorf("%s: unexpected frontegg-environment-id %v", request.path, values)
		}
	}
}

func TestAuthenticateChecksRequestedEnvironment(t *testing.T) {
	portal := portalToken(t, developmentEnvironment(), productionEnvironment())
	portalWithoutEnvironments := encodeToken(t, map[string]interface{}{"alg": "RS256"}, map[string]interface{}{"type": "tenantApiToken"})

	cases := map[string]struct {
		token         string
		environmentID string
		wantError     string
	}{
		"portal token covering the environment":      {token: portal, environmentID: productionID},
		"portal token not covering the environment":  {token: portal, environmentID: unknownID, wantError: productionID},
		"portal token listing no environments":       {token: portalWithoutEnvironments, environmentID: productionID, wantError: "does not list"},
		"environment credential of the environment":  {token: environmentCredentialToken(t, productionID), environmentID: productionID},
		"environment credential of another one":      {token: environmentCredentialToken(t, developmentID), environmentID: productionID, wantError: developmentID},
		"unreadable token":                           {token: "opaque-token", environmentID: productionID, wantError: "could not be read"},
		"unreadable token without an environment ID": {token: "opaque-token"},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			api := newFakeAPI(t, testCase.token)

			err := api.client(testCase.environmentID).Authenticate(context.Background())

			if testCase.wantError == "" {
				if err != nil {
					t.Fatalf("Authenticate: %v", err)
				}
				return
			}
			var environmentError *EnvironmentError
			if !errors.As(err, &environmentError) {
				t.Fatalf("Authenticate error = %v, want an EnvironmentError", err)
			}
			if !strings.Contains(err.Error(), testCase.wantError) {
				t.Errorf("error %q does not mention %q", err, testCase.wantError)
			}
			if testCase.token != "opaque-token" && strings.Contains(err.Error(), testCase.token) {
				t.Error("error contains the token")
			}
		})
	}
}

func TestTokenRefreshStopsWhenEnvironmentIsNoLongerCovered(t *testing.T) {
	api := newFakeAPI(t, portalToken(t, developmentEnvironment(), productionEnvironment()))
	apiClient := api.client(productionID)
	if err := apiClient.Authenticate(context.Background()); err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	api.token = portalToken(t, developmentEnvironment())
	apiClient.tokenExpiry = time.Now().Add(-time.Minute)

	var environmentError *EnvironmentError
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := apiClient.ListSources(context.Background(), "app-id"); !errors.As(err, &environmentError) {
			t.Errorf("attempt %d: ListSources error = %v, want an EnvironmentError", attempt, err)
		}
	}
	if len(api.requests) != 0 {
		t.Errorf("%d API requests were sent after the mismatch", len(api.requests))
	}
}

func TestImplicitEnvironment(t *testing.T) {
	undated := AccountEnvironment{ID: unknownID, Name: "undated", CreatedAt: "not a date"}

	cases := map[string]struct {
		token         string
		environmentID string
		wantFound     bool
		wantID        string
	}{
		"oldest of several, whatever the order": {token: portalToken(t, productionEnvironment(), developmentEnvironment()), wantFound: true, wantID: developmentID},
		"several with an unreadable date":       {token: portalToken(t, productionEnvironment(), undated), wantFound: true},
		"environment ID is set":                 {token: portalToken(t, developmentEnvironment(), productionEnvironment()), environmentID: productionID},
		"only one environment":                  {token: portalToken(t, developmentEnvironment())},
		"environment credential":                {token: environmentCredentialToken(t, developmentID)},
		"unreadable token":                      {token: "opaque-token"},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			apiClient := newFakeAPI(t, testCase.token).client(testCase.environmentID)
			if err := apiClient.Authenticate(context.Background()); err != nil {
				t.Fatalf("Authenticate: %v", err)
			}

			environment, found := apiClient.ImplicitEnvironment()

			if found != testCase.wantFound || environment.ID != testCase.wantID {
				t.Errorf("ImplicitEnvironment() = %+v, %t; want ID %q, %t", environment, found, testCase.wantID, testCase.wantFound)
			}
		})
	}
}
