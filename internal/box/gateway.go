package box

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// Gateway is the only way into a server: it answers localhost with the UI and
// <name>.localhost with that environment. Every other host name is refused, so
// that a web page elsewhere cannot reach the UI through a name of its own.
type Gateway struct {
	ui        http.Handler
	port      int // the one that browsers use
	routes    atomic.Pointer[map[string]route]
	transport *http.Transport
	proxy     *httputil.ReverseProxy
}

type routeKey struct{}

func newGateway(ui http.Handler, port int) *Gateway {
	g := &Gateway{ui: ui, port: port, transport: &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     30 * time.Second,
		DisableCompression:  true,
	}}
	g.set(nil)
	g.proxy = &httputil.ReverseProxy{
		Transport:     g.transport,
		FlushInterval: -1,
		Rewrite: func(p *httputil.ProxyRequest) {
			r := p.In.Context().Value(routeKey{}).(route)
			p.SetURL(&url.URL{Scheme: "http", Host: r.address()})
			p.Out.Host = p.In.Host
			p.Out.URL.RawQuery = p.In.URL.RawQuery
			p.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, _ error) {
			name := r.Context().Value(routeKey{}).(route).name
			http.Error(w, "BranchBox: "+name+" is not answering.", http.StatusBadGateway)
		},
	}
	return g
}

func (r route) address() string { return fmt.Sprintf("%s:%d", r.container, r.port) }

func (g *Gateway) set(routes []route) {
	byName := make(map[string]route, len(routes))
	for _, r := range routes {
		byName[r.name] = r
	}
	g.routes.Store(&byName)
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(host)
	if host == "localhost" || host == "127.0.0.1" {
		g.ui.ServeHTTP(w, r)
		return
	}
	if name, ok := strings.CutSuffix(host, ".localhost"); ok {
		if to, ok := (*g.routes.Load())[name]; ok {
			g.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), routeKey{}, to)))
			return
		}
	}
	http.Error(w, "BranchBox: no running environment has this address.", http.StatusNotFound)
}

// probe asks the app for a page and returns the status, or 0 for no answer.
func (g *Gateway) probe(ctx context.Context, r route, path string) int {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+r.address()+path, nil)
	if err != nil {
		return 0
	}
	req.Host = fmt.Sprintf("%s.localhost:%d", r.name, g.port)
	res, err := g.transport.RoundTrip(req) // unlike a client, it follows no redirect
	if err != nil {
		return 0
	}
	res.Body.Close()
	return res.StatusCode
}
