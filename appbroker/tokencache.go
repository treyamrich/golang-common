package appbroker

import (
	"context"
	"errors"
	"time"

	"github.com/treyamrich/golang-common/tokencache"
)

// DefaultTokenSkew is how long before expiry a cached token is treated
// as stale, so a token is never handed out moments before it expires.
const DefaultTokenSkew = 30 * time.Second

// TokenCache is an in-process cache of access tokens fetched from the
// broker, so a worker making many upstream calls per user does one
// broker round trip per token lifetime instead of one per call.
//
// The broker itself caches and refreshes upstream tokens; this cache
// only saves the hop to the broker. It is safe for concurrent use, and
// concurrent misses for the same key share one broker call (see
// package tokencache).
type TokenCache struct {
	c      *Client
	tokens *tokencache.Keyed[tokenKey, TokenResponse]
}

type tokenKey struct {
	kind      byte // 'u' user, 'c' client
	userID    string
	appID     string
	accountID string
}

// TokenCacheOption configures a TokenCache.
type TokenCacheOption = tokencache.Option

// WithTokenSkew overrides DefaultTokenSkew.
func WithTokenSkew(d time.Duration) TokenCacheOption { return tokencache.WithSkew(d) }

// WithClock overrides time.Now (tests).
func WithClock(now func() time.Time) TokenCacheOption { return tokencache.WithClock(now) }

// NewTokenCache returns a TokenCache that fetches through c.
func NewTokenCache(c *Client, opts ...TokenCacheOption) *TokenCache {
	t := &TokenCache{c: c}
	t.tokens = tokencache.NewKeyed(t.fetch, append([]TokenCacheOption{tokencache.WithSkew(DefaultTokenSkew)}, opts...)...)
	return t
}

// UserToken returns an access token for an install (an oauth_user
// app), from cache when still fresh.
func (t *TokenCache) UserToken(ctx context.Context, in Install) (TokenResponse, error) {
	if in.UserID == "" || in.AppID == "" {
		return TokenResponse{}, errors.New("app-broker: UserToken: install needs UserID and AppID")
	}
	return t.tokens.Get(ctx, userKey(in))
}

// ClientToken returns an app-level (oauth_client) access token, from
// cache when still fresh.
func (t *TokenCache) ClientToken(ctx context.Context, appID, accountID string) (TokenResponse, error) {
	if appID == "" {
		return TokenResponse{}, errors.New("app-broker: ClientToken: appID is required")
	}
	return t.tokens.Get(ctx, tokenKey{kind: 'c', appID: appID, accountID: accountID})
}

// InvalidateUser drops the cached token for an install. Call it when
// the upstream API rejects a token (HTTP 401) so the next UserToken
// asks the broker again.
func (t *TokenCache) InvalidateUser(in Install) { t.tokens.Invalidate(userKey(in)) }

// InvalidateClient drops the cached app-level token.
func (t *TokenCache) InvalidateClient(appID, accountID string) {
	t.tokens.Invalidate(tokenKey{kind: 'c', appID: appID, accountID: accountID})
}

func userKey(in Install) tokenKey {
	return tokenKey{kind: 'u', userID: in.UserID, appID: in.AppID, accountID: in.AccountID}
}

// fetch asks the broker. A token without an access token or expiry is
// returned but not cached.
//
// It drops any forwarded sign-in (WithIDToken) from ctx. The fetch runs
// with the first caller's ctx and its result is shared by every caller
// of the key, and the broker answers a signed-in oauth-user request for
// the signed-in user (the ID token's sub), not the user_id asked for.
// So a caller signed in as user A asking for user B's install would
// otherwise cache A's token under B's key. The key (user, app, account)
// is what scopes the token; the consumer's own credential authorises
// the call.
func (t *TokenCache) fetch(ctx context.Context, k tokenKey) (TokenResponse, time.Time, error) {
	ctx = WithIDToken(ctx, "")
	var tok TokenResponse
	var err error
	if k.kind == 'u' {
		tok, err = t.c.CredentialOAuthUser(ctx, k.userID, k.appID, k.accountID)
	} else {
		tok, err = t.c.CredentialOAuthClient(ctx, k.appID, k.accountID)
	}
	if err != nil || tok.AccessToken == "" {
		return tok, time.Time{}, err
	}
	return tok, tok.ExpiresAt, nil
}
