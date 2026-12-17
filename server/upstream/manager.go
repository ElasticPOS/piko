package upstream

import (
	"crypto/tls"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/andydunstall/piko/server/cluster"
)

// Manager manages the upstream routes for each endpoint.
//
// This includes upstreams connected to the local node, or other server nodes
// in the cluster with a connected upstream for the target endpoint.
type Manager interface {
	// Select looks up an upstream for the given endpoint ID.
	//
	// This will first look for an upstream connected to the local node, and
	// load balance among the available connected upstreams.
	//
	// If there are no upstreams connected for the endpoint, and 'allowForward'
	// is true, it will look for another node in the cluster that has an
	// upstream connection for the endpoint and use that node as the upstream.
	//
	// If 'group' is given, only upstreams that registered themselves in that
	// group are considered. If it's empty, any upstream for the endpoint may
	// be selected, whether it's grouped or not.
	Select(endpointID string, group string, allowForward bool) (Upstream, bool)

	// Groups returns the groups within the endpoint that have an upstream
	// connected to any node in the cluster, sorted.
	Groups(endpointID string) []string

	// AddConn adds a local upstream connection.
	AddConn(u Upstream)

	// RemoveConn removes a local upstream connection.
	RemoveConn(u Upstream)
}

// loadBalancer load balances requests among upstreams in a round-robin
// fashion.
type loadBalancer struct {
	upstreams []Upstream
	nextIndex int
}

func (lb *loadBalancer) Add(u Upstream) {
	lb.upstreams = append(lb.upstreams, u)
}

// Remove removes the upstream, returning false if it wasn't found.
func (lb *loadBalancer) Remove(u Upstream) bool {
	for i := 0; i != len(lb.upstreams); i++ {
		if lb.upstreams[i] != u {
			continue
		}
		lb.upstreams = append(lb.upstreams[:i], lb.upstreams[i+1:]...)
		if len(lb.upstreams) > 0 {
			lb.nextIndex %= len(lb.upstreams)
		}
		return true
	}
	return false
}

func (lb *loadBalancer) Empty() bool {
	return len(lb.upstreams) == 0
}

func (lb *loadBalancer) Next() Upstream {
	if len(lb.upstreams) == 0 {
		return nil
	}

	u := lb.upstreams[lb.nextIndex]
	lb.nextIndex++
	lb.nextIndex %= len(lb.upstreams)
	return u
}

type LoadBalancedManager struct {
	localUpstreams map[string]*loadBalancer

	// localGroups contains the grouped subset of localUpstreams, keyed by
	// cluster.GroupKey. Grouped upstreams appear in both, as an ungrouped request must
	// still reach them.
	localGroups map[string]*loadBalancer

	mu sync.Mutex

	cluster *cluster.State

	metrics *Metrics

	tlsConfig *tls.Config
}

func NewLoadBalancedManager(cluster *cluster.State, proxyClientTLSConfig *tls.Config) *LoadBalancedManager {
	return &LoadBalancedManager{
		localUpstreams: make(map[string]*loadBalancer),
		localGroups:    make(map[string]*loadBalancer),
		cluster:        cluster,
		tlsConfig:      proxyClientTLSConfig,
		metrics:        NewMetrics(),
	}
}

func (m *LoadBalancedManager) Select(
	endpointID string,
	group string,
	allowRemote bool,
) (Upstream, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var lb *loadBalancer
	var ok bool
	if group == "" {
		lb, ok = m.localUpstreams[endpointID]
	} else {
		lb, ok = m.localGroups[cluster.GroupKey(endpointID, group)]
	}
	if ok {
		m.metrics.UpstreamRequestsTotal.Inc()
		return lb.Next(), true
	}
	if !allowRemote {
		return nil, false
	}

	var node *cluster.Node
	if group == "" {
		node, ok = m.cluster.LookupEndpoint(endpointID)
	} else {
		node, ok = m.cluster.LookupGroup(endpointID, group)
	}
	if !ok {
		return nil, false
	}
	m.metrics.RemoteRequestsTotal.With(prometheus.Labels{
		"node_id": node.ID,
	}).Inc()
	return NewNodeUpstream(endpointID, group, node, m.tlsConfig), true
}

func (m *LoadBalancedManager) Groups(endpointID string) []string {
	// The cluster state already holds the local node's groups alongside every
	// other node's, so no local lookup is needed.
	return m.cluster.EndpointGroups(endpointID)
}

func (m *LoadBalancedManager) AddConn(u Upstream) {
	m.mu.Lock()
	defer m.mu.Unlock()

	lb, ok := m.localUpstreams[u.EndpointID()]
	if !ok {
		lb = &loadBalancer{}

		m.metrics.RegisteredEndpoints.Inc()
	}

	lb.Add(u)
	m.localUpstreams[u.EndpointID()] = lb

	m.cluster.AddLocalEndpoint(u.EndpointID())

	if group := u.Group(); group != "" {
		key := cluster.GroupKey(u.EndpointID(), group)

		lb, ok := m.localGroups[key]
		if !ok {
			lb = &loadBalancer{}
		}
		lb.Add(u)
		m.localGroups[key] = lb

		m.cluster.AddLocalGroup(u.EndpointID(), group)
	}

	m.metrics.ConnectedUpstreams.Inc()
}

// RemoveConn removes the upstream connection. Removing an upstream that was
// already removed has no effect, as an upstream may be removed both when it
// disconnects and when it refuses a connection (see ErrGone).
func (m *LoadBalancedManager) RemoveConn(u Upstream) {
	m.mu.Lock()
	defer m.mu.Unlock()

	lb, ok := m.localUpstreams[u.EndpointID()]
	if !ok || !lb.Remove(u) {
		return
	}
	if lb.Empty() {
		delete(m.localUpstreams, u.EndpointID())

		m.metrics.RegisteredEndpoints.Dec()
	}

	m.cluster.RemoveLocalEndpoint(u.EndpointID())

	if group := u.Group(); group != "" {
		key := cluster.GroupKey(u.EndpointID(), group)

		if lb, ok := m.localGroups[key]; ok && lb.Remove(u) {
			if lb.Empty() {
				delete(m.localGroups, key)
			}

			m.cluster.RemoveLocalGroup(u.EndpointID(), group)
		}
	}

	m.metrics.ConnectedUpstreams.Dec()
}

func (m *LoadBalancedManager) Endpoints() map[string]int {
	m.mu.Lock()
	defer m.mu.Unlock()

	endpoints := make(map[string]int)
	for endpointID, lb := range m.localUpstreams {
		endpoints[endpointID] = len(lb.upstreams)
	}
	return endpoints
}

// Upstreams returns the upstreams connected to the local node for the given
// endpoint.
//
// Only client connections are returned, as upstreams forwarding to another
// node are never registered locally.
func (m *LoadBalancedManager) Upstreams(endpointID string) []ConnMetadata {
	m.mu.Lock()
	defer m.mu.Unlock()

	lb, ok := m.localUpstreams[endpointID]
	if !ok {
		return []ConnMetadata{}
	}

	upstreams := make([]ConnMetadata, 0, len(lb.upstreams))
	for _, u := range lb.upstreams {
		conn, ok := u.(*ConnUpstream)
		if !ok {
			continue
		}
		upstreams = append(upstreams, conn.Metadata())
	}
	return upstreams
}

func (m *LoadBalancedManager) Metrics() *Metrics {
	return m.metrics
}
