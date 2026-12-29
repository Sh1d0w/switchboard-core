package core

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// planIdentity is who signed in, from OpenAI's ID token.
type planIdentity struct {
	Subject string `json:"sub"`
	Email   string `json:"email"`
}

var errPlanID = errors.New("the ChatGPT identity couldn't be verified; sign in again")

// verifyPlanID checks an ID token as OpenID Connect asks: OpenAI's signature (RS256, its
// published keys), issuer, audience, expiry and the sign-in's nonce.
func verifyPlanID(ctx context.Context, token, client, nonce string, now time.Time) (*planIdentity, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errPlanID
	}
	var head struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	var claims struct {
		planIdentity
		Iss   string          `json:"iss"`
		Aud   json.RawMessage `json:"aud"`
		Azp   string          `json:"azp"`
		Exp   float64         `json:"exp"`
		Nonce string          `json:"nonce"`
	}
	if !readJWTPart(parts[0], &head) || !readJWTPart(parts[1], &claims) || head.Alg != "RS256" {
		return nil, errPlanID
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errPlanID
	}
	key, err := planSigningKey(ctx, head.Kid)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig) != nil {
		return nil, errPlanID
	}
	var aud []string
	if json.Unmarshal(claims.Aud, &aud) != nil {
		aud = make([]string, 1)
		if json.Unmarshal(claims.Aud, &aud[0]) != nil {
			return nil, errPlanID
		}
	}
	const skew = 60 // seconds
	switch {
	case claims.Iss != planAPI.issuer, !contains(aud, client), len(aud) > 1 && claims.Azp != client,
		claims.Azp != "" && claims.Azp != client, claims.Exp+skew < float64(now.Unix()), claims.Nonce != nonce, claims.Subject == "":
		return nil, errPlanID
	}
	return &claims.planIdentity, nil
}

func readJWTPart(s string, v any) bool {
	b, err := base64.RawURLEncoding.DecodeString(s)
	return err == nil && json.Unmarshal(b, v) == nil
}

func planSigningKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	unavailable := errors.New("OpenAI's keys to verify the sign-in couldn't be read; sign in again shortly")
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", planAPI.jwks, nil)
	if err != nil {
		return nil, unavailable
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, unavailable
	}
	defer resp.Body.Close()
	var set struct {
		Keys []struct {
			Kty, Kid, Use, N, E string
		} `json:"keys"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&set) != nil {
		return nil, unavailable
	}
	for _, k := range set.Keys {
		if k.Kty != "RSA" || k.Kid != kid || (k.Use != "" && k.Use != "sig") {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		x, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(n) < 256 || len(x) == 0 || len(x) > 4 {
			return nil, unavailable
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(x).Int64())}, nil
	}
	return nil, unavailable
}
