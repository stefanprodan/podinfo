// Copyright 2021 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"

	"github.com/stefanprodan/podinfo/v7/pkg/fscache"
	"github.com/stefanprodan/podinfo/v7/pkg/token"
)

const (
	testSecret  = "test-secret-0123456789-0123456789"
	otherSecret = "other-secret-0123456789-0123456789"
)

func tokenService(t *testing.T, secret string) *token.Service {
	t.Helper()
	key, err := token.NewStatic(secret)
	if err != nil {
		t.Fatal(err)
	}
	return token.NewService(key)
}

func postToken(srv *Server, contentType, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rr := httptest.NewRecorder()
	http.HandlerFunc(srv.tokenGenerateHandler).ServeHTTP(rr, req)
	return rr
}

func issueToken(t *testing.T, srv *Server, contentType, body string) TokenResponse {
	t.Helper()
	rr := postToken(srv, contentType, body)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST /token returned %d: %s", rr.Code, rr.Body.String())
	}
	var resp TokenResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func getValidate(srv *Server, authorization string, query url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/token/validate?"+query.Encode(), nil)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	rr := httptest.NewRecorder()
	http.HandlerFunc(srv.tokenValidateHandler).ServeHTTP(rr, req)
	return rr
}

func signToken(t *testing.T, method jwt.SigningMethod, secret string, claims token.Claims) string {
	t.Helper()
	signed, err := jwt.NewWithClaims(method, claims).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// signPayload signs a payload that token.Claims cannot produce.
func signPayload(t *testing.T, payload jwt.MapClaims) string {
	t.Helper()
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, payload).SignedString([]byte(testSecret))
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestTokenHandler(t *testing.T) {
	srv := NewMockServer()
	rr := postToken(srv, "", "test-user")
	if rr.Code != http.StatusOK {
		t.Fatalf("got status %d, want %d", rr.Code, http.StatusOK)
	}

	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	signed, _ := body["token"].(string)
	if len(body) != 2 || signed == "" {
		t.Fatalf("got body %v, want token and expires_at", body)
	}
	claims, err := token.NewService(token.DemoKey()).Validate(t.Context(), signed)
	if err != nil {
		t.Fatal(err)
	}
	if want := claims.ExpiresAt.Local().Format(time.RFC3339); body["expires_at"] != want {
		t.Errorf("got expires_at %v, want %s", body["expires_at"], want)
	}
}

func TestTokenGenerateHandler(t *testing.T) {
	srv := NewMockServer()
	srv.SetTokenService(tokenService(t, testSecret))

	tests := []struct {
		name        string
		contentType string
		body        string
		sub         string
		aud         []string
		ttl         time.Duration
		extra       map[string]any
	}{
		{name: "plain text", body: "test-user", sub: "test-user"},
		{name: "curl -d", contentType: "application/x-www-form-urlencoded", body: "alice", sub: "alice"},
		{name: "empty body", sub: "anonymous"},
		{name: "JSON as plain text", contentType: "text/plain", body: `{"sub":"alice"}`, sub: `{"sub":"alice"}`},
		{name: "empty JSON object", contentType: "application/json", body: `{}`, sub: "anonymous"},
		{name: "empty JSON body", contentType: "application/json", sub: "anonymous"},
		{name: "JSON subject", contentType: "application/json", body: `{"sub":"alice"}`, sub: "alice"},
		{name: "JSON audience string", contentType: "application/json", body: `{"aud":"backend"}`, sub: "anonymous", aud: []string{"backend"}},
		{
			name:        "JSON with all fields",
			contentType: "application/json; charset=utf-8",
			body:        `{"sub":"alice","aud":["frontend","backend"],"ttl":"30s","claims":{"role":"admin","level":3,"groups":["dev","ops"],"nested":{"ok":true}}}`,
			sub:         "alice",
			aud:         []string{"frontend", "backend"},
			ttl:         30 * time.Second,
			extra: map[string]any{
				"role":   "admin",
				"level":  json.Number("3"),
				"groups": []any{"dev", "ops"},
				"nested": map[string]any{"ok": true},
			},
		},
		{name: "JSON longest ttl", contentType: "application/json", body: `{"ttl":"1h"}`, sub: "anonymous", ttl: time.Hour},
		{name: "JSON shortest ttl", contentType: "application/json", body: `{"ttl":"1s"}`, sub: "anonymous", ttl: time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := issueToken(t, srv, tt.contentType, tt.body)
			claims, err := tokenService(t, testSecret).Validate(t.Context(), resp.Token)
			if err != nil {
				t.Fatal(err)
			}
			if claims.Subject != tt.sub || claims.Issuer != "podinfo" {
				t.Errorf("got subject %q and issuer %q, want %q and podinfo", claims.Subject, claims.Issuer, tt.sub)
			}
			if !slices.Equal(claims.Audience, tt.aud) {
				t.Errorf("got audience %v, want %v", claims.Audience, tt.aud)
			}
			wantTTL := tt.ttl
			if wantTTL == 0 {
				wantTTL = time.Minute
			}
			if ttl := claims.ExpiresAt.Sub(claims.IssuedAt.Time); ttl != wantTTL {
				t.Errorf("got a validity of %s, want %s", ttl, wantTTL)
			}
			if !resp.ExpiresAt.Equal(claims.ExpiresAt.Time) {
				t.Errorf("got expires_at %s, want %s", resp.ExpiresAt, claims.ExpiresAt)
			}
			if len(claims.Extra) != len(tt.extra) || (len(tt.extra) > 0 && !reflect.DeepEqual(claims.Extra, tt.extra)) {
				t.Errorf("got extra claims %v, want %v", claims.Extra, tt.extra)
			}
		})
	}
}

func TestTokenGenerateHandler_BadRequest(t *testing.T) {
	srv := NewMockServer()
	srv.SetTokenService(tokenService(t, testSecret))

	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "malformed", body: `{"sub":`, want: "invalid request body: "},
		{name: "array", body: `[]`, want: "invalid request body: "},
		{name: "trailing data", body: `{}{}`, want: "invalid request body: "},
		{name: "unknown field", body: `{"name":"alice"}`, want: "invalid request body: "},
		{name: "subject not a string", body: `{"sub":1}`},
		{name: "audience not a string", body: `{"aud":1}`},
		{name: "audience element not a string", body: `{"aud":["a",1]}`},
		{name: "empty audience", body: `{"aud":""}`, want: "invalid token request: an audience is empty"},
		{name: "empty audience element", body: `{"aud":["backend",""]}`, want: "invalid token request: an audience is empty"},
		{name: "ttl not a duration", body: `{"ttl":"soon"}`, want: `invalid token request: the ttl "soon" is not a valid duration`},
		{name: "ttl overflow", body: `{"ttl":"99999999999h"}`, want: `invalid token request: the ttl "99999999999h" is not a valid duration`},
		{name: "ttl a number", body: `{"ttl":30}`, want: "invalid request body: "},
		{name: "ttl zero", body: `{"ttl":"0s"}`, want: "invalid token request: the ttl 0s is shorter than 1s"},
		{name: "ttl below the minimum", body: `{"ttl":"999ms"}`, want: "invalid token request: the ttl 999ms is shorter than 1s"},
		{name: "ttl negative", body: `{"ttl":"-1m"}`, want: "invalid token request: the ttl -1m0s is shorter than 1s"},
		{name: "ttl above the maximum", body: `{"ttl":"1h1s"}`, want: "invalid token request: the ttl 1h0m1s is longer than 1h0m0s"},
		{name: "claims not an object", body: `{"claims":"role"}`},
		{name: "reserved claim Aud", body: `{"claims":{"Aud":"backend"}}`, want: "invalid token request: the claim Aud is reserved"},
		{name: "reserved claim Exp", body: `{"claims":{"Exp":"abc"}}`, want: "invalid token request: the claim Exp is reserved"},
		{name: "reserved claim Nbf", body: `{"claims":{"Nbf":99999999999}}`, want: "invalid token request: the claim Nbf is reserved"},
		{name: "reserved claim SUB", body: `{"claims":{"SUB":"other"}}`, want: "invalid token request: the claim SUB is reserved"},
		{name: "reserved claim iss", body: `{"claims":{"iss":"other"}}`},
		{name: "reserved claim sub", body: `{"claims":{"sub":"other"}}`},
		{name: "reserved claim aud", body: `{"claims":{"aud":"other"}}`},
		{name: "reserved claim exp", body: `{"claims":{"exp":9999999999}}`},
		{name: "reserved claim nbf", body: `{"claims":{"nbf":0}}`},
		{name: "reserved claim iat", body: `{"claims":{"iat":0}}`},
		{name: "reserved claim jti", body: `{"claims":{"jti":"id"}}`},
		{name: "claim without a name", body: `{"claims":{"":"value"}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := postToken(srv, "application/json", tt.body)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("got status %d, want %d: %s", rr.Code, http.StatusBadRequest, rr.Body.String())
			}
			var msg ErrorMessage
			if err := json.Unmarshal(rr.Body.Bytes(), &msg); err != nil {
				t.Fatal(err)
			}
			if msg.Code != http.StatusBadRequest || msg.Message == "" || !strings.HasPrefix(msg.Message, tt.want) {
				t.Errorf("got error %+v, want the message to start with %q", msg, tt.want)
			}
		})
	}
}

func TestTokenValidateHandler(t *testing.T) {
	srv := NewMockServer()
	srv.SetTokenService(tokenService(t, testSecret))

	future := jwt.NewNumericDate(time.Now().Add(time.Minute))
	valid := token.Claims{Subject: "test-user", Issuer: "podinfo", ExpiresAt: future}
	with := func(edit func(*token.Claims)) token.Claims {
		c := valid
		edit(&c)
		return c
	}
	hs256 := func(secret string, claims token.Claims) string {
		return "Bearer " + signToken(t, jwt.SigningMethodHS256, secret, claims)
	}
	rich := "Bearer " + issueToken(t, srv, "application/json",
		`{"sub":"alice","aud":["frontend","backend"],"claims":{"role":"admin","level":3,"active":true,"groups":["dev","ops"],"url":"http://podinfo:9898"}}`).Token

	tests := []struct {
		name          string
		authorization string
		query         url.Values
		want          int
		wantMsg       string
	}{
		{name: "valid", authorization: hs256(testSecret, valid), want: http.StatusOK},
		{name: "no token", want: http.StatusUnauthorized, wantMsg: "authorization bearer header required"},
		{name: "no bearer scheme", authorization: "InvalidFormat", want: http.StatusUnauthorized, wantMsg: "authorization bearer header required"},
		{name: "malformed", authorization: "Bearer token", want: http.StatusUnauthorized, wantMsg: "token is malformed"},
		{name: "bad signature", authorization: hs256(otherSecret, valid), want: http.StatusUnauthorized, wantMsg: "signature is invalid"},
		{
			name:          "expired",
			authorization: hs256(testSecret, with(func(c *token.Claims) { c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Minute)) })),
			want:          http.StatusUnauthorized,
			wantMsg:       "token is expired",
		},
		{
			name:          "wrong issuer",
			authorization: hs256(testSecret, with(func(c *token.Claims) { c.Issuer = "other" })),
			want:          http.StatusUnauthorized,
			wantMsg:       "token has invalid issuer",
		},
		{
			name:          "no expiry",
			authorization: hs256(testSecret, with(func(c *token.Claims) { c.ExpiresAt = nil })),
			want:          http.StatusUnauthorized,
			wantMsg:       "exp claim is required",
		},
		{
			name:          "HS384",
			authorization: "Bearer " + signToken(t, jwt.SigningMethodHS384, testSecret, valid),
			want:          http.StatusUnauthorized,
			wantMsg:       "signing method HS384 is invalid",
		},
		{name: "required audience", authorization: rich, query: url.Values{"aud": {"backend"}}, want: http.StatusOK},
		{name: "two required audiences", authorization: rich, query: url.Values{"aud": {"backend", "frontend"}}, want: http.StatusOK},
		{name: "empty required audience", authorization: hs256(testSecret, valid), query: url.Values{"aud": {""}}, want: http.StatusOK},
		{
			name:          "audience in another letter case",
			authorization: "Bearer " + signPayload(t, jwt.MapClaims{"iss": "podinfo", "exp": future.Unix(), "Aud": "backend"}),
			query:         url.Values{"aud": {"backend"}},
			want:          http.StatusForbidden,
		},
		{
			name:          "expiry out of range",
			authorization: "Bearer " + signPayload(t, jwt.MapClaims{"iss": "podinfo", "exp": 1000000000000}),
			want:          http.StatusUnauthorized,
			wantMsg:       "a date is outside the years 0 to 9999",
		},
		{
			name:          "issued at out of range",
			authorization: "Bearer " + signPayload(t, jwt.MapClaims{"iss": "podinfo", "exp": future.Unix(), "iat": -99999999999999}),
			want:          http.StatusUnauthorized,
			wantMsg:       "a date is outside the years 0 to 9999",
		},
		{name: "missing audience", authorization: rich, query: url.Values{"aud": {"other"}}, want: http.StatusForbidden, wantMsg: `the token lacks the audience "other"`},
		{name: "one audience missing", authorization: rich, query: url.Values{"aud": {"backend", "other"}}, want: http.StatusForbidden},
		{name: "audience of a token without one", authorization: hs256(testSecret, valid), query: url.Values{"aud": {"backend"}}, want: http.StatusForbidden},
		{name: "required claim", authorization: rich, query: url.Values{"claim": {"role:admin"}}, want: http.StatusOK},
		{name: "required claim with a colon in the value", authorization: rich, query: url.Values{"claim": {"url:http://podinfo:9898"}}, want: http.StatusOK},
		{name: "required number and boolean claims", authorization: rich, query: url.Values{"claim": {"level:3", "active:true"}}, want: http.StatusOK},
		{name: "required array elements", authorization: rich, query: url.Values{"claim": {"groups:dev", "groups:ops"}}, want: http.StatusOK},
		{name: "required subject", authorization: rich, query: url.Values{"claim": {"sub:alice"}}, want: http.StatusOK},
		{name: "required audience and claim", authorization: rich, query: url.Values{"aud": {"frontend"}, "claim": {"role:admin"}}, want: http.StatusOK},
		{
			name:          "wrong claim value",
			authorization: rich,
			query:         url.Values{"claim": {"role:viewer"}},
			want:          http.StatusForbidden,
			wantMsg:       `the token lacks the claim role with the value "viewer"`,
		},
		{name: "missing claim", authorization: rich, query: url.Values{"claim": {"team:core"}}, want: http.StatusForbidden},
		{name: "missing array element", authorization: rich, query: url.Values{"claim": {"groups:dev", "groups:qa"}}, want: http.StatusForbidden},
		{name: "audience present, claim missing", authorization: rich, query: url.Values{"aud": {"frontend"}, "claim": {"role:viewer"}}, want: http.StatusForbidden},
		{name: "claim parameter without a value", authorization: rich, query: url.Values{"claim": {"role"}}, want: http.StatusBadRequest},
		{name: "claim parameter without a name", authorization: rich, query: url.Values{"claim": {":admin"}}, want: http.StatusBadRequest},
		{name: "requirements without a token", query: url.Values{"aud": {"backend"}, "claim": {"role:admin"}}, want: http.StatusUnauthorized},
		{name: "requirements with a bad signature", authorization: hs256(otherSecret, valid), query: url.Values{"claim": {"sub:test-user"}}, want: http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := getValidate(srv, tt.authorization, tt.query)
			if rr.Code != tt.want {
				t.Fatalf("got status %d, want %d: %s", rr.Code, tt.want, rr.Body.String())
			}
			wantChallenge := ""
			if tt.want == http.StatusUnauthorized {
				wantChallenge = "Bearer"
			}
			if got := rr.Header().Get("WWW-Authenticate"); got != wantChallenge {
				t.Errorf("got WWW-Authenticate %q, want %q", got, wantChallenge)
			}
			if tt.want == http.StatusOK {
				return
			}
			var msg ErrorMessage
			if err := json.Unmarshal(rr.Body.Bytes(), &msg); err != nil {
				t.Fatal(err)
			}
			if msg.Code != tt.want || !strings.Contains(msg.Message, tt.wantMsg) {
				t.Errorf("got error %+v, want code %d and message %q", msg, tt.want, tt.wantMsg)
			}
		})
	}
}

func TestTokenValidateHandler_ForbiddenWithoutChallenge(t *testing.T) {
	srv := NewMockServer()
	srv.SetTokenService(tokenService(t, testSecret))

	signed := issueToken(t, srv, "", "alice").Token
	rr := getValidate(srv, "Bearer "+signed, url.Values{"aud": {"backend"}})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("got status %d, want %d", rr.Code, http.StatusForbidden)
	}
	if got, ok := rr.Header()["Www-Authenticate"]; ok {
		t.Errorf("got WWW-Authenticate %q on a 403", got)
	}
}

func TestTokenValidateHandler_Response(t *testing.T) {
	srv := NewMockServer()
	srv.SetTokenService(tokenService(t, testSecret))

	iat := time.Now().Add(-time.Second).Truncate(time.Second)
	exp := iat.Add(time.Minute)
	stamps := map[string]any{"issued_at": iat.Format(time.RFC3339), "expires_at": exp.Format(time.RFC3339)}
	base := token.Claims{Subject: "alice", Issuer: "podinfo", IssuedAt: jwt.NewNumericDate(iat), ExpiresAt: jwt.NewNumericDate(exp)}

	tests := []struct {
		name string
		edit func(*token.Claims)
		want map[string]any
	}{
		{
			name: "all claims",
			edit: func(c *token.Claims) {
				c.Audience = jwt.ClaimStrings{"frontend", "backend"}
				c.Extra = map[string]any{"role": "admin", "level": 3, "groups": []string{"dev", "ops"}, "nested": map[string]any{"ok": true}}
			},
			want: map[string]any{
				"sub": "alice",
				"iss": "podinfo",
				"aud": []any{"frontend", "backend"},
				"claims": map[string]any{
					"role":   "admin",
					"level":  float64(3),
					"groups": []any{"dev", "ops"},
					"nested": map[string]any{"ok": true},
				},
			},
		},
		{
			name: "no audience and no extra claims",
			edit: func(*token.Claims) {},
			want: map[string]any{"sub": "alice", "iss": "podinfo", "claims": map[string]any{}},
		},
		{
			name: "no issued at",
			edit: func(c *token.Claims) { c.IssuedAt = nil },
			want: map[string]any{"sub": "alice", "iss": "podinfo", "claims": map[string]any{}, "issued_at": nil},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claims := base
			tt.edit(&claims)
			rr := getValidate(srv, "Bearer "+signToken(t, jwt.SigningMethodHS256, testSecret, claims), nil)
			if rr.Code != http.StatusOK {
				t.Fatalf("got status %d, want %d: %s", rr.Code, http.StatusOK, rr.Body.String())
			}
			var got map[string]any
			if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			want := map[string]any{}
			for _, part := range []map[string]any{stamps, tt.want} {
				for name, value := range part {
					if value == nil {
						delete(want, name)
						continue
					}
					want[name] = value
				}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got body %v, want %v", got, want)
			}
		})
	}
}

func TestTokenValidateHandler_Issuer(t *testing.T) {
	key, err := token.NewStatic(testSecret)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewMockServer()
	srv.SetTokenService(token.NewService(key, token.WithIssuer("https://issuer.test"), token.WithMaxTTL(2*time.Hour)))

	own := issueToken(t, srv, "application/json", `{"ttl":"2h"}`).Token
	rr := getValidate(srv, "Bearer "+own, url.Values{"claim": {"iss:https://issuer.test"}})
	if rr.Code != http.StatusOK {
		t.Fatalf("got status %d, want %d: %s", rr.Code, http.StatusOK, rr.Body.String())
	}
	var resp TokenValidationResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Iss != "https://issuer.test" || resp.ExpiresAt.Sub(resp.IssuedAt) != 2*time.Hour {
		t.Errorf("got issuer %q and a validity of %s", resp.Iss, resp.ExpiresAt.Sub(resp.IssuedAt))
	}

	other, _, err := tokenService(t, testSecret).Issue(token.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if rr := getValidate(srv, "Bearer "+other, nil); rr.Code != http.StatusUnauthorized {
		t.Errorf("token of the default issuer: got status %d, want %d", rr.Code, http.StatusUnauthorized)
	}
	if rr := postToken(srv, "application/json", `{"ttl":"2h1s"}`); rr.Code != http.StatusBadRequest {
		t.Errorf("ttl above the maximum: got status %d, want %d", rr.Code, http.StatusBadRequest)
	}
}

func TestTokenKeyRotation(t *testing.T) {
	file := filepath.Join(t.TempDir(), "jwt-secret")
	if err := os.WriteFile(file, []byte(testSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := token.NewFromFile(file, zap.NewNop(), fscache.WithDebounce(20*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = key.Close() })

	srv := NewMockServer()
	srv.SetTokenService(token.NewService(key))

	generate := func() string {
		t.Helper()
		return issueToken(t, srv, "", "test-user").Token
	}
	validate := func(signed string) int {
		return getValidate(srv, "Bearer "+signed, nil).Code
	}
	signedWith := func(signed, secret string) bool {
		_, err := tokenService(t, secret).Validate(t.Context(), signed)
		return err == nil
	}

	before := generate()
	if !signedWith(before, testSecret) {
		t.Fatal("the token was not signed with the key file content")
	}

	if err := os.WriteFile(file, []byte(otherSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for !signedWith(generate(), otherSecret) {
		if time.Now().After(deadline) {
			t.Fatal("the rewritten key was not loaded")
		}
		time.Sleep(5 * time.Millisecond)
	}

	if code := validate(before); code != http.StatusOK {
		t.Errorf("token issued before the rotation: got status %d, want %d", code, http.StatusOK)
	}

	unrelated, _, err := tokenService(t, "unrelated-secret-0123456789-0123456789").Issue(token.Request{Subject: "test-user"})
	if err != nil {
		t.Fatal(err)
	}
	if code := validate(unrelated); code != http.StatusUnauthorized {
		t.Errorf("token signed with an unrelated key: got status %d, want %d", code, http.StatusUnauthorized)
	}
}
