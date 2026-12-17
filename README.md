<p align="center">
  <img src="assets/images/logo.png?raw=true" width='40%'>
</p>

---

- [What Is Piko?](#what-is-piko)
- [Design Goals](#design-goals)
- [Getting Started](#getting-started)
- [How Piko Works](#how-piko-works)
- [Support](#support)
- [Docs](#docs)
- [Contributing](#contributing)
- [License](#license)

## What Is Piko?

Piko is a reverse proxy that provides a secure way to connect to services that
aren’t publicly routable, known as tunneling. Instead of sending traffic
directly to your services, your upstream services open outbound-only
connections (tunnels) to Piko, then Piko forwards traffic to your services via
their established connections.

Piko has two key design goals:
* Built to serve production traffic by running as a cluster of nodes for fault
tolerance, horizontal scaling and zero-downtime deployments
* Simple to host behind a HTTP(S) load balancer on Kubernetes

Therefore Piko can be used as an open-source alternative to
[Ngrok](https://ngrok.com/).

Such as you may use Piko to expose services in a customer network, a bring your
own cloud (BYOC) service, or to connect to user devices.

## Reverse Proxy

In a traditional reverse proxy, you configure routing rules describing how to
route incoming traffic to your upstream services. The proxy will then open
connections to your services and forward incoming traffic. This means your
upstream services must be discoverable and have an exposed port that's
accessible from the proxy.

Whereas with Piko, your upstreams open outbound-only connections to the
[Piko server](https://github.com/andydunstall/piko/wiki/Server) and specify
what endpoint they are listening on. Piko then forwards incoming traffic to the
correct upstream via its outbound connection.

Therefore your services may run anywhere without requiring a public route, as
long as they can open a connection to the Piko server.

## Endpoints

Upstream services listen for traffic on a particular endpoint. Piko then
manages routing incoming connections and requests to an upstream service
listening on the target endpoint. If multiple upstreams are listening on the
same endpoint, requests are load balanced among the available upstreams.

No static configuration is required to configure endpoints, upstreams can
listen on any endpoint they choose.

You can open an upstream listener using the
[Piko agent](https://github.com/andydunstall/piko/wiki/Agent), which supports
both HTTP and TCP upstreams. Such as to listen on endpoint `my-endpoint` and
forward traffic to `localhost:3000`:
```
# HTTP listener.
$ piko agent http my-endpoint 3000

# TCP listener.
$ piko agent tcp my-endpoint 3000
```

You can also use the [Go SDK](https://github.com/andydunstall/piko/wiki/Go-SDK)
to listen directly from your application using a standard `net.Listener`.

<p align="center">
  <img src="assets/images/overview.png" alt="overview" width="80%"/>
</p>

### HTTP(S)

Piko acts as a transparent HTTP(S) reverse proxy.

Incoming HTTP(S) requests identify the target endpoint to connect to using
either the `Host` header or `x-piko-endpoint` header.

When using the `Host` header, Piko uses the first segment as the endpoint ID.
Such as if your hosting Piko with a wildcard domain at `*.piko.example.com`,
sending a request to `foo.piko.example.com` will be routed to an upstream
listening on endpoint `foo`.

To avoid having to set up a wildcard domain you can instead use the
`x-piko-endpoint` header, such as if Piko is hosted at `piko.example.com`, you
can send requests to endpoint `foo` using header `x-piko-endpoint: foo`.

### TCP

Piko supports proxying TCP traffic, though unlike HTTP it requires using either
[Piko forward](https://github.com/andydunstall/piko/wiki/Forward) or the
[Go SDK](https://github.com/andydunstall/piko/wiki/Go-SDK) to map the desired
local TCP port to the target endpoint.

Piko forward listens on a local TCP port and forwards connections to the
configured upstream endpoint via the Piko server.

Such as to listen on port `3000` and forward connections to endpoint
`my-endpoint`:
```
piko forward 3000 my-endpoint
```

Note unlike with HTTP, there is no way to identify the target endpoint when
connecting with raw TCP, which is why you must first connect to Piko forward
instead of connecting directly to the Piko server. Piko forward can also
authenticate with the server and forward connections via TLS.

You can also use the [Go SDK](https://github.com/andydunstall/piko/wiki/Go-SDK)
to open a `net.Conn` that's connected to the configured endpoint.

### Groups

Upstreams listening on the same endpoint may join a group, such as the branch
or site their machine sits in. Requests addressed to a group are load balanced
among the upstreams in that group alone, whereas requests addressed to the
endpoint are load balanced among all of its upstreams, grouped or not.

An upstream joins a group with `--group`, such as the two machines at branch 1
both listening on endpoint `my-endpoint`:
```
$ piko agent http my-endpoint 3000 --group branch-1
```

Requests address a group with a `/_g/<group>/` path prefix, such as to send
`/api/orders` to an upstream in `branch-1`:
```
$ curl http://my-endpoint.piko.example.com/_g/branch-1/api/orders
```

The prefix addresses Piko rather than your service, so it's stripped before the
request is proxied, meaning the upstream above serves `/api/orders`. Requests
without a prefix are unaffected and continue to be load balanced among every
upstream on the endpoint.

If no upstream has joined the addressed group, Piko replies `502` rather than
falling back to the endpoint's other upstreams.

A web app served by your upstreams usually can't carry the prefix, as its pages
load scripts and call APIs from absolute paths. A browser can prefer a group
with the `piko_group` cookie instead, so a page and everything it loads come
from the same group:
```
$ curl --cookie piko_group=branch-1 http://my-endpoint.piko.example.com/
```

Unlike the prefix the cookie is only a preference: if no upstream has joined
its group, the request is load balanced among the endpoint's upstreams as though
there were no cookie, so a cookie left for a group that has gone never stops a
page loading. A request with a prefix ignores the cookie.

`GET /_g/` lists the groups with a connected upstream on the endpoint, on any
node, rather than being proxied:
```
$ curl http://my-endpoint.piko.example.com/_g/
{"groups":["branch-1","branch-2"]}
```

With TCP there is no request path to carry a group, so Piko forward names it
with a flag instead:
```
$ piko forward tcp 3000 my-endpoint --group branch-1
```

The same group may be set per port under `ports` in `forward.yaml`, and the
[Go SDK](https://github.com/andydunstall/piko/wiki/Go-SDK) takes it as a dial
option, `piko.WithGroup("branch-1")`.

Groups are limited to letters, digits, `-`, `_`, `.` and `~`.

Note a group is a route within an endpoint, not a security boundary: tokens
scope themselves to endpoints, so a client permitted to access an endpoint may
address any of its groups.

## Authentication

Piko can authenticate incoming connections with a JWT. Auth is configured
separately for each listener, under `proxy.auth`, `upstream.auth` and
`admin.auth` (plus `tenants[].auth` when using tenants), and each takes the
same options.

A token may scope itself to a set of endpoints, in which case it may only be
used to connect to those endpoints. By default Piko reads them from the
`piko.endpoints` claim:
```
{
  "piko": {
    "endpoints": ["my-endpoint"]
  }
}
```

### Endpoints claim

If your token issuer puts the endpoints somewhere else, `endpoints_claim`
lists the claims to read them from. Each entry is a claim name, optionally
dot-notated to reach a nested claim:
```
upstream:
  auth:
    hmac_secret_key: "..."
    endpoints_claim:
      # {"endpoint_id": "my-endpoint"}
      - endpoint_id
      # {"piko": {"endpoint_id": "my-endpoint"}}
      - piko.endpoint_id
```

Or as a flag, taking the claims comma separated:
```
piko server --upstream.auth.endpoints-claim endpoint_id,piko.endpoint_id
```

The value found may be an array of strings or a single string. The endpoints
found at each claim are combined, so a token carrying more than one of them is
permitted on all the endpoints they name. This is intended for migrating
between claims, where older tokens carry one and newer tokens the other, and
both must keep working. Defaults to `piko.endpoints`.

A token may name an endpoint by the hostname it is reached on, in which case
only the bottom-level domain is used — `harmonypos.example.com` scopes the
token to endpoint `harmonypos`. This is the same rule Piko uses to take the
endpoint ID from a request's `Host` header, so a claim can carry whichever
form your issuer already has. A value with no domain is used as-is.

### Requiring endpoints

A token whose endpoints claim is missing or empty is unscoped, and by default
an unscoped token may connect to **any** endpoint. If your issuer is expected
to always scope its tokens, a claim that silently goes missing therefore
widens access rather than denying it.

Set `require_endpoints` to reject unscoped tokens instead, so every token must
name the endpoints it may use:
```
upstream:
  auth:
    hmac_secret_key: "..."
    require_endpoints: true
```

Or as a flag:
```
piko server --upstream.auth.require-endpoints
```

The token is rejected when no claim listed in `endpoints_claim` yields any
endpoints, even if it is otherwise perfectly valid. Piko responds
`401 Unauthorized` with `{"error": "token missing endpoints"}`, distinct from
the `invalid token` returned for a bad signature or a failed `aud`/`iss`
check, and logs which claims it looked in.

## Design Goals

### Production Traffic

Piko is built to serve production traffic by running the Piko server as a
cluster of nodes to be fault tolerant, scale horizontally and support zero
downtime deployments.

Say an upstream is listening for traffic on endpoint E and connects to node N.
Node N will notify the other nodes that it has a listener for endpoint E, so
they can route incoming traffic for that endpoint to node N, which then
forwards the traffic to the upstream via its outbound-only connection to the
server. If node N fails or is deprovisioned, the upstream listener will
reconnect to another node and the cluster propagates the new routing
information to the other nodes in the cluster. See
[How Piko Works](https://github.com/andydunstall/piko/wiki/How-Piko-Works)
for details.

Piko also has a Prometheus endpoint, access logging, and status API so you can
monitor your deployment and debug issues. See observability for details.

### Hosting

Piko is built to be simple to host on Kubernetes. This means it can run as a
cluster of nodes (such as a StatefulSet), supports gradual rollouts, and can be
hosted behind a HTTP load balancer or Kubernetes Gateway.

Upstream services and downstream clients may connect to any node in the cluster
via the load balancer, then the cluster manages routing traffic to the
appropriate upstream.

See [Kubernetes](https://github.com/andydunstall/piko/wiki/Server-Kubernetes)
for details.

## Getting Started

See [Getting Started](https://github.com/andydunstall/piko/wiki/Getting-Started).

## How Piko Works

See [How Piko Works](https://github.com/andydunstall/piko/wiki/How-Piko-Works).

## Support

Use [GitHub Discussions](https://github.com/andydunstall/piko/discussions) to
ask questions, get help, or suggest ideas.

## Docs

See [Wiki](https://github.com/andydunstall/piko/wiki/).

## Contributing

See [CONTRIBUTING](./CONTRIBUTING.md).

## License
MIT License, please see [LICENSE](LICENSE) for details.
