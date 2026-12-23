// Package tdxproxy is TransTaiwan's client for the TDX platform.
package tdxproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	defaultHost     = "https://tdx.transportdata.tw"
	defaultBasePath = "/api/basic/"
	authPath        = "/auth/realms/TDXConnect/protocol/openid-connect/token"

	requestTimeout        = 10 * time.Second
	defaultRateLimitDelay = time.Second
	maxAttempts           = 3

	// tokenRefreshMargin renews a token before TDX expires it, so a request
	// already on its way does not arrive with an expired one.
	tokenRefreshMargin = time.Minute
)

// Proxy is what a TDX consumer depends on, so its tests can pass a fake.
type Proxy interface {
	Get(ctx context.Context, path string, params, headers map[string]string) (*http.Response, error)
	GetIfChanged(ctx context.Context, path string, params map[string]string) (response *http.Response, confirm func(), err error)
}

// TDXProxy sends authenticated requests to TDX. It is safe for concurrent use.
type TDXProxy struct {
	appID          string
	appKey         string
	host           string
	basePath       string
	rateLimitDelay time.Duration
	client         *http.Client
	lastModified   lastModifiedCache

	// tokenLock guards the two fields below and is held while a token is
	// fetched, so concurrent requests share one renewal. It is a one-slot
	// channel because waiting for it has to end with the caller's context.
	tokenLock      chan struct{}
	token          string
	tokenRefreshAt time.Time
}

var _ Proxy = (*TDXProxy)(nil)

// NewProxy returns a client for the TDX basic API. Both credentials are required.
func NewProxy(appID, appKey string) *TDXProxy {
	return &TDXProxy{
		appID:          appID,
		appKey:         appKey,
		host:           defaultHost,
		basePath:       defaultBasePath,
		rateLimitDelay: defaultRateLimitDelay,
		client:         &http.Client{Timeout: requestTimeout},
		tokenLock:      make(chan struct{}, 1),
	}
}

// SetBasePath replaces the "/api/basic/" prefix put before the request path.
// Call it before the first request.
func (proxy *TDXProxy) SetBasePath(basePath string) {
	proxy.basePath = basePath
}

// Get requests path from TDX and returns the full content as a 200. It answers
// 304 only when the caller puts If-Modified-Since in headers; any other final
// status is an error. The caller closes the body.
//
// A 401 renews the token and a 429 waits, within three attempts in total. ctx
// bounds all of it, waits and reading the body included; each HTTP request
// also has requestTimeout, which covers reading its body.
func (proxy *TDXProxy) Get(ctx context.Context, path string, params, headers map[string]string) (*http.Response, error) {
	return proxy.requestWithRetry(ctx, path, proxy.buildFullURL(path, params), headers)
}

// GetIfChanged is Get for a caller that polls: it answers 304, with no body,
// when TDX reports no change since the content the caller last confirmed.
//
// Call confirm once the content of a 200 is safely handled. Until then the
// next call returns the full content again, so a failure on the way (reading,
// parsing, storing) is retried by the next poll. confirm is never nil when err
// is nil, and does nothing for a 304.
func (proxy *TDXProxy) GetIfChanged(ctx context.Context, path string, params map[string]string) (response *http.Response, confirm func(), err error) {
	fullURL := proxy.buildFullURL(path, params)
	var headers map[string]string
	if lastModified, ok := proxy.lastModified.load(fullURL); ok {
		headers = map[string]string{"If-Modified-Since": lastModified}
	}

	response, err = proxy.requestWithRetry(ctx, path, fullURL, headers)
	if err != nil {
		return nil, nil, err
	}
	lastModified := response.Header.Get("Last-Modified")
	if response.StatusCode != http.StatusOK || lastModified == "" {
		return response, func() {}, nil
	}
	return response, func() { proxy.lastModified.store(fullURL, lastModified) }, nil
}

func (proxy *TDXProxy) requestWithRetry(ctx context.Context, path, fullURL string, headers map[string]string) (*http.Response, error) {
	for attempt := 1; ; attempt++ {
		token, err := proxy.currentToken(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get auth token: %w", err)
		}
		response, err := proxy.send(ctx, fullURL, token, headers)
		if err != nil {
			return nil, fmt.Errorf("request for %s failed: %w", path, err)
		}

		switch response.StatusCode {
		case http.StatusOK:
			slog.Info("Successful request", "path", path, "status", response.StatusCode)
			return response, nil
		case http.StatusNotModified:
			slog.Info("Not modified", "path", path, "status", response.StatusCode)
			return response, nil
		}

		response.Body.Close()
		switch response.StatusCode {
		case http.StatusUnauthorized:
			slog.Warn("Unauthorized, discarding token", "path", path)
			if err := proxy.discardToken(ctx, token); err != nil {
				return nil, fmt.Errorf("failed to discard rejected token: %w", err)
			}
		case http.StatusTooManyRequests:
			slog.Warn("Rate limit reached", "path", path)
			if attempt < maxAttempts {
				select {
				case <-time.After(proxy.rateLimitDelay):
				case <-ctx.Done():
					return nil, fmt.Errorf("waiting to retry %s: %w", path, ctx.Err())
				}
			}
		default:
			slog.Error("Unexpected status code", "path", path, "status", response.StatusCode)
			return nil, fmt.Errorf("unexpected status code for %s: %d", path, response.StatusCode)
		}

		if attempt == maxAttempts {
			return nil, fmt.Errorf("max attempts reached for %s: status code %d", path, response.StatusCode)
		}
	}
}

func (proxy *TDXProxy) send(ctx context.Context, fullURL, token string, headers map[string]string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	return proxy.client.Do(request)
}

// buildFullURL sorts the query parameters: the URL is the Last-Modified cache
// key, so the same request has to produce the same URL every time.
func (proxy *TDXProxy) buildFullURL(path string, params map[string]string) string {
	fullURL := proxy.host + proxy.basePath + path
	if len(params) == 0 {
		return fullURL
	}
	query := make(url.Values, len(params))
	for key, value := range params {
		query.Set(key, value)
	}
	return fullURL + "?" + query.Encode()
}

// currentToken returns the held token, fetching one when there is none or it
// is about to expire.
func (proxy *TDXProxy) currentToken(ctx context.Context) (string, error) {
	if err := proxy.lockToken(ctx); err != nil {
		return "", err
	}
	defer proxy.unlockToken()

	if proxy.token != "" && time.Now().Before(proxy.tokenRefreshAt) {
		return proxy.token, nil
	}
	token, lifetime, err := proxy.fetchToken(ctx)
	if err != nil {
		return "", err
	}
	proxy.token = token
	proxy.tokenRefreshAt = time.Now().Add(lifetime - tokenRefreshMargin)
	return token, nil
}

// discardToken drops a token TDX rejected, unless a concurrent request has
// already replaced it.
func (proxy *TDXProxy) discardToken(ctx context.Context, rejected string) error {
	if err := proxy.lockToken(ctx); err != nil {
		return err
	}
	defer proxy.unlockToken()

	if proxy.token == rejected {
		proxy.token = ""
	}
	return nil
}

func (proxy *TDXProxy) lockToken(ctx context.Context) error {
	select {
	case proxy.tokenLock <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (proxy *TDXProxy) unlockToken() {
	<-proxy.tokenLock
}

func (proxy *TDXProxy) fetchToken(ctx context.Context) (token string, lifetime time.Duration, err error) {
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {proxy.appID},
		"client_secret": {proxy.appKey},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, proxy.host+authPath, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	response, err := proxy.client.Do(request)
	if err != nil {
		return "", 0, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("auth request returned status %d", response.StatusCode)
	}

	var grant struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.NewDecoder(response.Body).Decode(&grant); err != nil {
		return "", 0, fmt.Errorf("failed to parse auth response: %w", err)
	}
	if grant.AccessToken == "" || grant.ExpiresIn == 0 {
		return "", 0, errors.New("auth response missing access_token or expires_in")
	}
	return grant.AccessToken, time.Duration(grant.ExpiresIn) * time.Second, nil
}
