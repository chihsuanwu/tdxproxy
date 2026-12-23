package tdxproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testLastModified = "Mon, 01 Jan 2024 00:00:00 GMT"

// fakeTDX counts the requests the fake server received, and makes its auth
// endpoint answer 503 while authFails is set.
type fakeTDX struct {
	tokenRequests atomic.Int32
	apiRequests   atomic.Int32
	authFails     atomic.Bool
}

// newTestProxy returns a proxy pointed at a fake server that answers API
// requests with api and issues token-1, token-2, … on the auth endpoint.
func newTestProxy(t *testing.T, api http.HandlerFunc) (*TDXProxy, *fakeTDX) {
	t.Helper()
	fake := &fakeTDX{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == authPath {
			if r.FormValue("client_id") != "app&id" || r.FormValue("client_secret") != "app+key" {
				t.Errorf("credentials arrived as %q / %q", r.FormValue("client_id"), r.FormValue("client_secret"))
			}
			if fake.authFails.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprint(w, `{"error":"unavailable"}`)
				return
			}
			fmt.Fprintf(w, `{"access_token":"token-%d","expires_in":3600}`, fake.tokenRequests.Add(1))
			return
		}
		fake.apiRequests.Add(1)
		api(w, r)
	}))
	t.Cleanup(server.Close)

	proxy := NewProxy("app&id", "app+key")
	proxy.host = server.URL
	proxy.rateLimitDelay = time.Millisecond
	return proxy, fake
}

func mustGet(t *testing.T, proxy *TDXProxy, path string, params, headers map[string]string) (status int, body string) {
	t.Helper()
	response, err := proxy.Get(t.Context(), path, params, headers)
	if err != nil {
		t.Fatalf("Get(%s): %v", path, err)
	}
	defer response.Body.Close()
	content, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("reading body of %s: %v", path, err)
	}
	return response.StatusCode, string(content)
}

func TestGetSendsPathTokenAndHeaders(t *testing.T) {
	proxy, _ := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/basic/v2/Rail" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer token-1" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("If-Modified-Since"); got != testLastModified {
			t.Errorf("If-Modified-Since = %q, want the caller's value", got)
		}
		fmt.Fprint(w, "data")
	})

	status, body := mustGet(t, proxy, "v2/Rail", nil, map[string]string{"If-Modified-Since": testLastModified})
	if status != http.StatusOK || body != "data" {
		t.Errorf("got %d %q", status, body)
	}
}

func TestSetBasePath(t *testing.T) {
	proxy, _ := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/maas" {
			t.Errorf("path = %q", r.URL.Path)
		}
	})
	proxy.SetBasePath("/api/")
	mustGet(t, proxy, "maas", nil, nil)
}

func TestGetRenewsTokenOn401(t *testing.T) {
	proxy, fake := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer token-1" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	})

	if status, _ := mustGet(t, proxy, "x", nil, nil); status != http.StatusOK {
		t.Errorf("status = %d", status)
	}
	if tokens, requests := fake.tokenRequests.Load(), fake.apiRequests.Load(); tokens != 2 || requests != 2 {
		t.Errorf("token requests = %d, API requests = %d, want 2 and 2", tokens, requests)
	}
}

func TestGetRenewsTokenNearExpiry(t *testing.T) {
	proxy, fake := newTestProxy(t, func(http.ResponseWriter, *http.Request) {})
	mustGet(t, proxy, "x", nil, nil)
	mustGet(t, proxy, "x", nil, nil)
	if got := fake.tokenRequests.Load(); got != 1 {
		t.Fatalf("token requests = %d, want the token reused", got)
	}

	proxy.tokenRefreshAt = time.Now()
	mustGet(t, proxy, "x", nil, nil)
	if got := fake.tokenRequests.Load(); got != 2 {
		t.Errorf("token requests = %d, want 2", got)
	}
}

func TestGetGivesUpAfterThreeAttempts(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			proxy, fake := newTestProxy(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
			if _, err := proxy.Get(t.Context(), "x", nil, nil); err == nil {
				t.Error("Get returned no error")
			}
			if got := fake.apiRequests.Load(); got != 3 {
				t.Errorf("API requests = %d, want 3", got)
			}
		})
	}
}

func TestGetCountsBothRetriesTogether(t *testing.T) {
	var calls atomic.Int32
	proxy, fake := newTestProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1)%2 == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
	})
	if _, err := proxy.Get(t.Context(), "x", nil, nil); err == nil {
		t.Error("Get returned no error")
	}
	if got := fake.apiRequests.Load(); got != 3 {
		t.Errorf("API requests = %d, want 3", got)
	}
}

func TestGetRecoversAfterAuthFailure(t *testing.T) {
	proxy, fake := newTestProxy(t, func(http.ResponseWriter, *http.Request) {})
	fake.authFails.Store(true)
	if _, err := proxy.Get(t.Context(), "x", nil, nil); err == nil {
		t.Error("Get returned no error")
	}
	if got := fake.apiRequests.Load(); got != 0 {
		t.Errorf("API requests = %d, want none without a token", got)
	}

	fake.authFails.Store(false)
	mustGet(t, proxy, "x", nil, nil)
}

// openBodies counts the response bodies handed out and not yet closed.
type openBodies struct{ count atomic.Int32 }

func (open *openBodies) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := http.DefaultTransport.RoundTrip(request)
	if err == nil {
		open.count.Add(1)
		response.Body = &trackedBody{ReadCloser: response.Body, open: open}
	}
	return response, err
}

type trackedBody struct {
	io.ReadCloser
	open *openBodies
	once sync.Once
}

func (body *trackedBody) Close() error {
	body.once.Do(func() { body.open.count.Add(-1) })
	return body.ReadCloser.Close()
}

func TestGetClosesBodiesItDoesNotReturn(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			proxy, _ := newTestProxy(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
			open := &openBodies{}
			proxy.client.Transport = open
			if _, err := proxy.Get(t.Context(), "x", nil, nil); err == nil {
				t.Error("Get returned no error")
			}
			if got := open.count.Load(); got != 0 {
				t.Errorf("%d bodies left open", got)
			}
		})
	}
}

func TestGetRetriesOn429(t *testing.T) {
	var calls atomic.Int32
	proxy, _ := newTestProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
		}
	})
	if status, _ := mustGet(t, proxy, "x", nil, nil); status != http.StatusOK {
		t.Errorf("status = %d", status)
	}
}

func TestGetReturnsOtherStatusesAsErrors(t *testing.T) {
	proxy, fake := newTestProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	if _, err := proxy.Get(t.Context(), "x", nil, nil); err == nil {
		t.Error("Get returned no error")
	}
	if got := fake.apiRequests.Load(); got != 1 {
		t.Errorf("API requests = %d, want no retry", got)
	}
}

func TestGetStopsWaitingWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	proxy, fake := newTestProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		time.AfterFunc(50*time.Millisecond, cancel)
	})
	proxy.rateLimitDelay = time.Hour

	if _, err := proxy.Get(ctx, "x", nil, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if got := fake.apiRequests.Load(); got != 1 {
		t.Errorf("API requests = %d, want 1", got)
	}
}

func TestGetStopsWaitingForAnotherRenewal(t *testing.T) {
	proxy, _ := newTestProxy(t, func(http.ResponseWriter, *http.Request) {})
	if err := proxy.lockToken(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer proxy.unlockToken()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := proxy.Get(ctx, "x", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want context.DeadlineExceeded", err)
	}
}

// conditionalAPI serves "data" with testLastModified, or 304 to a request that
// already has it.
func conditionalAPI(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("If-Modified-Since") == testLastModified {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Last-Modified", testLastModified)
	fmt.Fprint(w, "data")
}

func mustGetIfChanged(t *testing.T, proxy *TDXProxy, params map[string]string) (status int, confirm func()) {
	t.Helper()
	response, confirm, err := proxy.GetIfChanged(t.Context(), "x", params)
	if err != nil {
		t.Fatalf("GetIfChanged: %v", err)
	}
	response.Body.Close()
	return response.StatusCode, confirm
}

func TestGetIfChangedIsConditionalOnlyAfterConfirm(t *testing.T) {
	proxy, _ := newTestProxy(t, conditionalAPI)

	for range 2 {
		if status, _ := mustGetIfChanged(t, proxy, nil); status != http.StatusOK {
			t.Fatalf("status before confirm = %d, want 200", status)
		}
	}
	_, confirm := mustGetIfChanged(t, proxy, nil)
	confirm()
	for range 2 {
		status, confirm := mustGetIfChanged(t, proxy, nil)
		if status != http.StatusNotModified {
			t.Fatalf("status after confirm = %d, want 304", status)
		}
		confirm()
	}
}

// A poller that fails on a new version has to get it again, although an older
// one is confirmed.
func TestGetIfChangedRepeatsAnUnconfirmedNewVersion(t *testing.T) {
	version := testLastModified
	proxy, _ := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-Modified-Since") == version {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Last-Modified", version)
	})
	_, confirm := mustGetIfChanged(t, proxy, nil)
	confirm()

	version = "Tue, 02 Jan 2024 00:00:00 GMT"
	if status, _ := mustGetIfChanged(t, proxy, nil); status != http.StatusOK {
		t.Fatalf("new version = %d, want 200", status)
	}
	status, confirm := mustGetIfChanged(t, proxy, nil)
	if status != http.StatusOK {
		t.Fatalf("unconfirmed new version = %d, want 200 again", status)
	}
	confirm()
	if status, _ := mustGetIfChanged(t, proxy, nil); status != http.StatusNotModified {
		t.Errorf("confirmed new version = %d, want 304", status)
	}
}

func TestGetStaysUnconditionalAfterConfirm(t *testing.T) {
	proxy, _ := newTestProxy(t, conditionalAPI)
	_, confirm := mustGetIfChanged(t, proxy, nil)
	confirm()

	if status, body := mustGet(t, proxy, "x", nil, nil); status != http.StatusOK || body != "data" {
		t.Errorf("Get = %d %q, want the full content", status, body)
	}
}

func TestGetPassesOnA304TheCallerAskedFor(t *testing.T) {
	proxy, _ := newTestProxy(t, conditionalAPI)
	status, _ := mustGet(t, proxy, "x", nil, map[string]string{"If-Modified-Since": testLastModified})
	if status != http.StatusNotModified {
		t.Errorf("status = %d, want 304", status)
	}
}

func TestGetIfChangedWithoutLastModified(t *testing.T) {
	proxy, _ := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if got, ok := r.Header["If-Modified-Since"]; ok {
			t.Errorf("If-Modified-Since = %q, want none", got)
		}
	})
	for range 2 {
		status, confirm := mustGetIfChanged(t, proxy, nil)
		if status != http.StatusOK {
			t.Fatalf("status = %d", status)
		}
		confirm()
	}
}

// Several parameters in one request have to hit the same Last-Modified entry
// on every call, whatever order the map yields them in.
func TestGetIfChangedWithSeveralParams(t *testing.T) {
	proxy, _ := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.URL.Query().Get("$select"), "A,B"; got != want {
			t.Errorf("$select = %q, want %q", got, want)
		}
		conditionalAPI(w, r)
	})

	params := map[string]string{"$top": "1", "$format": "JSON", "$select": "A,B"}
	_, confirm := mustGetIfChanged(t, proxy, params)
	confirm()
	for range 50 {
		if status, _ := mustGetIfChanged(t, proxy, params); status != http.StatusNotModified {
			t.Fatalf("repeated status = %d, want 304", status)
		}
	}
}

// Meaningful under -race; the counts also show that requests rejected together
// share one renewal.
func TestConcurrentGet(t *testing.T) {
	const requests = 20
	var rejected sync.WaitGroup
	rejected.Add(requests)
	proxy, fake := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer token-1" {
			rejected.Done()
			rejected.Wait()
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Last-Modified", testLastModified)
	})

	var wait sync.WaitGroup
	for range requests {
		wait.Go(func() {
			response, confirm, err := proxy.GetIfChanged(t.Context(), "x", nil)
			if err != nil {
				t.Errorf("Get: %v", err)
				return
			}
			response.Body.Close()
			confirm()
		})
	}
	wait.Wait()
	if got := fake.tokenRequests.Load(); got != 2 {
		t.Errorf("token requests = %d, want 2", got)
	}
}

func TestLastModifiedCacheKeepsRecentlyUsedURLs(t *testing.T) {
	var cache lastModifiedCache
	cache.store("polled", testLastModified)
	for i := range 3 * maxLastModifiedEntries {
		cache.store(fmt.Sprintf("dated/%d", i), testLastModified)
		if _, ok := cache.load("polled"); !ok {
			t.Fatalf("the URL in use was evicted after %d others", i+1)
		}
	}
	if got := len(cache.entries); got != maxLastModifiedEntries {
		t.Errorf("entries = %d, want %d", got, maxLastModifiedEntries)
	}
	if _, ok := cache.load("dated/0"); ok {
		t.Error("the oldest URL is still held")
	}
}
