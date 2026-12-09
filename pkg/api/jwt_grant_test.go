/*
 * Copyright 2025 InfAI (CC SES)
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package api

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/SENERGY-Platform/cert-certificate-authority/pkg/client"
	"github.com/SENERGY-Platform/cert-kong-proxy/pkg/config"
	"github.com/SENERGY-Platform/cert-kong-proxy/pkg/log"
	cacheLib "github.com/SENERGY-Platform/service-commons/pkg/cache"
	"github.com/SENERGY-Platform/service-commons/pkg/jwt"
	golangjwt "github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/ocsp"
)

// goodCA reports every certificate as valid; the validator uses no other method of client.Client.
type goodCA struct {
	client.Client
}

func (goodCA) GetStatus(*x509.Certificate, *string) (bool, *ocsp.Response, int, error) {
	return false, &ocsp.Response{Status: ocsp.Good}, http.StatusOK, nil
}

func testValidator(t *testing.T, keycloak http.HandlerFunc) *Validator {
	t.Helper()
	log.Init(config.Config{LogLevel: "error"})
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := jwt.LoadAssertionKeys(string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(keycloak)
	t.Cleanup(server.Close)
	cache, err := cacheLib.New(cacheLib.Config{})
	if err != nil {
		t.Fatal(err)
	}
	return NewValidator(goodCA{}, config.Config{}, cache,
		jwt.NewJWTGrantTokenSource(server.URL, "cert-kong-proxy", "secret", keys))
}

func userCert(userId string) *x509.Certificate {
	return &x509.Certificate{Subject: pkix.Name{CommonName: userId}, NotAfter: time.Now().Add(time.Hour), SerialNumber: big.NewInt(1)}
}

func TestValidatorForwardsGrantToken(t *testing.T) {
	accessToken, err := golangjwt.NewWithClaims(golangjwt.SigningMethodHS256, golangjwt.MapClaims{"sub": "user-1"}).SignedString([]byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	var form map[string][]string
	v := testValidator(t, func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": accessToken, "expires_in": 300})
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/devices", nil)
	if !v.validate(userCert("user-1"), rec, req) {
		t.Fatalf("validate rejected: %d %s", rec.Code, rec.Body.String())
	}
	if got := req.Context().Value(config.TokenContextKey); got != "Bearer "+accessToken {
		t.Errorf("token in context %v", got)
	}

	if form["grant_type"][0] != "urn:ietf:params:oauth:grant-type:jwt-bearer" || form["client_id"][0] != "cert-kong-proxy" {
		t.Fatalf("unexpected token request %v", form)
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.Split(form["assertion"][0], ".")[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	if claims["sub"] != "user-1" || claims["iss"] != "https://jwt-grant.invalid/cert-kong-proxy" {
		t.Errorf("unexpected assertion claims %v", claims)
	}
}

func TestValidatorRejectsWhenGrantFails(t *testing.T) {
	v := testValidator(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"User not found"}`))
	})
	rec := httptest.NewRecorder()
	if v.validate(userCert("user-1"), rec, httptest.NewRequest(http.MethodGet, "/devices", nil)) {
		t.Fatal("validate accepted without token")
	}
	if rec.Code != http.StatusBadGateway {
		t.Errorf("status %d", rec.Code)
	}
}
