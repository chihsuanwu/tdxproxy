# tdxproxy

TransTaiwan's Go client for the [TDX platform](https://tdx.transportdata.tw/). The TransTaiwan services that read TDX send their requests through it.

The repository is public, but the API is shaped by what those services need: any minor version may break it, and unused parts are removed. For general use, pin a version or fork.

## Usage

`Get` returns the full content every time:

```go
proxy := tdxproxy.NewProxy(appID, appKey)

response, err := proxy.Get(ctx, "v2/Rail/THSR/DailyTimetable/TrainDates", nil, nil)
```

`GetIfChanged` is for polling. It answers 304 when nothing changed since the content the caller last confirmed:

```go
response, confirm, err := proxy.GetIfChanged(ctx, "v2/Rail/Metro/LiveBoard/KRTC", map[string]string{"$format": "JSON"})
if err != nil {
	return err
}
defer response.Body.Close()

if response.StatusCode == http.StatusNotModified {
	return nil
}
body, err := io.ReadAll(response.Body)
if err != nil {
	return err
}
if err := store(ctx, body); err != nil {
	return err // not confirmed: the next poll gets the full content again
}
confirm()
```

The path is relative to `/api/basic/`; `SetBasePath` changes that prefix, before the first request. A consumer that wants a fake in its tests depends on the `Proxy` interface.

## What it handles

- **Token**: fetched on first use, renewed a minute before it expires or when TDX answers 401. Concurrent requests share one renewal.
- **Rate limit**: a 429 waits one second and retries. A request makes at most three attempts in total, 401 and 429 together.
- **Conditional requests**: `confirm` keeps the `Last-Modified` of that URL in memory, and `GetIfChanged` sends it as `If-Modified-Since` the next time. The most recently used 512 URLs are kept. `Get` is conditional only when the caller passes `If-Modified-Since` itself.
- **Cancellation**: `ctx` stops the request, the wait between attempts and the wait for another request's token renewal. Each HTTP request also has a 10-second timeout, reading the body included, so read the body before slow work such as a database write.

Any status other than 200 and 304 is returned as an error.

## License

MIT, see [LICENSE](LICENSE).
