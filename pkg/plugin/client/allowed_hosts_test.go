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
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/config/v1/validation"
)

func TestHostAllowed(t *testing.T) {
	list := []string{"Exact.test", "*.wild.test"}
	for host, allowed := range map[string]bool{
		"exact.test": true, "EXACT.test": true, "exact.test.": true,
		"wild.test": true, "sub.wild.test": true, "a.sub.WILD.test": true,
		"sub.exact.test": false, "notwild.test": false, "exact.test.other.test": false, "other.test": false,
		"127.0.0.1": false, "::1": false, "": false, ".": false,
		// These look like names on the list, but Go connects to another name, and to the IP address.
		"w\u0130ld.test": false, "::ffff:10.0.0.1%a.wild.test": false, "::1%wild.test": false,
	} {
		require.Equal(t, allowed, hostAllowed(list, host), "%q", host)
	}
	require.True(t, hostAllowed(nil, "other.test"))
	require.False(t, hostAllowed([]string{}, "exact.test"))
}

// TestAllowedHostsValidation checks that validation accepts an entry only if it matches the host that it is meant for.
func TestAllowedHostsValidation(t *testing.T) {
	for _, tc := range []struct {
		entry, host string
		valid       bool
	}{
		{"git.example.com", "git.example.com", true},
		{"GIT.Example.com", "git.example.com", true},
		{"git_1.example.com", "git_1.example.com", true},
		{"localhost", "localhost", true},
		{"10.0.0.1", "10.0.0.1", true},
		{"*.example.com", "git.example.com", true},
		{"", "", false},
		{"*", "git.example.com", false},
		{"*.", "git.example.com", false},
		{"git*.example.com", "git1.example.com", false},
		{"*.*.example.com", "git.eu.example.com", false},
		{".example.com", "git.example.com", false},
		{"git.example.com.", "git.example.com", false},
		{"git.example.com:443", "git.example.com", false},
		{"https://git.example.com", "git.example.com", false},
		{" git.example.com", "git.example.com", false},
		{"g\u00eft.example.com", "g\u00eft.example.com", false},
		{"::1", "::1", false},
		{"[::1]", "::1", false},
	} {
		list := []string{"other.test", tc.entry}
		require.Equal(t, tc.valid, hostAllowed(list, tc.host), "%q", tc.entry)
		for _, options := range []v1.ClientPluginOptions{
			&v1.HTTPProxyPluginOptions{AllowedHosts: list}, &v1.HTTP2HTTPSPluginOptions{AllowedHosts: list},
		} {
			err := validation.ValidateClientPluginOptions(options)
			if tc.valid {
				require.NoError(t, err)
				continue
			}
			require.ErrorContains(t, err, strconv.Quote(tc.entry))
		}
	}
}

func newHTTPProxy(t *testing.T, allowed []string, upstreamProxy string) *HTTPProxy {
	t.Helper()
	p, err := NewHTTPProxyPlugin(PluginContext{}, &v1.HTTPProxyPluginOptions{AllowedHosts: allowed, UpstreamProxy: upstreamProxy})
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	return p.(*HTTPProxy)
}

// startUpstreamProxy serves an HTTP proxy that reports each request to seen, and returns its address.
func startUpstreamProxy(t *testing.T, seen func(*http.Request)) string {
	t.Helper()
	p := newHTTPProxy(t, nil, "")
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		seen(req.Clone(context.Background()))
		p.ServeHTTP(rw, req)
	}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

// exchange writes a request to conn, each part on its own, and returns the response.
func exchange(t *testing.T, conn net.Conn, br *bufio.Reader, method string, parts ...string) (*http.Response, string) {
	t.Helper()
	for i, part := range parts {
		if i > 0 {
			time.Sleep(50 * time.Millisecond)
		}
		_, err := io.WriteString(conn, part)
		require.NoError(t, err)
	}
	if method == http.MethodConnect {
		// The body of a 2xx answer is the tunnel, so don't read it.
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		resp, err := http.ReadResponse(br, &http.Request{Method: method})
		require.NoError(t, err)
		return resp, ""
	}
	return readResponse(t, conn, br, &http.Request{Method: method})
}

func TestAllowedHosts(t *testing.T) {
	// All these lead to the same server, so a request that gets past the list succeeds. The last one is an IP address with
	// a zone that ends like a listed name.
	const listed = "127.0.0.1"
	allUnlisted := []string{"localhost", "[::ffff:127.0.0.1%25a.wild.test]"}

	for name, start := range map[string]func(t *testing.T, allowed []string, origin http.Handler) (Plugin, string){
		"http_proxy": func(t *testing.T, allowed []string, origin http.Handler) (Plugin, string) {
			srv := httptest.NewServer(origin)
			t.Cleanup(srv.Close)
			return newHTTPProxy(t, allowed, ""), srv.Listener.Addr().String()
		},
		"http_proxy with an upstream proxy": func(t *testing.T, allowed []string, origin http.Handler) (Plugin, string) {
			srv := httptest.NewServer(origin)
			t.Cleanup(srv.Close)
			return newHTTPProxy(t, allowed, startUpstreamProxy(t, func(*http.Request) {})), srv.Listener.Addr().String()
		},
		"http2https": func(t *testing.T, allowed []string, origin http.Handler) (Plugin, string) {
			srv := httptest.NewTLSServer(origin)
			t.Cleanup(srv.Close)
			p, err := NewHTTP2HTTPSPlugin(PluginContext{}, &v1.HTTP2HTTPSPluginOptions{AllowedHosts: allowed})
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.Close() })
			return p, srv.Listener.Addr().String()
		},
	} {
		t.Run(name, func(t *testing.T) {
			var hits atomic.Int32
			origin := http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				_, _ = io.WriteString(rw, "origin")
			})
			p, addr := start(t, []string{listed, "*.wild.test"}, origin)
			_, port, err := net.SplitHostPort(addr)
			require.NoError(t, err)
			get := func(host, hostHeader string) string {
				return "GET http://" + host + ":" + port + "/ HTTP/1.1\r\nHost: " + hostHeader + ":" + port + "\r\n\r\n"
			}
			requireRefused := func(t *testing.T, resp *http.Response, hitsBefore int32) {
				t.Helper()
				require.Equal(t, http.StatusForbidden, resp.StatusCode)
				require.Equal(t, "true", resp.Header.Get(refusedHostHeader))
				require.Equal(t, hitsBefore, hits.Load())
			}

			t.Run("request", func(t *testing.T) {
				conn := connect(t, p)
				br := bufio.NewReader(conn)
				resp, body := exchange(t, conn, br, http.MethodGet, get(listed, listed))
				require.Equal(t, http.StatusOK, resp.StatusCode)
				require.Equal(t, "origin", body)
				before := hits.Load()
				for _, unlisted := range allUnlisted {
					// on the same connection, with a Host header that names the listed host
					resp, _ = exchange(t, conn, br, http.MethodGet, get(unlisted, listed))
					requireRefused(t, resp, before)
				}
			})
			t.Run("request without a host in its URL", func(t *testing.T) {
				conn := connect(t, p)
				resp, _ := exchange(t, conn, bufio.NewReader(conn), http.MethodGet, "GET / HTTP/1.1\r\nHost: "+addr+"\r\n\r\n")
				requireRefused(t, resp, hits.Load())
			})
			if _, ok := p.(*HTTPProxy); ok {
				// A CONNECT that arrives in two reads takes another path through the plugin.
				for form, split := range map[string]int{"CONNECT": 0, "CONNECT in two reads": 3} {
					connectTo := func(host string) []string {
						req := "CONNECT " + host + ":" + port + " HTTP/1.1\r\nHost: " + listed + ":" + port + "\r\n\r\n"
						if split == 0 {
							return []string{req}
						}
						return []string{req[:split], req[split:]}
					}
					t.Run(form, func(t *testing.T) {
						conn := connect(t, p)
						br := bufio.NewReader(conn)
						resp, _ := exchange(t, conn, br, http.MethodConnect, connectTo(listed)...)
						require.Equal(t, http.StatusOK, resp.StatusCode)
						_, body := exchange(t, conn, br, http.MethodGet, "GET / HTTP/1.1\r\nHost: origin\r\n\r\n")
						require.Equal(t, "origin", body)

						before := hits.Load()
						for _, unlisted := range allUnlisted {
							conn = connect(t, p)
							resp, _ = exchange(t, conn, bufio.NewReader(conn), http.MethodConnect, connectTo(unlisted)...)
							requireRefused(t, resp, before)
						}
					})
				}
			}

			t.Run("no list", func(t *testing.T) {
				p, addr := start(t, nil, origin)
				_, port, err = net.SplitHostPort(addr)
				require.NoError(t, err)
				conn := connect(t, p)
				br := bufio.NewReader(conn)
				for _, unlisted := range allUnlisted {
					resp, _ := exchange(t, conn, br, http.MethodGet, get(unlisted, listed))
					require.Equal(t, http.StatusOK, resp.StatusCode, unlisted)
				}
			})
			t.Run("empty list", func(t *testing.T) {
				p, addr := start(t, []string{}, origin)
				_, port, err = net.SplitHostPort(addr)
				require.NoError(t, err)
				conn := connect(t, p)
				resp, _ := exchange(t, conn, bufio.NewReader(conn), http.MethodGet, get(listed, listed))
				requireRefused(t, resp, hits.Load())
			})
		})
	}
}

// TestUpstreamProxyGetsRequestsAsSent compares what the upstream proxy gets from the plugin with what it gets from the
// client itself.
func TestUpstreamProxyGetsRequestsAsSent(t *testing.T) {
	origin := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(origin.Close)
	addr := origin.Listener.Addr().String()
	seen := make(chan *http.Request, 1)
	upstream := startUpstreamProxy(t, func(req *http.Request) { seen <- req })
	p := newHTTPProxy(t, nil, upstream)

	// No request has a User-Agent or an Accept-Encoding, which Go's client would add.
	connectReq := "CONNECT " + addr + " HTTP/1.1\r\nHost: " + addr + "\r\nVia: 1.1 test\r\n\r\n"
	for name, parts := range map[string][]string{
		"CONNECT":              {connectReq},
		"CONNECT in two reads": {connectReq[:3], connectReq[3:]},
		"GET":                  {"GET http://" + addr + "/a?b=c HTTP/1.1\r\nHost: " + addr + "\r\nAuthorization: Basic eDp5\r\n\r\n"},
	} {
		t.Run(name, func(t *testing.T) {
			method, _, _ := strings.Cut(name, " ")
			direct, err := net.Dial("tcp", upstream)
			require.NoError(t, err)
			t.Cleanup(func() { direct.Close() })
			var got []*http.Request
			for _, conn := range []net.Conn{direct, connect(t, p)} {
				exchange(t, conn, bufio.NewReader(conn), method, parts...)
				require.NotEmpty(t, seen, "the request didn't reach the upstream proxy")
				got = append(got, <-seen)
			}
			require.Equal(t, got[0].RequestURI, got[1].RequestURI)
			require.Equal(t, got[0].Host, got[1].Host)
			require.Equal(t, got[0].Header, got[1].Header)
		})
	}
}

// startRawProxy answers every request on a connection with answer, and keeps the connection open unless it is told not to.
func startRawProxy(t *testing.T, answer string, keepOpen bool) (addr string, seen chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	seen = make(chan string, 10)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				br := bufio.NewReader(conn)
				for {
					req, err := http.ReadRequest(br)
					if err != nil {
						return
					}
					seen <- req.Method
					if _, err = io.WriteString(conn, answer); err != nil || !keepOpen {
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().String(), seen
}

const connectListed = "CONNECT listed.test:443 HTTP/1.1\r\nHost: listed.test:443\r\n\r\n"

// TestUpstreamProxyRefusesTunnel checks that a refused CONNECT can't bring another request along. The proxy keeps its
// connection open and, like many, doesn't expect a CONNECT to have a body, so it takes all that follows as a new request.
func TestUpstreamProxyRefusesTunnel(t *testing.T) {
	const another = "GET http://unlisted.test/ HTTP/1.1\r\nHost: unlisted.test\r\n\r\n"
	withBody := strings.TrimSuffix(connectListed, "\r\n") + "Content-Length: " + strconv.Itoa(len(another)) + "\r\n\r\n" + another
	for name, parts := range map[string][]string{
		"request after the answer":             {connectListed},
		"request after the answer, two reads":  {connectListed[:3], connectListed[3:]},
		"request as the body":                  {withBody},
		"request as the body, two reads":       {withBody[:3], withBody[3:]},
		"request right behind, without length": {connectListed + another},
	} {
		t.Run(name, func(t *testing.T) {
			upstream, seen := startRawProxy(t, "HTTP/1.1 407 Proxy Authentication Required\r\n"+
				"Proxy-Authenticate: Basic\r\nContent-Length: 7\r\n\r\nnot you", true)
			conn := connect(t, newHTTPProxy(t, []string{"listed.test"}, upstream))
			br := bufio.NewReader(conn)
			for i, part := range parts {
				if i > 0 {
					time.Sleep(50 * time.Millisecond)
				}
				_, err := io.WriteString(conn, part)
				require.NoError(t, err)
			}
			resp, body := readResponse(t, conn, br, &http.Request{Method: http.MethodConnect})
			require.Equal(t, http.StatusProxyAuthRequired, resp.StatusCode)
			require.Equal(t, "Basic", resp.Header.Get("Proxy-Authenticate"))
			require.Equal(t, "not you", body)

			_, _ = io.WriteString(conn, another)
			requireClosed(t, conn, br, promptly)
			require.Equal(t, http.MethodConnect, <-seen)
			require.Never(t, func() bool { return len(seen) > 0 }, 100*time.Millisecond, 10*time.Millisecond)
		})
	}
}

func TestUpstreamProxyTunnelKeepsBytesSentWithTheAnswer(t *testing.T) {
	upstream, _ := startRawProxy(t, "HTTP/1.1 200 Connection established\r\n\r\nhello", false)
	conn := connect(t, newHTTPProxy(t, nil, upstream))
	br := bufio.NewReader(conn)
	resp, _ := exchange(t, conn, br, http.MethodConnect, connectListed)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	sent, err := io.ReadAll(br)
	require.NoError(t, err)
	require.Equal(t, "hello", string(sent))
}

func TestUpstreamProxyGetsNoCredentials(t *testing.T) {
	origin := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(origin.Close)
	addr := origin.Listener.Addr().String()
	seen := make(chan *http.Request, 1)
	upstream := startUpstreamProxy(t, func(req *http.Request) { seen <- req })
	for name, opts := range map[string]*v1.HTTPProxyPluginOptions{
		"plugin with credentials":    {UpstreamProxy: upstream, HTTPUser: "x", HTTPPassword: "y"},
		"plugin without credentials": {UpstreamProxy: upstream},
	} {
		p, err := NewHTTPProxyPlugin(PluginContext{}, opts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = p.Close() })
		for method, target := range map[string]string{http.MethodConnect: addr, http.MethodGet: "http://" + addr + "/"} {
			conn := connect(t, p)
			exchange(t, conn, bufio.NewReader(conn), method,
				method+" "+target+" HTTP/1.1\r\nHost: "+addr+"\r\nProxy-Authorization: Basic eDp5\r\n\r\n")
			require.NotEmpty(t, seen, "%s, %s", name, method)
			require.NotContains(t, (<-seen).Header, "Proxy-Authorization", "%s, %s", name, method)
		}
	}
}

func TestUpstreamProxyAnswerTimeout(t *testing.T) {
	previous := upstreamAnswerTimeout
	upstreamAnswerTimeout = 200 * time.Millisecond
	t.Cleanup(func() { upstreamAnswerTimeout = previous })

	t.Run("no answer", func(t *testing.T) {
		upstream, _ := startRawProxy(t, "", true)
		conn := connect(t, newHTTPProxy(t, nil, upstream))
		resp, _ := exchange(t, conn, bufio.NewReader(conn), http.MethodConnect, connectListed)
		require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	})
	t.Run("an open tunnel has no timeout", func(t *testing.T) {
		origin := httptest.NewServer(http.NotFoundHandler())
		t.Cleanup(origin.Close)
		addr := origin.Listener.Addr().String()
		conn := connect(t, newHTTPProxy(t, nil, startUpstreamProxy(t, func(*http.Request) {})))
		br := bufio.NewReader(conn)
		resp, _ := exchange(t, conn, br, http.MethodConnect, "CONNECT "+addr+" HTTP/1.1\r\nHost: "+addr+"\r\n\r\n")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		time.Sleep(2 * upstreamAnswerTimeout)
		resp, _ = exchange(t, conn, br, http.MethodGet, "GET / HTTP/1.1\r\nHost: "+addr+"\r\n\r\n")
		require.Equal(t, http.StatusNotFound, resp.StatusCode)
	})
}

func TestUpstreamProxyUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ln.Close()
	conn := connect(t, newHTTPProxy(t, nil, ln.Addr().String()))
	resp, _ := exchange(t, conn, bufio.NewReader(conn), http.MethodConnect, connectListed)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
}
