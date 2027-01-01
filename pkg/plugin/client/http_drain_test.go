// Copyright 2026 The frp Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build !frps

package client

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

// promptly bounds how long Close and the effects it promises may take.
const promptly = time.Second

type httpPluginCase struct {
	name string
	// start serves h as the plugin's upstream and returns the plugin and the
	// URL a request through it names.
	start func(t *testing.T, h http.Handler) (Plugin, string)
	// proxyForm sends requests in absolute form, as to a forward proxy.
	proxyForm bool
}

func (tc httpPluginCase) run(t *testing.T, h http.Handler) *pluginUnderTest {
	p, url := tc.start(t, h)
	t.Cleanup(func() { _ = p.Close() })
	return &pluginUnderTest{Plugin: p, url: url, proxyForm: tc.proxyForm}
}

type pluginUnderTest struct {
	Plugin
	url       string
	proxyForm bool
}

// send writes a request for path through conn and returns it.
func (p *pluginUnderTest) send(t *testing.T, conn net.Conn, path string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, p.url+path, nil)
	require.NoError(t, err)
	if p.proxyForm {
		require.NoError(t, req.WriteProxy(conn))
	} else {
		require.NoError(t, req.Write(conn))
	}
	return req
}

func httpPluginCases() []httpPluginCase {
	return []httpPluginCase{
		{
			name: "http_proxy",
			start: func(t *testing.T, h http.Handler) (Plugin, string) {
				upstream := httptest.NewServer(h)
				t.Cleanup(upstream.Close)
				p, err := NewHTTPProxyPlugin(PluginContext{}, &v1.HTTPProxyPluginOptions{})
				require.NoError(t, err)
				return p, upstream.URL
			},
			proxyForm: true,
		},
		{
			name: "http_proxy with an upstream proxy",
			start: func(t *testing.T, h http.Handler) (Plugin, string) {
				upstream := httptest.NewServer(h)
				t.Cleanup(upstream.Close)
				p, err := NewHTTPProxyPlugin(PluginContext{}, &v1.HTTPProxyPluginOptions{
					UpstreamProxy: upstream.Listener.Addr().String(),
				})
				require.NoError(t, err)
				return p, "http://example.test"
			},
			proxyForm: true,
		},
		{
			name: "http2https",
			start: func(t *testing.T, h http.Handler) (Plugin, string) {
				upstream := httptest.NewTLSServer(h)
				t.Cleanup(upstream.Close)
				p, err := NewHTTP2HTTPSPlugin(PluginContext{}, &v1.HTTP2HTTPSPluginOptions{
					LocalAddr: upstream.Listener.Addr().String(),
				})
				require.NoError(t, err)
				return p, "http://example.test"
			},
		},
	}
}

// connect hands the server end of a fresh TCP connection to p, as frpc does
// with a work connection, and returns the client end.
func connect(t *testing.T, p Plugin) net.Conn {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	client, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	server, err := ln.Accept()
	require.NoError(t, err)
	go p.Handle(context.Background(), &ConnectionInfo{Conn: server, UnderlyingConn: server})
	return client
}

func readResponse(t *testing.T, conn net.Conn, br *bufio.Reader, req *http.Request) (*http.Response, string) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	resp, err := http.ReadResponse(br, req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, string(body)
}

// requireClosed fails unless the peer closes conn within within.
func requireClosed(t *testing.T, conn net.Conn, br io.Reader, within time.Duration) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(within)))
	_, err := br.Read(make([]byte, 1))
	require.True(t, errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET),
		"connection should be closed, got %v", err)
}

func closePromptly(t *testing.T, p Plugin) {
	t.Helper()
	start := time.Now()
	require.NoError(t, p.Close())
	require.Less(t, time.Since(start), promptly, "Close should return at once")
}

// gate is an upstream handler that holds /slow requests until released.
type gate struct {
	arrived chan struct{}
	release chan struct{}
}

func newGate() *gate {
	return &gate{arrived: make(chan struct{}, 8), release: make(chan struct{})}
}

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/slow") {
		g.arrived <- struct{}{}
		select {
		case <-g.release:
		case <-r.Context().Done():
			return
		}
	}
	_, _ = io.WriteString(w, "done "+r.URL.Path)
}

func (g *gate) waitArrived(t *testing.T) {
	t.Helper()
	select {
	case <-g.arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("request never reached the upstream")
	}
}

func TestHTTPPluginCloseFinishesInFlightRequests(t *testing.T) {
	for _, tc := range httpPluginCases() {
		t.Run(tc.name, func(t *testing.T) {
			g := newGate()
			p := tc.run(t, g)

			inFlight := connect(t, p)
			inFlightReq := p.send(t, inFlight, "/slow")
			g.waitArrived(t)

			closePromptly(t, p)
			close(g.release)

			br := bufio.NewReader(inFlight)
			resp, body := readResponse(t, inFlight, br, inFlightReq)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, "done /slow", body)
			require.True(t, resp.Close, "a withdrawn plugin should not keep the connection alive")
			requireClosed(t, inFlight, br, promptly)
		})
	}
}

func TestHTTPPluginCloseStopsAdmissionPromptly(t *testing.T) {
	for _, tc := range httpPluginCases() {
		t.Run(tc.name, func(t *testing.T) {
			g := newGate()
			p := tc.run(t, g)

			idle := connect(t, p)
			idleReq := p.send(t, idle, "/fast")
			idleBr := bufio.NewReader(idle)
			resp, _ := readResponse(t, idle, idleBr, idleReq)
			require.False(t, resp.Close, "the connection should be kept alive before withdrawal")

			inFlight := connect(t, p)
			p.send(t, inFlight, "/slow")
			g.waitArrived(t)

			closePromptly(t, p)

			requireClosed(t, idle, idleBr, promptly)

			late := connect(t, p)
			p.send(t, late, "/fast")
			requireClosed(t, late, late, promptly)

			close(g.release)
		})
	}
}

func TestHTTPPluginCloseCutsRequestsAfterDrainTimeout(t *testing.T) {
	saved := httpDrainTimeout
	httpDrainTimeout = 200 * time.Millisecond
	t.Cleanup(func() { httpDrainTimeout = saved })

	for _, tc := range httpPluginCases() {
		t.Run(tc.name, func(t *testing.T) {
			g := newGate()
			p := tc.run(t, g)
			t.Cleanup(func() { close(g.release) })

			stuck := connect(t, p)
			p.send(t, stuck, "/slow")
			g.waitArrived(t)

			start := time.Now()
			closePromptly(t, p)
			requireClosed(t, stuck, stuck, httpDrainTimeout+promptly)
			require.GreaterOrEqual(t, time.Since(start), httpDrainTimeout,
				"the request should run until the drain timeout")
		})
	}
}

func TestHTTPPluginRepeatedClose(t *testing.T) {
	for _, tc := range httpPluginCases() {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.run(t, newGate())

			var wg sync.WaitGroup
			errs := make(chan error, 4)
			start := time.Now()
			for range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs <- p.Close()
				}()
			}
			wg.Wait()
			require.Less(t, time.Since(start), promptly, "concurrent Close calls should return at once")
			close(errs)
			for err := range errs {
				require.NoError(t, err)
			}
			closePromptly(t, p)

			late := connect(t, p)
			p.send(t, late, "/fast")
			requireClosed(t, late, late, promptly)
		})
	}
}

func TestHTTPProxyCloseRefusesNewTunnels(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer upstream.Close()
	connectReq := "CONNECT " + upstream.Addr().String() + " HTTP/1.1\r\nHost: " + upstream.Addr().String() + "\r\n\r\n"

	p, err := NewHTTPProxyPlugin(PluginContext{}, &v1.HTTPProxyPluginOptions{})
	require.NoError(t, err)

	// Handed over before withdrawal; the plugin is withdrawn while Handle
	// reads the CONNECT request.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	early, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer early.Close()
	server, err := ln.Accept()
	require.NoError(t, err)
	_, err = io.WriteString(early, connectReq)
	require.NoError(t, err)
	closed := make(chan error, 1)
	withdrawing := &closeOnFirstRead{Conn: server, close: func() { closed <- p.Close() }}
	go p.Handle(context.Background(), &ConnectionInfo{Conn: withdrawing, UnderlyingConn: server})
	requireClosed(t, early, early, promptly)
	require.NoError(t, <-closed)

	late := connect(t, p)
	_, err = io.WriteString(late, connectReq)
	require.NoError(t, err)
	requireClosed(t, late, late, promptly)
}

// closeOnFirstRead runs close before its first Read.
type closeOnFirstRead struct {
	net.Conn
	once  sync.Once
	close func()
}

func (c *closeOnFirstRead) Read(b []byte) (int, error) {
	c.once.Do(c.close)
	return c.Conn.Read(b)
}
