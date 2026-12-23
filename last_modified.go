package tdxproxy

import "sync"

// maxLastModifiedEntries is well above the URLs any TransTaiwan process polls
// in rotation. The bound is for paths that carry a date or user input, whose
// old URLs are never requested again.
const maxLastModifiedEntries = 512

// lastModifiedCache holds the confirmed Last-Modified of the most recently used
// URLs.
// Losing an entry costs one full response instead of a 304. The zero value is
// ready to use.
type lastModifiedCache struct {
	mutex   sync.Mutex
	entries map[string]lastModifiedEntry
	uses    uint64
}

type lastModifiedEntry struct {
	value   string
	lastUse uint64
}

func (cache *lastModifiedCache) load(fullURL string) (string, bool) {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()

	entry, ok := cache.entries[fullURL]
	if !ok {
		return "", false
	}
	cache.put(fullURL, entry.value)
	return entry.value, true
}

func (cache *lastModifiedCache) store(fullURL, value string) {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()

	if _, ok := cache.entries[fullURL]; !ok && len(cache.entries) >= maxLastModifiedEntries {
		cache.evictLeastRecentlyUsed()
	}
	cache.put(fullURL, value)
}

func (cache *lastModifiedCache) put(fullURL, value string) {
	if cache.entries == nil {
		cache.entries = make(map[string]lastModifiedEntry)
	}
	cache.uses++
	cache.entries[fullURL] = lastModifiedEntry{value: value, lastUse: cache.uses}
}

func (cache *lastModifiedCache) evictLeastRecentlyUsed() {
	var oldestURL string
	oldestUse := cache.uses + 1
	for fullURL, entry := range cache.entries {
		if entry.lastUse < oldestUse {
			oldestURL, oldestUse = fullURL, entry.lastUse
		}
	}
	delete(cache.entries, oldestURL)
}
