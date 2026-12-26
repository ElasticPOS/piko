package proxy

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/andydunstall/piko/pkg/auth"
	pikogroup "github.com/andydunstall/piko/pkg/group"
	"github.com/andydunstall/piko/pkg/log"
	"github.com/andydunstall/piko/pkg/middleware"
	"github.com/andydunstall/piko/server/config"
	"github.com/andydunstall/piko/server/upstream"
)

type Server struct {
	upstreams upstream.Manager

	homes *homeGroups

	httpProxy *HTTPProxy
	tcpProxy  *TCPProxy

	httpServer *http.Server

	logger log.Logger
}

func NewServer(
	upstreams upstream.Manager,
	proxyConfig config.ProxyConfig,
	registry *prometheus.Registry,
	verifier *auth.MultiTenantVerifier,
	tlsConfig *tls.Config,
	logger log.Logger,
) *Server {
	logger = logger.WithSubsystem("proxy")

	httpProxy := NewHTTPProxy(upstreams, proxyConfig.Timeout, logger)

	router := gin.New()
	s := &Server{
		upstreams: upstreams,
		homes:     newHomeGroups(),
		httpProxy: httpProxy,
		tcpProxy:  NewTCPProxy(upstreams, httpProxy, logger),
		httpServer: &http.Server{
			Handler:           router,
			TLSConfig:         tlsConfig,
			ReadTimeout:       proxyConfig.HTTP.ReadTimeout,
			ReadHeaderTimeout: proxyConfig.HTTP.ReadHeaderTimeout,
			WriteTimeout:      proxyConfig.HTTP.WriteTimeout,
			IdleTimeout:       proxyConfig.HTTP.IdleTimeout,
			MaxHeaderBytes:    proxyConfig.HTTP.MaxHeaderBytes,
			ErrorLog:          logger.StdLogger(zapcore.WarnLevel),
		},
		logger: logger,
	}

	// Recover from panics.
	router.Use(gin.CustomRecoveryWithWriter(nil, s.panicRoute))

	if verifier != nil {
		authMiddleware := middleware.NewAuth(verifier, logger)
		router.Use(authMiddleware.Verify)
	}

	router.Use(middleware.NewLogger(proxyConfig.AccessLog, logger))

	metrics := middleware.NewMetrics("proxy")
	if registry != nil {
		metrics.Register(registry)
	}
	router.Use(metrics.Handler())

	s.registerRoutes(router)

	return s
}

func (s *Server) Serve(ln net.Listener) error {
	s.logger.Info(
		"starting proxy server",
		zap.String("addr", ln.Addr().String()),
	)

	var err error
	if s.httpServer.TLSConfig != nil {
		err = s.httpServer.ServeTLS(ln, "", "")
	} else {
		err = s.httpServer.Serve(ln)
	}

	if err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("http serve: %w", err)
	}
	return nil
}

func (s *Server) Shutdown(ctx context.Context) error {
	if err := s.httpServer.Shutdown(ctx); err != nil {
		return err
	}
	return nil
}

func (s *Server) registerRoutes(router *gin.Engine) {
	// All /_piko routes are reserved.
	piko := router.Group("/_piko")
	v1 := piko.Group("/v1")
	v1.GET("/tcp/:endpointID", s.proxyTCPRoute)

	router.NoRoute(s.proxyHTTPRoute)
}

func (s *Server) proxyHTTPRoute(c *gin.Context) {
	endpointID := EndpointIDFromRequest(c.Request)
	if endpointID == "" {
		s.logger.Warn("request missing endpoint id")
		c.JSON(
			http.StatusBadRequest,
			gin.H{"error": "missing endpoint id"},
		)
		return
	}

	// Verify the token is permitted to access the target endpoint.
	token, ok := c.Get(middleware.TokenContextKey)
	if ok {
		// If the token contains a set of permitted endpoints, verify the
		// target endpoint matches one of those endpoints. Otherwise if the
		// token doesn't contain any endpoints the client can access any
		// endpoint.
		endpointToken := token.(*auth.Token)
		if !endpointToken.EndpointPermitted(endpointID) {
			s.logger.Warn(
				"endpoint not permitted",
				zap.Strings("token-endpoints", endpointToken.Endpoints),
				zap.String("endpoint-id", endpointID),
			)
			c.JSON(
				http.StatusUnauthorized,
				gin.H{"error": "endpoint not permitted"},
			)
			return
		}
	}

	// The token scopes the client to an endpoint, not to the groups within it,
	// so the groups are listed and read after the endpoint is authorized.
	if isGroupListRequest(c.Request) {
		s.listGroups(c, endpointID)
		return
	}

	group := GroupFromRequest(c.Request)
	if group == "" && isAIAppRequest(c.Request) {
		// Ahead of the cookie: the app itself sends none, and the browser's
		// may name another till than the one the app registered with.
		group = s.homes.Get(endpointID, s.upstreams.Groups(endpointID))
	}
	preferred := ""
	if group == "" {
		preferred = PreferredGroupFromRequest(c.Request)
	}

	s.httpProxy.ServeHTTP(c.Writer, c.Request, endpointID, group, preferred)
}

type listGroupsResponse struct {
	Groups []string `json:"groups"`
}

// listGroups responds with the groups within the endpoint that have a
// connected upstream, so a client can find the groups to address, such as a
// till in each of a customer's branches.
//
// The groups are routing keys, not credentials: each upstream still
// authenticates the requests addressed to it.
func (s *Server) listGroups(c *gin.Context, endpointID string) {
	// Upstreams come and go, so a cached list would address groups that have
	// gone.
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, listGroupsResponse{
		Groups: s.upstreams.Groups(endpointID),
	})
}

func (s *Server) proxyTCPRoute(c *gin.Context) {
	endpointID := c.Param("endpointID")

	// Verify the token is permitted to access the target endpoint.
	token, ok := c.Get(middleware.TokenContextKey)
	if ok {
		// If the token contains a set of permitted endpoints, verify the
		// target endpoint matches one of those endpoints. Otherwise if the
		// token doesn't contain any endpoints the client can access any
		// endpoint.
		endpointToken := token.(*auth.Token)
		if !endpointToken.EndpointPermitted(endpointID) {
			s.logger.Warn(
				"endpoint not permitted",
				zap.Strings("token-endpoints", endpointToken.Endpoints),
				zap.String("endpoint-id", endpointID),
			)
			c.JSON(
				http.StatusUnauthorized,
				gin.H{"error": "endpoint not permitted"},
			)
			return
		}
	}

	// A TCP connection has no request path to address a group with, so the
	// group is named by the dial URL instead. Like the endpoint, the group
	// carries over when the connection is forwarded to another node.
	group := c.Query("group")
	if err := pikogroup.Validate(group); err != nil {
		s.logger.Warn(
			"invalid group",
			zap.String("endpoint-id", endpointID),
			zap.String("group", group),
			zap.Error(err),
		)
		c.JSON(
			http.StatusBadRequest,
			gin.H{"error": "invalid group: " + err.Error()},
		)
		return
	}

	s.tcpProxy.ServeHTTP(c.Writer, c.Request, endpointID, group)
}

func (s *Server) panicRoute(c *gin.Context, err any) {
	s.logger.Error(
		"handler panic",
		zap.String("path", c.FullPath()),
		zap.Any("err", err),
	)
	c.AbortWithStatus(http.StatusInternalServerError)
}

// EndpointIDFromRequest returns the endpoint ID from the HTTP request, or an
// empty string if no endpoint ID is specified.
//
// This will check both the 'x-piko-endpoint' header and 'Host' header, where
// x-piko-endpoint takes precedence.
//
// An 'x-piko-endpoint' header containing '/' is ignored, as upstreams
// register on a path segment so no upstream can ever listen on it.
func EndpointIDFromRequest(r *http.Request) string {
	endpointID := r.Header.Get("x-piko-endpoint")
	if endpointID != "" && !strings.Contains(endpointID, "/") {
		return endpointID
	}

	// Strip the port if given.
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}

	if host == "" {
		return ""
	}
	if net.ParseIP(host) != nil {
		// Ignore IP addresses.
		return ""
	}
	if strings.Contains(host, ".") {
		// If a host is given and contains a separator, use the bottom-level
		// domain as the endpoint ID.
		//
		// Such as if the domain is 'xyz.piko.example.com', then 'xyz' is the
		// endpoint ID.
		return strings.Split(host, ".")[0]
	}

	return ""
}

func init() {
	// Disable Gin debug logs.
	gin.SetMode(gin.ReleaseMode)
}
