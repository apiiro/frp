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
	"net/http"
	"regexp"
	"strings"

	"github.com/fatedier/frp/pkg/util/log"
)

// refusedHostHeader tells a refusal by the plugin from a 403 by the host.
const refusedHostHeader = "X-Frp-Refused-Host"

// plainHost matches names and IPv4 addresses, which Go connects to as they are written. Others can look like a name on the
// list and lead elsewhere: "::1%a.x" ends like "*.x" but is an address, and ToLower makes ASCII of some other letters.
var plainHost = regexp.MustCompile(`^[0-9A-Za-z._-]+$`)

func hostAllowed(allowed []string, host string) bool {
	if allowed == nil {
		return true
	}
	host = strings.TrimSuffix(host, ".")
	if !plainHost.MatchString(host) {
		return false
	}
	host = strings.ToLower(host)
	for _, pattern := range allowed {
		domain, wildcard := strings.CutPrefix(strings.ToLower(pattern), "*.")
		if host == domain || wildcard && strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

func refuseHost(rw http.ResponseWriter, req *http.Request) {
	logRefusedHost(req)
	rw.Header().Set(refusedHostHeader, "true")
	http.Error(rw, "the host is not in the allowed hosts", http.StatusForbidden)
}

func logRefusedHost(req *http.Request) {
	log.Warnf("refused a %.16q request to %.255q: the host is not in the allowed hosts", req.Method, req.URL.Hostname())
}
