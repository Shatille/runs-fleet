package testbox

import (
	"encoding/base64"
	"testing"
)

func TestAccessTokenClaims(t *testing.T) {
	jwt := base64.RawURLEncoding.EncodeToString([]byte(`{"typ":"at+jwt"}`)) + ".signed.parts"
	if !accessToken(jwt, "", "") || accessToken("eyJ0eXAiOiJKV1QifQ.signed.parts", "", "id") {
		t.Fatal("token type check")
	}
}
