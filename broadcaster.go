package main

import "sync"

// broadcaster is a simple in-memory fan-out for ResourceStatus events.
// Each SSE client gets its own buffered channel.
// It also caches the last known status per resource so new clients
// get an immediate snapshot when they connect.
type broadcaster struct {
	mu      sync.RWMutex
	clients map[chan ResourceStatus]struct{}
	cache   map[string]ResourceStatus // key: tenant/kind/name
}

func newBroadcaster() *broadcaster {
	return &broadcaster{
		clients: make(map[chan ResourceStatus]struct{}),
		cache:   make(map[string]ResourceStatus),
	}
}

func (b *broadcaster) subscribe() chan ResourceStatus {
	b.mu.Lock()
	// Room for the whole snapshot, because a full channel drops what doesn't fit.
	ch := make(chan ResourceStatus, len(b.cache)+64)
	b.clients[ch] = struct{}{}
	// Replay cached state so the client gets an immediate snapshot.
	for _, s := range b.cache {
		select {
		case ch <- s:
		default:
		}
	}
	b.mu.Unlock()
	return ch
}

func (b *broadcaster) unsubscribe(ch chan ResourceStatus) {
	b.mu.Lock()
	delete(b.clients, ch)
	b.mu.Unlock()
	close(ch)
}

func (b *broadcaster) publish(s ResourceStatus) {
	key := s.Workspace + "/" + s.Kind + "/" + s.Name
	b.mu.Lock()
	b.cache[key] = s
	for ch := range b.clients {
		select {
		case ch <- s:
		default: // slow client - drop
		}
	}
	b.mu.Unlock()
}

func (b *broadcaster) evict(workspace, kind, name string) {
	key := workspace + "/" + kind + "/" + name
	b.mu.Lock()
	delete(b.cache, key)
	b.mu.Unlock()
}

// readyAt is when the last of a sandbox's resources became ready.
// It is empty while one still isn't, or before its Api shows up. Every demo has one.
func (b *broadcaster) readyAt(workspace string) string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	last, hasAPI := "", false
	for _, s := range b.cache {
		if s.Workspace != workspace || s.Kind == "Pod" {
			continue
		}
		if !s.Ready {
			return ""
		}
		// Kubernetes writes every time in UTC and one format, so text order is time order.
		last = max(last, s.ReadyAt)
		hasAPI = hasAPI || s.Kind == "Api"
	}
	if !hasAPI {
		return ""
	}
	return last
}

// resourceCount is how many resources a sandbox's files created.
// Pods and the Cache inside an Api are made by the platform, so they don't count.
func (b *broadcaster) resourceCount(workspace string) int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	n := 0
	for _, s := range b.cache {
		if s.Workspace == workspace && s.Kind != "Pod" && s.Kind != "Cache" {
			n++
		}
	}
	return n
}
