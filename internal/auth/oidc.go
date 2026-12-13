package auth

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/emilhauk/msg/internal/model"
	redisclient "github.com/emilhauk/msg/internal/redis"
)

const (
	jwksTTL         = time.Hour
	jwksMaxStale    = 24 * time.Hour
	jwksMinInterval = time.Minute
	maxNameLen      = 50
	botProvider     = "bot"
)

var oidcHTTP = &http.Client{Timeout: 10 * time.Second}

type oidcConfig struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	UserinfoEndpoint      string `json:"userinfo_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

func discover(ctx context.Context, issuer string) (*oidcConfig, error) {
	var cfg oidcConfig
	if err := getJSON(ctx, strings.TrimSuffix(issuer, "/")+"/.well-known/openid-configuration", "", &cfg); err != nil {
		return nil, err
	}
	if cfg.Issuer != issuer {
		return nil, fmt.Errorf("oidc: issuer mismatch: got %q, want %q", cfg.Issuer, issuer)
	}
	return &cfg, nil
}

func getJSON(ctx context.Context, rawURL, bearer string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := oidcHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("oidc: GET %s: %s", rawURL, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(dst)
}

type BotVerifier struct {
	Issuer   string
	Audience string
	Group    string

	mu      sync.Mutex
	keys    map[string]*rsa.PublicKey
	fetched time.Time
	tried   time.Time

	createMu sync.Mutex
}

type botClaims struct {
	jwt.RegisteredClaims
	Groups []string `json:"groups"`
}

func (v *BotVerifier) Verify(ctx context.Context, raw string) (string, error) {
	var claims botClaims
	_, err := jwt.ParseWithClaims(raw, &claims,
		func(t *jwt.Token) (any, error) {
			kid, _ := t.Header["kid"].(string)
			return v.key(ctx, kid)
		},
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithIssuer(v.Issuer),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(30*time.Second),
	)
	if err != nil {
		return "", err
	}
	if !slices.Contains(claims.Audience, v.Audience) {
		return "", errors.New("auth: bot token has wrong audience")
	}
	if !slices.Contains(claims.Groups, v.Group) {
		return "", errors.New("auth: bot token lacks the required group")
	}
	if claims.Subject == "" {
		return "", errors.New("auth: bot token has no subject")
	}
	return claims.Subject, nil
}

func (v *BotVerifier) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	k, ok := v.keys[kid]
	if (!ok || time.Since(v.fetched) > jwksTTL) && time.Since(v.tried) > jwksMinInterval {
		v.tried = time.Now()
		keys, err := v.fetchKeys(context.WithoutCancel(ctx))
		if err != nil {
			log.Warn().Err(err).Msg("bot auth: fetch JWKS")
		} else {
			v.keys, v.fetched = keys, time.Now()
			k, ok = keys[kid]
		}
	}
	if !ok || time.Since(v.fetched) > jwksMaxStale {
		return nil, fmt.Errorf("auth: unknown signing key %q", kid)
	}
	return k, nil
}

func (v *BotVerifier) fetchKeys(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	cfg, err := discover(ctx, v.Issuer)
	if err != nil {
		return nil, err
	}
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := getJSON(ctx, cfg.JWKSURI, "", &set); err != nil {
		return nil, err
	}
	keys := make(map[string]*rsa.PublicKey, len(set.Keys))
	for _, k := range set.Keys {
		if k.Kty != "RSA" {
			continue
		}
		n, errN := base64.RawURLEncoding.DecodeString(k.N)
		e, errE := base64.RawURLEncoding.DecodeString(k.E)
		if errN != nil || errE != nil || len(e) == 0 || len(e) > 4 {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{
			N: new(big.Int).SetBytes(n),
			E: int(new(big.Int).SetBytes(e).Int64()),
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("oidc: JWKS has no usable RSA keys")
	}
	return keys, nil
}

func (v *BotVerifier) User(ctx context.Context, redis *redisclient.Client, raw string) (*model.User, error) {
	sub, err := v.Verify(ctx, raw)
	if err != nil {
		return nil, err
	}
	if user, err := redis.GetUserByIdentity(ctx, botProvider, sub); err != nil || user != nil {
		return user, err
	}

	v.createMu.Lock()
	defer v.createMu.Unlock()
	if user, err := redis.GetUserByIdentity(ctx, botProvider, sub); err != nil || user != nil {
		return user, err
	}
	userID := uuid.New().String()
	name := []rune(sub)
	name = name[:min(len(name), maxNameLen)]
	user := model.User{
		ID:        userID,
		Name:      uniqueDisplayName(ctx, string(name), userID, redis),
		CreatedAt: strconv.FormatInt(time.Now().UnixMilli(), 10),
	}
	if err := redis.CreateUser(ctx, user); err != nil {
		return nil, fmt.Errorf("create bot user: %w", err)
	}
	if err := redis.LinkIdentity(ctx, userID, botProvider, sub, sub, ""); err != nil {
		return nil, fmt.Errorf("link bot identity: %w", err)
	}
	return &user, nil
}
