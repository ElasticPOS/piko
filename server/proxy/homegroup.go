package proxy

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// homeGroupHold is how long an endpoint's home group is kept while it has no
// upstream connected. It outlasts a till that is off over a weekend or a
// holiday, and lets a branch that closed give way.
const homeGroupHold = 7 * 24 * time.Hour

// isAIAppRequest returns whether the request is one an AI app (Claude,
// ChatGPT) makes to connect to a till: MCP itself, and the OAuth sign-in
// before it.
//
// The app only knows the endpoint's address, so its requests name no group,
// yet each step works only on the till that answered the one before it.
func isAIAppRequest(r *http.Request) bool {
	path := r.URL.Path
	return path == "/mcp" ||
		strings.HasPrefix(path, "/oauth/") ||
		strings.HasPrefix(path, "/.well-known/oauth-")
}

type homeGroup struct {
	group string
	// seen is when the group last had an upstream connected.
	seen time.Time
}

// homeGroups remembers, for each endpoint that had several groups connected
// at once, the one that serves requests which must all reach the same
// upstream (see isAIAppRequest).
//
// The home is the first group in order. A till's group is its branch ID, a
// ULID, so that is the business's oldest branch.
//
// It is kept in memory by each node: after a restart, the groups connected at
// the next request decide again.
type homeGroups struct {
	mu    sync.Mutex
	homes map[string]homeGroup
	now   func() time.Time
}

func newHomeGroups() *homeGroups {
	return &homeGroups{
		homes: make(map[string]homeGroup),
		now:   time.Now,
	}
}

// Get returns the endpoint's home group given its connected groups, sorted,
// or an empty string if it has never had several.
//
// The home may have no upstream connected: another till would refuse the
// app's tokens, which ends its connection, while an unavailable one is retried.
func (h *homeGroups) Get(endpointID string, connected []string) string {
	h.mu.Lock()
	defer h.mu.Unlock()

	now := h.now()
	home, ok := h.homes[endpointID]
	if ok && now.Sub(home.seen) > homeGroupHold && !slices.Contains(connected, home.group) {
		delete(h.homes, endpointID)
		ok = false
	}

	switch {
	case len(connected) > 1 && (!ok || connected[0] < home.group):
		home = homeGroup{group: connected[0], seen: now}
	case !ok:
		return ""
	case slices.Contains(connected, home.group):
		home.seen = now
	}
	h.homes[endpointID] = home
	return home.group
}
