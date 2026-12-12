package auth

import (
	"errors"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"namespacelabs.dev/integrations/auth/workloadidentity"
)

var ErrNotLoggedIn = errors.New("not logged in")

type TokenClaims struct {
	jwt.RegisteredClaims

	TenantID       string `json:"tenant_id"`
	ActorID        string `json:"actor_id"`
	InstanceID     string `json:"instance_id"`
	OwnerID        string `json:"owner_id"`
	PrimaryRegion  string `json:"primary_region"`
	WorkloadRegion string `json:"workload_region"`
}

func ExtractClaims(token string) (*TokenClaims, error) {
	switch {
	case strings.HasPrefix(token, "st_"):
		return parseClaims(strings.TrimPrefix(token, "st_"))
	case strings.HasPrefix(token, "nsct_"):
		return parseClaims(strings.TrimPrefix(token, "nsct_"))
	case strings.HasPrefix(token, "nscw_"):
		return parseClaims(strings.TrimPrefix(token, "nscw_"))
	case strings.HasPrefix(token, workloadidentity.GrantPrefix):
		return parsePQCClaims(token)
	default:
		return nil, ErrNotLoggedIn
	}
}

func parsePQCClaims(token string) (*TokenClaims, error) {
	grant, err := workloadidentity.ParseGrantClaims(token)
	if err != nil {
		return nil, ErrNotLoggedIn
	}
	var aud jwt.ClaimStrings
	if grant.Audience != "" {
		aud = jwt.ClaimStrings{grant.Audience}
	}
	claims := &TokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:   grant.Issuer,
			Subject:  grant.Subject,
			Audience: aud,
			ID:       grant.TokenID,
		},
		TenantID:       grant.TenantID,
		InstanceID:     grant.InstanceID,
		OwnerID:        grant.OwnerID,
		WorkloadRegion: grant.WorkloadRegion,
	}
	if grant.IssuedAt > 0 {
		claims.IssuedAt = jwt.NewNumericDate(time.Unix(grant.IssuedAt, 0))
	}
	if grant.NotBefore > 0 {
		claims.NotBefore = jwt.NewNumericDate(time.Unix(grant.NotBefore, 0))
	}
	if grant.ExpiresAt > 0 {
		claims.ExpiresAt = jwt.NewNumericDate(time.Unix(grant.ExpiresAt, 0))
	}
	return claims, nil
}

func parseClaims(raw string) (*TokenClaims, error) {
	parser := jwt.Parser{}

	var claims TokenClaims
	if _, _, err := parser.ParseUnverified(raw, &claims); err != nil {
		return nil, ErrNotLoggedIn
	}

	return &claims, nil
}
