// Copyright 2017 frp team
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
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	libio "github.com/fatedier/golib/io"
	libnet "github.com/fatedier/golib/net"

	v1 "github.com/fatedier/frp/pkg/config/v1"
	"github.com/fatedier/frp/pkg/util/log"
	netpkg "github.com/fatedier/frp/pkg/util/net"
	"github.com/fatedier/frp/pkg/util/util"
)

func init() {
	Register(v1.PluginHTTPProxy, NewHTTPProxyPlugin)
}

// upstreamAnswerTimeout bounds the wait for the upstream proxy's answer to a CONNECT. A variable, so that tests can
// shorten it.
var upstreamAnswerTimeout = 2 * time.Minute

type HTTPProxy struct {
	opts *v1.HTTPProxyPluginOptions
	// transport sends every request but CONNECT
	transport http.RoundTripper

	s *drainingServer
}

func NewHTTPProxyPlugin(_ PluginContext, options v1.ClientPluginOptions) (Plugin, error) {
	opts := options.(*v1.HTTPProxyPluginOptions)
	hp := &HTTPProxy{
		opts:      opts,
		transport: http.DefaultTransport,
	}
	if opts.UpstreamProxy != "" {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: opts.UpstreamProxy})
		transport.DisableCompression = true // otherwise Go asks for gzip and unpacks it
		hp.transport = transport
	}

	hp.s = newDrainingServer(&http.Server{
		Handler:           hp,
		ReadHeaderTimeout: 60 * time.Second,
	}, NewProxyListener())
	return hp, nil
}

func (hp *HTTPProxy) Name() string {
	return v1.PluginHTTPProxy
}

func (hp *HTTPProxy) Handle(_ context.Context, connInfo *ConnectionInfo) {
	wrapConn := netpkg.WrapReadWriteCloserToConn(connInfo.Conn, connInfo.UnderlyingConn)
	if hp.s.Closed() {
		wrapConn.Close()
		return
	}

	sc, rd := libnet.NewSharedConn(wrapConn)
	firstBytes := make([]byte, 7)
	_, err := rd.Read(firstBytes)
	if err != nil {
		wrapConn.Close()
		return
	}

	if strings.ToUpper(string(firstBytes)) == "CONNECT" {
		bufRd := bufio.NewReader(sc)
		request, err := http.ReadRequest(bufRd)
		if err != nil || hp.s.Closed() {
			wrapConn.Close()
			return
		}
		hp.handleConnectReq(request, libio.WrapReadWriteCloser(bufRd, wrapConn, wrapConn.Close))
		return
	}

	hp.s.PutConn(sc)
}

func (hp *HTTPProxy) Close() error {
	hp.s.Close()
	return nil
}

func (hp *HTTPProxy) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	if ok := hp.Auth(req); !ok {
		rw.Header().Set("Proxy-Authenticate", "Basic")
		rw.WriteHeader(http.StatusProxyAuthRequired)
		return
	}
	if !hostAllowed(hp.opts.AllowedHosts, req.URL.Hostname()) {
		refuseHost(rw, req)
		return
	}

	if req.Method == http.MethodConnect {
		// deprecated
		// Connect request is handled in Handle function.
		hp.ConnectHandler(rw, req)
	} else {
		hp.HTTPHandler(rw, req)
	}
}

func (hp *HTTPProxy) HTTPHandler(rw http.ResponseWriter, req *http.Request) {
	removeProxyHeaders(req)
	if hp.opts.UpstreamProxy != "" {
		keepUserAgent(req)
	}

	resp, err := hp.transport.RoundTrip(req)
	if err != nil {
		http.Error(rw, err.Error(), http.StatusInternalServerError)
		return
	}
	defer resp.Body.Close()

	copyHeaders(rw.Header(), resp.Header)
	rw.WriteHeader(resp.StatusCode)

	_, err = io.Copy(rw, resp.Body)
	if err != nil && err != io.EOF {
		return
	}
}

// deprecated
// Hijack needs to SetReadDeadline on the Conn of the request, but if we use stream compression here,
// we may always get i/o timeout error.
func (hp *HTTPProxy) ConnectHandler(rw http.ResponseWriter, req *http.Request) {
	hj, ok := rw.(http.Hijacker)
	if !ok {
		rw.WriteHeader(http.StatusInternalServerError)
		return
	}

	client, _, err := hj.Hijack()
	if err != nil {
		rw.WriteHeader(http.StatusInternalServerError)
		return
	}
	if hp.opts.UpstreamProxy != "" {
		hp.connectViaUpstream(req, client)
		client.Close()
		return
	}

	remote, err := net.Dial("tcp", req.URL.Host)
	if err != nil {
		http.Error(rw, "Failed", http.StatusBadRequest)
		client.Close()
		return
	}
	_, _ = client.Write([]byte("HTTP/1.1 200 OK\r\n\r\n"))

	go libio.Join(remote, client)
}

func (hp *HTTPProxy) Auth(req *http.Request) bool {
	if hp.opts.HTTPUser == "" && hp.opts.HTTPPassword == "" {
		return true
	}

	s := strings.SplitN(req.Header.Get("Proxy-Authorization"), " ", 2)
	if len(s) != 2 {
		return false
	}

	b, err := base64.StdEncoding.DecodeString(s[1])
	if err != nil {
		return false
	}

	pair := strings.SplitN(string(b), ":", 2)
	if len(pair) != 2 {
		return false
	}

	if !util.ConstantTimeEqString(pair[0], hp.opts.HTTPUser) ||
		!util.ConstantTimeEqString(pair[1], hp.opts.HTTPPassword) {
		time.Sleep(200 * time.Millisecond)
		return false
	}
	return true
}

func (hp *HTTPProxy) handleConnectReq(req *http.Request, rwc io.ReadWriteCloser) {
	defer rwc.Close()
	if ok := hp.Auth(req); !ok {
		res := getBadResponse()
		_ = res.Write(rwc)
		if res.Body != nil {
			res.Body.Close()
		}
		return
	}
	if !hostAllowed(hp.opts.AllowedHosts, req.URL.Hostname()) {
		logRefusedHost(req)
		_ = errorResponse(http.StatusForbidden, http.Header{refusedHostHeader: {"true"}}).Write(rwc)
		return
	}
	if hp.opts.UpstreamProxy != "" {
		hp.connectViaUpstream(req, rwc)
		return
	}

	remote, err := net.Dial("tcp", req.URL.Host)
	if err != nil {
		res := &http.Response{
			StatusCode: 400,
			Proto:      "HTTP/1.1",
			ProtoMajor: 1,
			ProtoMinor: 1,
		}
		_ = res.Write(rwc)
		return
	}
	_, _ = rwc.Write([]byte("HTTP/1.1 200 OK\r\n\r\n"))

	libio.Join(remote, rwc)
}

// connectViaUpstream passes a CONNECT on to the upstream proxy. It joins the connections only once the proxy has opened
// the tunnel: after a refusal the proxy may keep its connection open, and would take the client's next bytes as a new
// request, for a host that nobody checked.
func (hp *HTTPProxy) connectViaUpstream(req *http.Request, client io.ReadWriteCloser) {
	remote, res, err := hp.askUpstream(req)
	if err != nil {
		log.Warnf("the upstream proxy didn't answer a CONNECT: %v", err)
		_ = errorResponse(http.StatusBadGateway, nil).Write(client)
		return
	}
	defer remote.Close()
	if res.StatusCode/100 != 2 {
		res.Close = true
		_ = res.Write(client)
		return
	}
	_ = remote.SetDeadline(time.Time{})
	_, _ = client.Write([]byte("HTTP/1.1 200 OK\r\n\r\n"))

	libio.Join(remote, client)
}

// askUpstream sends the upstream proxy a CONNECT for the same host and returns the connection and the proxy's answer. It
// passes on nothing but the headers: a proxy would take a body as the next request.
func (hp *HTTPProxy) askUpstream(req *http.Request) (net.Conn, *http.Response, error) {
	conn, err := net.Dial("tcp", hp.opts.UpstreamProxy)
	if err != nil {
		return nil, nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(upstreamAnswerTimeout))
	bufRd := bufio.NewReader(conn)
	connectReq := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Host: req.URL.Host},
		Host:   req.URL.Host,
		Header: req.Header,
	}
	connectReq.Header.Del("Proxy-Authorization") // as removeProxyHeaders does for the other requests
	keepUserAgent(connectReq)
	var res *http.Response
	if err = connectReq.Write(conn); err == nil {
		res, err = http.ReadResponse(bufRd, connectReq)
	}
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return netpkg.WrapReadWriteCloserToConn(libio.WrapReadWriteCloser(bufRd, conn, conn.Close), conn), res, nil
}

// keepUserAgent stops Go from adding its own User-Agent to a request that has none.
func keepUserAgent(req *http.Request) {
	if _, ok := req.Header["User-Agent"]; !ok {
		req.Header.Set("User-Agent", "")
	}
}

func errorResponse(status int, header http.Header) *http.Response {
	return &http.Response{StatusCode: status, ProtoMajor: 1, ProtoMinor: 1, Header: header, Close: true}
}

func copyHeaders(dst, src http.Header) {
	for key, values := range src {
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

func removeProxyHeaders(req *http.Request) {
	req.RequestURI = ""
	req.Header.Del("Proxy-Connection")
	req.Header.Del("Connection")
	req.Header.Del("Proxy-Authenticate")
	req.Header.Del("Proxy-Authorization")
	req.Header.Del("TE")
	req.Header.Del("Trailers")
	req.Header.Del("Transfer-Encoding")
	req.Header.Del("Upgrade")
}

func getBadResponse() *http.Response {
	header := make(map[string][]string)
	header["Proxy-Authenticate"] = []string{"Basic"}
	header["Connection"] = []string{"close"}
	res := &http.Response{
		Status:     "407 Not authorized",
		StatusCode: 407,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     header,
	}
	return res
}
