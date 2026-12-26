package box

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

const (
	proxyName  = "branchbox-proxy"
	proxyImage = "nginx:stable-alpine-slim"
	proxyLabel = "branchbox.port"
)

// reloadScript installs a new configuration and returns once it is in effect:
// a reload runs in the background, and the old workers go on serving the old
// addresses until they are told to shut down, which also changes their title.
const reloadScript = `
workers() { pgrep -f 'nginx: worker process$'; }
wait_for() { n=0; until "$@"; do n=$((n+1)); [ $n -lt 100 ] || { echo "nginx is not responding" >&2; exit 1; }; sleep 0.1; done; }
replaced() { for p in $old; do ! workers | grep -qx "$p" || return 1; done; }
cat > /etc/nginx/nginx.conf && nginx -t -q || exit 1
wait_for workers >/dev/null
old=$(workers)
nginx -s reload && wait_for replaced
`

// route sends <name>.localhost to a container.
type route struct {
	name, container string
	port            int
	networks        []string
}

func proxyConfig(routes []route) string {
	var b strings.Builder
	b.WriteString(`worker_processes 1;
events {}
http {
  resolver 127.0.0.11 valid=2s;
  server_names_hash_bucket_size 128;
  access_log off;
  client_max_body_size 0;
  map $http_upgrade $connection_upgrade { default upgrade; '' ''; }
  proxy_http_version 1.1;
  proxy_buffering off;
  proxy_request_buffering off;
  proxy_read_timeout 1h;
  proxy_set_header Host $http_host;
  proxy_set_header Upgrade $http_upgrade;
  proxy_set_header Connection $connection_upgrade;
  proxy_set_header X-Real-IP $remote_addr;
  proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
  proxy_set_header X-Forwarded-Proto $scheme;
  proxy_set_header X-Forwarded-Host $http_host;
  default_type text/plain;
  server {
    listen 80 default_server;
    return 404 "BranchBox: no running environment has this address. Try: branchbox list\n";
  }
`)
	for _, r := range routes {
		// The variable makes nginx look the container up for each request, so
		// one that is gone cannot stop the proxy from starting.
		fmt.Fprintf(&b, `  server {
    listen 80;
    server_name %s.localhost;
    set $upstream %s:%d;
    location / { proxy_pass http://$upstream; }
    error_page 502 504 = @down;
    location @down { return 502 "BranchBox: %s is not answering. Try: branchbox list\n"; }
  }
`, r.name, r.container, r.port, r.name)
	}
	b.WriteString("}\n")
	return b.String()
}

// syncProxy makes the proxy match the running environments. With none left it
// removes the proxy, so nothing keeps running for no reason.
func (m *Manager) syncProxy(ctx context.Context) error {
	unlock, err := m.lock(ctx, "proxy")
	if err != nil {
		return err
	}
	defer unlock()
	routes, err := m.routes(ctx)
	if err != nil {
		return err
	}
	if m.gateway != nil {
		if err := m.joinNetworks(ctx, routes); err != nil {
			return err
		}
		m.gateway.set(routes)
		return nil
	}
	have, err := lines(ctx, "ps", "-a", "--filter", "name=^"+m.proxy+"$", "--format", `{{.State}}/{{.Label "`+proxyLabel+`"}}`)
	if err != nil {
		return err
	}
	if len(have) > 0 && (len(routes) == 0 || have[0] != "running/"+strconv.Itoa(m.port)) {
		if _, err := docker(ctx, "rm", "-f", m.proxy); err != nil {
			return err
		}
		have = nil
	}
	if len(routes) == 0 {
		return nil
	}
	if len(have) == 0 {
		if _, err := docker(ctx, "run", "-d", "--name", m.proxy, "--restart", "unless-stopped",
			"--label", proxyLabel+"="+strconv.Itoa(m.port),
			"-p", fmt.Sprintf("127.0.0.1:%d:80", m.port), proxyImage); err != nil {
			_, _ = docker(context.WithoutCancel(ctx), "rm", "-f", m.proxy)
			return fmt.Errorf("start the proxy on port %d (if the port is in use, free it or set BRANCHBOX_PORT): %w", m.port, err)
		}
	}
	if err := m.joinNetworks(ctx, routes); err != nil {
		return err
	}
	_, err = outputIn(ctx, strings.NewReader(proxyConfig(routes)), "", "docker", "exec", "-i", m.proxy,
		"sh", "-c", reloadScript)
	return err
}

// joinNetworks connects the proxy's container to the networks of the routes.
func (m *Manager) joinNetworks(ctx context.Context, routes []route) error {
	joined, err := lines(ctx, "inspect", "-f", `{{range $n, $_ := .NetworkSettings.Networks}}{{$n}} {{end}}`, m.proxy)
	if err != nil {
		return err
	}
	for _, r := range routes {
		for _, n := range r.networks {
			if slices.Contains(joined, n) {
				continue
			}
			if _, err := docker(ctx, "network", "connect", n, m.proxy); err != nil {
				return err
			}
			joined = append(joined, n)
		}
	}
	return nil
}

// checkPort finds a busy port before the build instead of after it. Docker
// still has the last word: under WSL, Windows programs are not visible here.
func (m *Manager) checkPort(ctx context.Context) error {
	if m.gateway != nil {
		return nil // this process is listening on it
	}
	if up, err := lines(ctx, "ps", "-q", "--filter", "name=^"+m.proxy+"$", "--filter", "label="+proxyLabel+"="+strconv.Itoa(m.port)); err != nil || len(up) > 0 {
		return err
	}
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", m.port))
	if errors.Is(err, syscall.EADDRINUSE) {
		return fmt.Errorf("port %d is in use by another program; stop it, or choose another port with BRANCHBOX_PORT", m.port)
	}
	if err == nil {
		l.Close()
	}
	return nil
}

// probe asks the app for a page from inside the proxy, so the answer does not
// depend on how the host reaches containers. It returns 0 for no answer.
func (m *Manager) probe(ctx context.Context, r route, path string) int {
	if m.gateway != nil {
		return m.gateway.probe(ctx, r, path)
	}
	// wget fails on 4xx and 5xx, but still prints the status line we want.
	out, _ := docker(ctx, "exec", m.proxy, "sh", "-c", `wget -S -T 5 -O /dev/null --header "Host: $1" "$2" 2>&1; true`,
		"sh", fmt.Sprintf("%s.localhost:%d", r.name, m.port), fmt.Sprintf("http://%s:%d%s", r.container, r.port, path))
	return firstStatus(out)
}

func firstStatus(out string) int {
	for l := range strings.Lines(out) {
		if f := strings.Fields(l); len(f) > 1 && strings.HasPrefix(f[0], "HTTP/") {
			n, _ := strconv.Atoi(f[1])
			return n
		}
	}
	return 0
}
