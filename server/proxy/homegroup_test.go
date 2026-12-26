package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/andydunstall/piko/server/upstream"
)

func TestIsAIAppRequest(t *testing.T) {
	for path, want := range map[string]bool{
		"/mcp":             true,
		"/oauth/register":  true,
		"/oauth/authorize": true,
		"/oauth/token":     true,
		"/.well-known/oauth-authorization-server":   true,
		"/.well-known/oauth-protected-resource":     true,
		"/.well-known/oauth-protected-resource/mcp": true,
		"/":                    false,
		"/mcpx":                false,
		"/api/oauth/consent":   false,
		"/panel/oauth/consent": false,
		"/.well-known/other":   false,
		"/_g/branch-1/mcp":     false,
	} {
		r := httptest.NewRequest(http.MethodGet, "http://my-endpoint.example.com"+path, nil)
		assert.Equal(t, want, isAIAppRequest(r), path)
	}
}

func TestHomeGroups(t *testing.T) {
	now := time.Unix(1000, 0)
	newHomes := func() *homeGroups {
		now = time.Unix(1000, 0)
		return &homeGroups{now: func() time.Time { return now }, homes: map[string]homeGroup{}}
	}

	t.Run("the first of several groups", func(t *testing.T) {
		h := newHomes()
		assert.Equal(t, "a", h.Get("shop", []string{"a", "b"}))
	})

	// One till must be reached exactly as before, even after it changes branch.
	t.Run("an endpoint that never had several groups has none", func(t *testing.T) {
		h := newHomes()
		assert.Empty(t, h.Get("shop", nil))
		assert.Empty(t, h.Get("shop", []string{"a"}))
		assert.Empty(t, h.Get("shop", []string{"b"}))
	})

	// Another till would refuse the app's tokens, and the app would drop its
	// connection for good.
	t.Run("stays while its upstream is away", func(t *testing.T) {
		h := newHomes()
		h.Get("shop", []string{"a", "b", "c"})
		assert.Equal(t, "a", h.Get("shop", []string{"b", "c"}))
		assert.Equal(t, "a", h.Get("shop", []string{"b"}))
		assert.Equal(t, "a", h.Get("shop", nil))
	})

	t.Run("gives way once it has been away too long", func(t *testing.T) {
		h := newHomes()
		h.Get("shop", []string{"a", "b", "c"})
		now = now.Add(homeGroupHold + time.Second)
		assert.Equal(t, "b", h.Get("shop", []string{"b", "c"}))
	})

	t.Run("being connected renews it", func(t *testing.T) {
		h := newHomes()
		h.Get("shop", []string{"a", "b"})
		now = now.Add(homeGroupHold - time.Second)
		h.Get("shop", []string{"a"})
		now = now.Add(homeGroupHold - time.Second)
		assert.Equal(t, "a", h.Get("shop", []string{"b"}))
	})

	t.Run("an earlier group takes over when it connects", func(t *testing.T) {
		h := newHomes()
		h.Get("shop", []string{"b", "c"})
		assert.Equal(t, "a", h.Get("shop", []string{"a", "b", "c"}))
	})

	t.Run("endpoints are apart", func(t *testing.T) {
		h := newHomes()
		h.Get("shop", []string{"a", "b"})
		assert.Equal(t, "c", h.Get("other", []string{"c", "d"}))
	})
}

// TestServer_HTTPHomeGroup tests an AI app's requests, which carry no group,
// all reach one upstream of an endpoint with several groups.
func TestServer_HTTPHomeGroup(t *testing.T) {
	serve := func(t *testing.T, connected *[]string, asked *[]string) string {
		till := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, r.URL.Path)
		}))
		t.Cleanup(till.Close)
		return serveTestProxy(t, &fakeManager{
			groups: func(string) []string { return *connected },
			handler: func(_ string, group string, _ bool) (upstream.Upstream, bool) {
				*asked = append(*asked, group)
				if group != "" && !containsString(*connected, group) {
					return nil, false
				}
				return &tcpUpstream{addr: till.Listener.Addr().String()}, true
			},
		})
	}

	t.Run("every step reaches the same group", func(t *testing.T) {
		connected, asked := []string{"branch-1", "branch-2"}, []string{}
		addr := serve(t, &connected, &asked)
		for _, path := range []string{
			"/mcp", "/.well-known/oauth-protected-resource/mcp", "/oauth/register", "/oauth/token",
		} {
			status, body := getWithCookie(t, addr, path, "")
			assert.Equal(t, http.StatusOK, status)
			assert.Equal(t, path, body)
		}
		assert.Equal(t, []string{"branch-1", "branch-1", "branch-1", "branch-1"}, asked)
	})

	// The app registered with the home group's till; the browser's panel may
	// be open on another one.
	t.Run("wins over the browser's cookie", func(t *testing.T) {
		connected, asked := []string{"branch-1", "branch-2"}, []string{}
		addr := serve(t, &connected, &asked)
		status, _ := getWithCookie(t, addr, "/oauth/authorize", "piko_group=branch-2")
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, []string{"branch-1"}, asked)
	})

	t.Run("a group in the path wins", func(t *testing.T) {
		connected, asked := []string{"branch-1", "branch-2"}, []string{}
		addr := serve(t, &connected, &asked)
		_, _ = getWithCookie(t, addr, "/_g/branch-2/mcp", "")
		assert.Equal(t, []string{"branch-2"}, asked)
	})

	t.Run("is unavailable, not another till, while its till is away", func(t *testing.T) {
		connected, asked := []string{"branch-1", "branch-2"}, []string{}
		addr := serve(t, &connected, &asked)
		_, _ = getWithCookie(t, addr, "/mcp", "")
		connected = []string{"branch-2"}
		status, _ := getWithCookie(t, addr, "/mcp", "")
		assert.Equal(t, http.StatusBadGateway, status)
		assert.Equal(t, []string{"branch-1", "branch-1"}, asked)
	})

	t.Run("one group or none is served as before", func(t *testing.T) {
		for _, groups := range [][]string{{}, {"branch-1"}} {
			connected, asked := groups, []string{}
			addr := serve(t, &connected, &asked)
			status, _ := getWithCookie(t, addr, "/mcp", "")
			require.Equal(t, http.StatusOK, status)
			assert.Equal(t, []string{""}, asked)
		}
	})
}
