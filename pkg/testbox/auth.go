// Package testbox brokers repository-scoped access to single-use CI jobs.
package testbox

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
)

func accessToken(raw, typ, use string) bool {
	encoded, _, _ := strings.Cut(raw, ".")
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return false
	}
	var h struct{ Typ string }
	if json.Unmarshal(data, &h) != nil {
		return false
	}
	return strings.EqualFold(h.Typ, "at+jwt") || typ == "Bearer" || use == "access"
}

// NewVerifier discovers signing keys and validates access tokens issued for resource.
func NewVerifier(ctx context.Context, issuer, resource string) (Verify, error) {
	provider, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, err
	}
	v := provider.Verifier(&oidc.Config{ClientID: resource})
	return func(ctx context.Context, raw string) (Principal, error) {
		token, err := v.Verify(ctx, raw)
		if err != nil {
			return Principal{}, err
		}
		var c struct {
			Type  string   `json:"typ"`
			Use   string   `json:"token_use"`
			Scope string   `json:"scope"`
			Repos []string `json:"testbox_repositories"`
		}
		if err = token.Claims(&c); err != nil {
			return Principal{}, err
		}
		if !accessToken(raw, c.Type, c.Use) || token.Subject == "" || !slices.Contains(strings.Fields(c.Scope), "testbox") {
			return Principal{}, errors.New("missing TestBox access grant")
		}
		return Principal{Owner: issuer + "#" + token.Subject, Repos: c.Repos}, nil
	}, nil
}
