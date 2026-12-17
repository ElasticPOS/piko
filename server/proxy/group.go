package proxy

import (
	"net/http"
	"net/url"
	"strings"

	pikogroup "github.com/andydunstall/piko/pkg/group"
)

// groupPathPrefix prefixes a request path that addresses a group of upstreams
// within an endpoint, such as '/_g/branch-1/api/orders' which addresses group
// 'branch-1'.
const groupPathPrefix = "/_g/"

// GroupCookie names the cookie a browser keeps its preferred group in.
//
// A web app served by its upstreams can't address a group with a path prefix,
// as its pages load their scripts and call their API from absolute paths that
// drop the prefix. The cookie travels with every such request instead, so the
// page and everything it loads come from the same group.
//
// Unlike the path prefix, the cookie is only a preference: if no upstream in
// the group is connected, the request is load balanced among every upstream
// on the endpoint as though there were no cookie. A cookie left behind for a
// group that has gone, such as a branch whose till was moved, then never
// stops the page loading.
const GroupCookie = "piko_group"

// groupListPath is the path that lists the groups within an endpoint (see
// Server.listGroups). It names no group, so it never addresses an upstream's
// own path.
const groupListPath = groupPathPrefix

// PreferredGroupFromRequest returns the group named by the request's group
// cookie (see GroupCookie), or an empty string if it has none or it names no
// valid group.
//
// Only a request that doesn't address a group by its path uses the
// preference, as the path is explicit.
func PreferredGroupFromRequest(r *http.Request) string {
	cookie, err := r.Cookie(GroupCookie)
	if err != nil {
		return ""
	}
	if err := pikogroup.Validate(cookie.Value); err != nil {
		return ""
	}
	return cookie.Value
}

// isGroupListRequest returns whether the request asks Piko for the groups
// within the endpoint, rather than being proxied to an upstream.
func isGroupListRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	return r.URL.EscapedPath() == groupListPath
}

// GroupFromRequest returns the upstream group addressed by the request, or an
// empty string if the request doesn't address a group.
//
// Only upstreams that registered themselves in the group serve the request,
// whereas a request without a group is load balanced among every upstream on
// the endpoint (see upstream.Manager.Select).
//
// The prefix addresses Piko rather than the upstream service, so it is
// stripped from the path before the request is proxied to an upstream (see
// stripGroupPath).
func GroupFromRequest(r *http.Request) string {
	group, _ := cutGroupPath(r.URL.EscapedPath())
	if group == "" {
		return ""
	}

	// A group is limited to unreserved characters when it registers, so it is
	// never escaped, though a client may still escape it.
	unescaped, err := url.PathUnescape(group)
	if err != nil {
		return group
	}
	return unescaped
}

// withoutGroupPath returns a shallow copy of the request with the group prefix
// removed from its path, leaving the given request unchanged (like
// http.StripPrefix).
func withoutGroupPath(r *http.Request) *http.Request {
	r2 := new(http.Request)
	*r2 = *r
	r2.URL = new(url.URL)
	*r2.URL = *r.URL
	stripGroupPath(r2.URL)
	return r2
}

// stripGroupPath removes the group prefix from the URL, leaving the path the
// upstream service expects.
func stripGroupPath(u *url.URL) {
	group, path := cutGroupPath(u.EscapedPath())
	if group == "" {
		return
	}

	unescaped, err := url.PathUnescape(path)
	if err != nil {
		// EscapedPath only returns a valid encoding, so this can't happen.
		return
	}
	u.Path = unescaped
	u.RawPath = path
}

// cutGroupPath splits the group prefix from the given escaped path, returning
// the group it addresses and the path to forward to the upstream.
//
// Returns an empty group and the path unchanged if the path doesn't address a
// group.
func cutGroupPath(escapedPath string) (group string, path string) {
	if !strings.HasPrefix(escapedPath, groupPathPrefix) {
		return "", escapedPath
	}

	var found bool
	group, path, found = strings.Cut(escapedPath[len(groupPathPrefix):], "/")
	if group == "" {
		// '/_g/' addresses no group, so treat it as an ordinary path.
		return "", escapedPath
	}
	if !found {
		// '/_g/branch-1' addresses the root of the group.
		return group, "/"
	}
	return group, "/" + path
}
