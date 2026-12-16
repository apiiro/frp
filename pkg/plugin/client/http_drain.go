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
	"context"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// httpDrainTimeout bounds how long a withdrawn HTTP plugin lets requests that
// are already running finish before it closes their connections. It is longer
// than any broker agent drain: the agent closes the frps session at the end of
// its drain, which ends those requests anyway, so this only matters when a
// proxy is withdrawn while the session stays up.
var httpDrainTimeout = 2 * time.Minute

// drainingServer serves an HTTP plugin's connections and withdraws it without
// cutting requests that are already running.
type drainingServer struct {
	s       *http.Server
	l       *Listener
	timeout time.Duration
	once    sync.Once
	closed  atomic.Bool
}

func newDrainingServer(s *http.Server, l *Listener) *drainingServer {
	d := &drainingServer{s: s, l: l, timeout: httpDrainTimeout}
	go func() {
		_ = s.Serve(l)
	}()
	return d
}

// PutConn hands conn to the server, closing it if the plugin is withdrawn.
func (d *drainingServer) PutConn(conn net.Conn) {
	if err := d.l.PutConn(conn); err != nil {
		conn.Close()
	}
}

// Closed reports whether the plugin has been withdrawn.
func (d *drainingServer) Closed() bool {
	return d.closed.Load()
}

// Close returns at once. It stops new connections and new requests on
// kept-alive connections, then lets running requests finish for up to
// httpDrainTimeout before closing what is left.
func (d *drainingServer) Close() {
	d.once.Do(func() {
		d.closed.Store(true)
		d.l.Close()
		d.s.SetKeepAlivesEnabled(false)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), d.timeout)
			defer cancel()
			if d.s.Shutdown(ctx) != nil {
				d.s.Close()
			}
		}()
	})
}
