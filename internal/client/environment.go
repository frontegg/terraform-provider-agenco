package client

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	environmentIDHeader         = "frontegg-environment-id"
	environmentCredentialIssuer = "frontegg"
)

// AccountEnvironment is one environment a portal API token can act on.
type AccountEnvironment struct {
	ID        string `json:"id"`
	Name      string `json:"environmentName"`
	CreatedAt string `json:"createdAt"`
}

// EnvironmentError reports credentials that cannot act on the requested environment.
type EnvironmentError struct {
	Message string
}

func (e *EnvironmentError) Error() string {
	return e.Message
}

type tokenEnvironments struct {
	isEnvironmentCredential bool
	vendorID                string
	accountEnvironments     []AccountEnvironment
}

// ImplicitEnvironment returns the environment the API falls back to when a token covers several and none was requested.
// Its ID is empty when the token does not say which environment is the oldest.
func (c *Client) ImplicitEnvironment() (AccountEnvironment, bool) {
	if c.environmentID != "" {
		return AccountEnvironment{}, false
	}

	c.mu.RLock()
	token := c.accessToken
	c.mu.RUnlock()

	environments, err := readTokenEnvironments(token)
	if err != nil || environments.isEnvironmentCredential || len(environments.accountEnvironments) < 2 {
		return AccountEnvironment{}, false
	}
	return oldestEnvironment(environments.accountEnvironments), true
}

// checkEnvironment is needed because the API silently uses another environment instead of rejecting a wrong ID.
func checkEnvironment(token, environmentID string) error {
	environments, err := readTokenEnvironments(token)
	if err != nil {
		return &EnvironmentError{Message: fmt.Sprintf(
			"environment %q could not be verified because the access token could not be read: %s", environmentID, err)}
	}

	if environments.isEnvironmentCredential {
		if environments.vendorID == environmentID {
			return nil
		}
		return &EnvironmentError{Message: fmt.Sprintf(
			"the credentials belong to environment %q, not %q", environments.vendorID, environmentID)}
	}

	if len(environments.accountEnvironments) == 0 {
		return &EnvironmentError{Message: fmt.Sprintf(
			"environment %q could not be verified because the access token does not list any environments", environmentID)}
	}

	available := make([]string, 0, len(environments.accountEnvironments))
	for _, environment := range environments.accountEnvironments {
		if environment.ID == environmentID {
			return nil
		}
		available = append(available, fmt.Sprintf("%s (%s)", environment.ID, environment.Name))
	}
	return &EnvironmentError{Message: fmt.Sprintf(
		"the credentials do not cover environment %q. Available environments: %s", environmentID, strings.Join(available, ", "))}
}

func readTokenEnvironments(token string) (tokenEnvironments, error) {
	segments := strings.Split(token, ".")
	if len(segments) != 3 {
		return tokenEnvironments{}, errors.New("it is not a JWT")
	}

	var header struct {
		TokenIssuer string `json:"tokenIssuer"`
	}
	if err := decodeTokenSegment(segments[0], &header); err != nil {
		return tokenEnvironments{}, err
	}

	var claims struct {
		VendorID     string `json:"vendorId"`
		CustomClaims struct {
			AccountEnvironments []AccountEnvironment `json:"accountEnvironments"`
		} `json:"customClaims"`
	}
	if err := decodeTokenSegment(segments[1], &claims); err != nil {
		return tokenEnvironments{}, err
	}

	return tokenEnvironments{
		isEnvironmentCredential: header.TokenIssuer == environmentCredentialIssuer,
		vendorID:                claims.VendorID,
		accountEnvironments:     claims.CustomClaims.AccountEnvironments,
	}, nil
}

func decodeTokenSegment(segment string, out interface{}) error {
	decoded, err := base64.RawURLEncoding.DecodeString(segment)
	if err != nil {
		return errors.New("it is not valid base64")
	}
	if err := json.Unmarshal(decoded, out); err != nil {
		return errors.New("it has an unexpected format")
	}
	return nil
}

func oldestEnvironment(environments []AccountEnvironment) AccountEnvironment {
	var oldest AccountEnvironment
	var oldestCreatedAt time.Time

	for index, environment := range environments {
		createdAt, err := time.Parse(time.RFC3339, environment.CreatedAt)
		if err != nil {
			return AccountEnvironment{}
		}
		if index == 0 || createdAt.Before(oldestCreatedAt) {
			oldest, oldestCreatedAt = environment, createdAt
		}
	}
	return oldest
}
